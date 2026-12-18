#!/usr/bin/env python3
"""Yunzhun Windows Jump-Host / FRP Reverse Tunnel Watchdog & QQ Mail Alerting Daemon.

Features:
  1. Two-layer health probe:
     - Layer 1: Local FRP reverse-tunnel TCP port (127.0.0.1:10022) & SSH banner check
     - Layer 2: End-to-end SSH command probe to Yunzhun master01 (`yunzhun-cluster-test`)
  2. Anti-flap & anti-spam state machine (persisted in `.state/tunnel-watchdog.json`):
     - Requires 2 consecutive failures (~2-4 min) before declaring DOWN (avoids transient jitter)
     - Sends 1 immediate alert email to QQ mailbox on DOWN (with ready-to-paste WeChat group message)
     - Suppresses repeat spam while DOWN (at most 1 reminder every 6 hours)
     - Sends 1 automatic RECOVERY email with total outage duration once reconnected
  3. Planned power-outage smart handling (e.g. Sunday 2026-12-13 14:00-18:00 CST):
     - Labels outage starting inside window as planned maintenance ("无需催群")
     - Automatically escalates after 18:20 CST if Windows jump PC did not auto-boot / reconnect!
"""

import argparse
import datetime
import email.header
import email.mime.multipart
import email.mime.text
import email.utils
import html
import json
import os
import smtplib
import socket
import ssl
import subprocess
import tempfile
import time
from pathlib import Path


CST_TZ = datetime.timezone(datetime.timedelta(hours=8))

# Planned maintenance windows in CST (YYYY-MM-DD HH:MM)
DEFAULT_MAINTENANCE_WINDOWS = [
    {
        "start": "2026-12-13 13:50",
        "end": "2026-12-13 18:15",
        "escalate_after": "2026-12-13 18:20",
        "label": "周日（12月13日）14:00—18:00 云准公司计划停电",
    }
]


def now_cst() -> datetime.datetime:
    return datetime.datetime.now(CST_TZ)


def fmt_cst(dt: datetime.datetime) -> str:
    return dt.astimezone(CST_TZ).strftime("%Y-%m-%d %H:%M:%S CST")


def fmt_duration(seconds: float) -> str:
    sec = max(0, int(round(seconds)))
    h, rem = divmod(sec, 3600)
    m, s = divmod(rem, 60)
    if h > 0:
        return f"{h} 小时 {m} 分 {s} 秒"
    if m > 0:
        return f"{m} 分 {s} 秒"
    return f"{s} 秒"


def load_env_file(path: Path) -> dict:
    env = {}
    if not path.is_file():
        return env
    for raw in path.read_text(encoding="utf-8", errors="replace").splitlines():
        line = raw.strip()
        if not line or line.startswith("#") or "=" not in line:
            continue
        k, v = line.split("=", 1)
        env[k.strip()] = v.strip().strip('"').strip("'")
    return env


def read_json_safe(path: Path, default):
    if not path.is_file():
        return default
    try:
        return json.loads(path.read_text(encoding="utf-8", errors="replace"))
    except Exception:
        return default


def atomic_write_json(target: Path, payload: dict):
    target.parent.mkdir(parents=True, exist_ok=True)
    raw = json.dumps(payload, ensure_ascii=False, indent=2) + "\n"
    fd, tmp_name = tempfile.mkstemp(prefix=f".{target.name}.", suffix=".tmp", dir=str(target.parent))
    try:
        with os.fdopen(fd, "w", encoding="utf-8", newline="\n") as f:
            f.write(raw)
            f.flush()
            os.fsync(f.fileno())
        os.chmod(tmp_name, 0o600)
        os.replace(tmp_name, str(target))
    finally:
        if os.path.exists(tmp_name):
            try:
                os.remove(tmp_name)
            except OSError:
                pass


def probe_tunnel_and_ssh(host: str, port: int, ssh_alias: str) -> dict:
    """Executes end-to-end SSH echo check with heavy-download WAN jitter tolerance, classifying port-closed vs timeout."""
    t0 = time.monotonic()

    # Fast check whether local FRP reverse-tunnel port is listening at all (without opening a second half-open SSH session when ssh succeeds)
    last_err = ""
    last_rc = -1
    timed_out = False
    for attempt in range(2):
        try:
            proc = subprocess.run(
                [
                    "ssh",
                    "-n",
                    "-o", "BatchMode=yes",
                    "-o", "ConnectTimeout=20",
                    "-o", "ServerAliveInterval=15",
                    "-o", "ServerAliveCountMax=2",
                    ssh_alias,
                    "echo YZ_TUNNEL_OK",
                ],
                capture_output=True,
                timeout=30,
            )
            elapsed_ms = int((time.monotonic() - t0) * 1000)
            out = proc.stdout.decode("utf-8", errors="replace").strip()
            err = proc.stderr.decode("utf-8", errors="replace").strip()
            if proc.returncode == 0 and "YZ_TUNNEL_OK" in out:
                return {
                    "ok": True,
                    "layer": "",
                    "short": "跳板机与内网集群连接正常",
                    "detail": f"隧道端口 {host}:{port} 及集群 SSH 握手正常（延迟 {elapsed_ms} ms）",
                    "latency_ms": elapsed_ms,
                }
            last_rc = proc.returncode
            last_err = err
            if "Connection refused" in err:
                return {
                    "ok": False,
                    "layer": "frp_port_closed",
                    "short": "10022 反向隧道端口已断开",
                    "detail": f"本地反向隧道端口 {host}:{port} 未在监听（Connection refused），表明云准办公室内那台 Windows 跳板机已断网、关机、休眠或 frpc 进程退出。",
                    "latency_ms": elapsed_ms,
                }
        except subprocess.TimeoutExpired:
            timed_out = True
        except Exception as exc:
            return {
                "ok": False,
                "layer": "ssh_exec_error",
                "short": "SSH 探测执行异常",
                "detail": str(exc),
                "latency_ms": int((time.monotonic() - t0) * 1000),
            }
        if attempt == 0:
            time.sleep(3)

    # Distinguish port closed vs jump-host freeze / severe LAN drop only after SSH failed twice
    elapsed_ms = int((time.monotonic() - t0) * 1000)
    try:
        with socket.create_connection((host, port), timeout=5.0):
            pass
    except ConnectionRefusedError:
        return {
            "ok": False,
            "layer": "frp_port_closed",
            "short": "10022 反向隧道端口已断开",
            "detail": f"本地反向隧道端口 {host}:{port} 未在监听（Connection refused），表明云准办公室内那台 Windows 跳板机已断网、关机、休眠或 frpc 进程退出。",
            "latency_ms": elapsed_ms,
        }
    except Exception as exc:
        return {
            "ok": False,
            "layer": "frp_port_error",
            "short": "10022 隧道端口连接异常",
            "detail": f"探测反向隧道端口 {host}:{port} 失败（{exc}），疑似云准 Windows 跳板机离线。",
            "latency_ms": elapsed_ms,
        }

    if timed_out:
        return {
            "ok": False,
            "layer": "ssh_timeout",
            "short": "跳板机卡死无响应（SSH 超时）",
            "detail": f"反向隧道端口 {host}:{port} 虽存在，但连续两次 30 秒 SSH 握手均超时无响应，疑似云准 Windows 跳板机卡死或内网中断。",
            "latency_ms": elapsed_ms,
        }
    return {
        "ok": False,
        "layer": "ssh_handshake_failed",
        "short": "隧道假活或内网集群不可达",
        "detail": f"隧道端口已连通，但连续两次 SSH 登录内网 master01 失败（rc={last_rc}, stderr={last_err[:180] or '无输出'}）。",
        "latency_ms": elapsed_ms,
    }


def find_active_maintenance(dt_cst: datetime.datetime) -> dict:
    cur = dt_cst.strftime("%Y-%m-%d %H:%M")
    for w in DEFAULT_MAINTENANCE_WINDOWS:
        if w["start"] <= cur <= w["end"]:
            return w
    return {}


def find_expired_maintenance(down_window_label: str, dt_cst: datetime.datetime) -> dict:
    if not down_window_label:
        return {}
    cur = dt_cst.strftime("%Y-%m-%d %H:%M")
    for w in DEFAULT_MAINTENANCE_WINDOWS:
        if w["label"] == down_window_label and cur >= w["escalate_after"]:
            return w
    return {}


def summarize_pipeline_impact(base_dir: Path) -> dict:
    tasks_doc = read_json_safe(base_dir / ".state" / "tasks.json", {"tasks": {}})
    analysis_doc = read_json_safe(base_dir / ".state" / "analysis.json", {"groups": {}})
    tasks = list((tasks_doc.get("tasks") or {}).values())
    groups = list((analysis_doc.get("groups") or {}).values())

    dl_running = [t.get("address", "") for t in tasks if t and t.get("status") == "running"]
    dl_pending = [t.get("address", "") for t in tasks if t and t.get("status") == "pending"]
    sge_running = [g.get("display_id", "") for g in groups if g and g.get("status") in ("submitted", "running")]
    sge_ready = [g.get("display_id", "") for g in groups if g and g.get("status") == "ready"]

    return {
        "dl_running": dl_running,
        "dl_pending": dl_pending,
        "sge_running": sge_running,
        "sge_ready": sge_ready,
    }


def send_alert_email(
    smtp_host: str,
    smtp_port: int,
    from_addr: str,
    password: str,
    to_addrs: list,
    subject: str,
    badge_color: str,
    headline: str,
    rows: list,
    suggestion: str,
    wechat_copy_text: str,
    monitor_url: str,
):
    plain_lines = [headline, "=" * 52]
    for k, v in rows:
        plain_lines.append(f"{k}：{v}")
    if suggestion:
        plain_lines.extend(["", f"处理建议：{suggestion}"])
    if wechat_copy_text:
        plain_lines.extend(["", f"可直接复制发群话术：\n{wechat_copy_text}"])
    if monitor_url:
        plain_lines.extend(["", f"全链路监控台：{monitor_url}"])
    plain_body = "\n".join(plain_lines)

    tr_html = "".join(
        f'<tr><td style="padding:8px 12px;color:#64748b;width:120px;border-bottom:1px solid #e2e8f0;">{html.escape(k)}</td>'
        f'<td style="padding:8px 12px;color:#0f172a;font-weight:600;border-bottom:1px solid #e2e8f0;word-break:break-all;">{html.escape(v)}</td></tr>'
        for k, v in rows
    )
    copy_block = ""
    if wechat_copy_text:
        copy_block = (
            '<div style="margin-top:14px;padding:12px 14px;background:#f8fafc;border:1px dashed #94a3b8;border-radius:8px;font-size:13px;">'
            '<div style="color:#475569;font-weight:700;margin-bottom:4px;">💬 可直接复制发到云准对接群的话术：</div>'
            f'<div style="color:#0f172a;">{html.escape(wechat_copy_text)}</div></div>'
        )
    sug_block = ""
    if suggestion:
        sug_block = (
            f'<div style="margin-top:14px;padding:11px 14px;background:#fffbeb;border:1px solid #fde68a;color:#92400e;border-radius:8px;font-size:13px;">'
            f'<strong>处理建议：</strong>{html.escape(suggestion)}</div>'
        )
    btn_block = ""
    if monitor_url:
        btn_block = (
            f'<div style="margin-top:18px;text-align:right;">'
            f'<a href="{html.escape(monitor_url)}" style="display:inline-block;background:#2563eb;color:#fff;text-decoration:none;padding:8px 16px;border-radius:8px;font-size:13px;font-weight:600;">打开生信交付监控台 V2</a></div>'
        )

    html_body = (
        '<!DOCTYPE html><html><head><meta charset="utf-8"></head>'
        '<body style="margin:0;padding:18px;background:#f4f6fb;font-family:-apple-system,BlinkMacSystemFont,\'PingFang SC\',\'Microsoft YaHei\',sans-serif;">'
        '<div style="max-width:720px;margin:0 auto;background:#fff;border-radius:12px;border:1px solid #e2e8f0;overflow:hidden;">'
        f'<div style="background:{badge_color};color:#fff;padding:16px 22px;font-size:16px;font-weight:700;">{html.escape(headline)}</div>'
        '<div style="padding:18px 22px;">'
        f'<table style="width:100%;border-collapse:collapse;font-size:13px;">{tr_html}</table>'
        f'{sug_block}{copy_block}{btn_block}'
        '</div></div></body></html>'
    )

    msg = email.mime.multipart.MIMEMultipart("alternative")
    from_disp = email.header.Header("云准跳板机监控哨兵", "utf-8").encode()
    msg["From"] = f"{from_disp} <{from_addr}>"
    msg["To"] = ", ".join(to_addrs)
    msg["Subject"] = email.header.Header(subject, "utf-8").encode()
    msg["Date"] = email.utils.formatdate(localtime=True)
    msg["Message-ID"] = email.utils.make_msgid(domain=from_addr.split("@")[-1])
    msg.attach(email.mime.text.MIMEText(plain_body, "plain", "utf-8"))
    msg.attach(email.mime.text.MIMEText(html_body, "html", "utf-8"))

    ctx = ssl.create_default_context()
    with smtplib.SMTP_SSL(smtp_host, smtp_port, timeout=30, context=ctx) as server:
        server.login(from_addr, password)
        server.sendmail(from_addr, to_addrs, msg.as_string())


def format_impact_str(imp: dict) -> str:
    parts = [
        f"下载中任务 {len(imp['dl_running'])} 个",
        f"排队待下载 {len(imp['dl_pending'])} 个",
        f"集群计算中样本 {len(imp['sge_running'])} 个" + (f" ({', '.join(imp['sge_running'])})" if imp["sge_running"] else ""),
        f"待投递样本 {len(imp['sge_ready'])} 个",
    ]
    return " · ".join(parts)


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--base-dir", default="/srv/catsco-agent/yunzhun-oss")
    ap.add_argument("--tunnel-host", default="127.0.0.1")
    ap.add_argument("--tunnel-port", type=int, default=10022)
    ap.add_argument("--ssh-alias", default="yunzhun-cluster-test")
    ap.add_argument("--smtp-host", default="smtp.feishu.cn")
    ap.add_argument("--smtp-port", type=int, default=465)
    ap.add_argument("--alert-to", default=os.environ.get("ALERT_TO_EMAIL", "ops-alert@example.com"))
    ap.add_argument("--monitor-url", default=os.environ.get("MONITOR_URL", "https://monitor.example.com/yunzhun-oss-monitor/"))
    ap.add_argument("--fail-threshold", type=int, default=3)
    ap.add_argument("--remind-hours", type=float, default=6.0)
    ap.add_argument("--send-test-alert", action="store_true", help="Send a one-time test alert email to verify QQ inbox delivery")
    args = ap.parse_args()

    base_dir = Path(args.base_dir).resolve()
    env_map = load_env_file(base_dir / ".env")
    from_addr = os.environ.get("FEISHU_MAIL_USER") or env_map.get("FEISHU_MAIL_USER") or "bot@example.com"
    smtp_pass = os.environ.get("FEISHU_MAIL_PASS") or env_map.get("FEISHU_MAIL_PASS") or ""
    to_addrs = [x.strip() for x in args.alert_to.split(",") if x.strip()]

    state_file = base_dir / ".state" / "tunnel-watchdog.json"
    st = read_json_safe(state_file, {
        "state": "up",
        "consecutive_failures": 0,
        "last_check_at": "",
        "last_ok_at": "",
        "down_since": "",
        "down_since_ts": 0.0,
        "last_error_layer": "",
        "last_error_short": "",
        "last_error_detail": "",
        "maintenance_label": "",
        "post_maintenance_escalated": False,
        "last_alert_sent_at_ts": 0.0,
        "last_alert_summary": "",
        "latency_ms": 0,
    })

    cur_dt = now_cst()
    cur_ts = cur_dt.timestamp()
    cur_str = fmt_cst(cur_dt)
    probe = probe_tunnel_and_ssh(args.tunnel_host, args.tunnel_port, args.ssh_alias)
    impact = summarize_pipeline_impact(base_dir)
    impact_str = format_impact_str(impact)

    st["last_check_at"] = cur_str
    st["latency_ms"] = probe["latency_ms"]

    if args.send_test_alert:
        if not smtp_pass:
            raise SystemExit("FEISHU_MAIL_PASS is missing")
        status_word = "连接正常" if probe["ok"] else f"异常 ({probe['short']})"
        send_alert_email(
            args.smtp_host,
            args.smtp_port,
            from_addr,
            smtp_pass,
            to_addrs,
            subject=f"🔔【预警通道测试】云准内网跳板机监控哨兵已启用（当前：{status_word}）",
            badge_color="#1d4ed8",
            headline="云准内网 Windows 跳板机 · 断联与恢复预警哨兵已上线",
            rows=[
                ("探测时间", cur_str),
                ("当前跳板机状态", f"{status_word}（端到端探测耗时 {probe['latency_ms']} ms）"),
                ("探测覆盖范围", f"第1层：FRP 反向隧道 ({args.tunnel_host}:{args.tunnel_port})  |  第2层：集群 master01 SSH 握手"),
                ("预警触发策略", f"每 2 分钟巡检一次；连续 {args.fail_threshold} 次失败触发断联告警，重连后自动发恢复报平安（绝不重复轰炸）"),
                ("周日停电特判", "已内置 2026-12-13 14:00—18:00 计划停电识别；若 18:20 后跳板机未自动开机重连将主动提醒"),
                ("当前流水线状态", impact_str),
            ],
            suggestion="这是一封一次性通道验证邮件，确认你的 QQ 邮箱可以正常接收预警即可，无需任何操作。",
            wechat_copy_text="",
            monitor_url=args.monitor_url,
        )
        if probe["ok"]:
            st["state"] = "up"
            st["last_ok_at"] = cur_str
            st["consecutive_failures"] = 0
        atomic_write_json(state_file, st)
        print(f"TEST_ALERT_SENT_OK to={','.join(to_addrs)} probe_ok={probe['ok']} latency_ms={probe['latency_ms']}")
        return

    if probe["ok"]:
        was_down = st.get("state") == "down"
        down_since_str = st.get("down_since") or "未知"
        down_dur = fmt_duration(cur_ts - float(st.get("down_since_ts") or cur_ts)) if was_down else "0 秒"

        st["state"] = "up"
        st["consecutive_failures"] = 0
        st["last_ok_at"] = cur_str
        st["down_since"] = ""
        st["down_since_ts"] = 0.0
        st["last_error_layer"] = ""
        st["last_error_short"] = ""
        st["last_error_detail"] = ""
        st["maintenance_label"] = ""
        st["post_maintenance_escalated"] = False

        if was_down and smtp_pass:
            subj = f"✅【已恢复】云准内网跳板机已恢复连接（中断时长：{down_dur}）"
            st["last_alert_summary"] = f"已于 {cur_str} 恢复连接（中断 {down_dur}），已发送恢复通知至 QQ 邮箱"
            st["last_alert_sent_at_ts"] = cur_ts
            atomic_write_json(state_file, st)
            send_alert_email(
                args.smtp_host,
                args.smtp_port,
                from_addr,
                smtp_pass,
                to_addrs,
                subject=subj,
                badge_color="#059669",
                headline="✅ 云准内网 Windows 跳板机连接已恢复",
                rows=[
                    ("恢复时间", cur_str),
                    ("断联起始时间", down_since_str),
                    ("本次中断总时长", down_dur),
                    ("当前探测延迟", f"{probe['latency_ms']} ms"),
                    ("当前流水线状态", impact_str),
                ],
                suggestion="隧道与内网集群 SSH 已恢复畅通！断联期间如有新邮件入队，系统将在 3 分钟轮询周期内自动续传下载并投递计算。",
                wechat_copy_text="",
                monitor_url=args.monitor_url,
            )
            return

        atomic_write_json(state_file, st)
        return

    # Probe FAILED
    fails = int(st.get("consecutive_failures") or 0) + 1
    st["consecutive_failures"] = fails
    st["last_error_layer"] = probe["layer"]
    st["last_error_short"] = probe["short"]
    st["last_error_detail"] = probe["detail"]

    if fails < args.fail_threshold and st.get("state") != "down":
        st["state"] = "suspect"
        atomic_write_json(state_file, st)
        return

    # Confirmed DOWN (consecutive_failures >= threshold)
    prev_state = st.get("state")
    st["state"] = "down"
    if prev_state != "down" or not st.get("down_since"):
        st["down_since"] = cur_str
        st["down_since_ts"] = cur_ts
        maint = find_active_maintenance(cur_dt)
        st["maintenance_label"] = maint.get("label", "")
        st["post_maintenance_escalated"] = False

        if smtp_pass:
            if maint:
                subj = f"ℹ️【计划停电离线】云准跳板机已按预期下线（{maint['label']}）"
                st["last_alert_summary"] = f"计划停电离线（{maint['label']}），已发知会邮件至 QQ 邮箱"
                st["last_alert_sent_at_ts"] = cur_ts
                atomic_write_json(state_file, st)
                send_alert_email(
                    args.smtp_host,
                    args.smtp_port,
                    from_addr,
                    smtp_pass,
                    to_addrs,
                    subject=subj,
                    badge_color="#0284c7",
                    headline="ℹ️ 计划维护窗口：云准内网跳板机已按预期离线",
                    rows=[
                        ("离线时间", cur_str),
                        ("关联计划窗口", maint["label"]),
                        ("探测现象", probe["detail"]),
                        ("上次正常在线", st.get("last_ok_at") or "--"),
                        ("当前流水线状态", impact_str),
                    ],
                    suggestion=f"当前处于已知停电时段，无需去群里催促。期间收到的新交付邮件会照常入库排队；若 {maint['escalate_after']} CST 之后仍未恢复，哨兵会自动发信提醒你在群里喊云准人员开机。",
                    wechat_copy_text="",
                    monitor_url=args.monitor_url,
                )
            else:
                subj = f"🚨【跳板机断联预警】云准内网 Windows 跳板机连接中断（{probe['short']}）"
                st["last_alert_summary"] = f"已于 {cur_str} 发送断联告警邮件至 QQ 邮箱"
                st["last_alert_sent_at_ts"] = cur_ts
                atomic_write_json(state_file, st)
                send_alert_email(
                    args.smtp_host,
                    args.smtp_port,
                    from_addr,
                    smtp_pass,
                    to_addrs,
                    subject=subj,
                    badge_color="#dc2626",
                    headline="🚨 云准内网 Windows 跳板机连接中断预警",
                    rows=[
                        ("发现时间", cur_str),
                        ("连续失败次数", f"连续 {fails} 次探测失败（已排除瞬时抖动）"),
                        ("故障层级诊断", probe["detail"]),
                        ("上次正常在线", st.get("last_ok_at") or "--"),
                        ("当前流水线影响", impact_str + "（公网收信不受影响，新交付邮件会自动排队暂存）"),
                    ],
                    suggestion="云准办公室那台 Windows 跳板机可能出现卡死、休眠或断网，请在对接群提醒云准人员检查重启该电脑。",
                    wechat_copy_text="大家好，我们这边监控检测到连云准内网集群的跳板机隧道断开了，麻烦有空帮忙看下办公室那台 Windows 跳板机是不是死机或断网了哈，谢谢！",
                    monitor_url=args.monitor_url,
                )
            return

    # Already DOWN: check post-maintenance escalation (e.g. Sunday > 18:20 CST and Windows PC didn't auto-boot!)
    expired_maint = find_expired_maintenance(st.get("maintenance_label", ""), cur_dt)
    if expired_maint and not st.get("post_maintenance_escalated") and smtp_pass:
        down_dur = fmt_duration(cur_ts - float(st.get("down_since_ts") or cur_ts))
        st["post_maintenance_escalated"] = True
        st["last_alert_sent_at_ts"] = cur_ts
        st["last_alert_summary"] = f"停电时段已结束但跳板机仍未上线，已于 {cur_str} 发送开机提醒至 QQ 邮箱"
        atomic_write_json(state_file, st)
        send_alert_email(
            args.smtp_host,
            args.smtp_port,
            from_addr,
            smtp_pass,
            to_addrs,
            subject="🚨【停电结束未恢复】云准周日停电已过 18:20，Windows 跳板机仍未上线，请提醒开机！",
            badge_color="#d97706",
            headline="🚨 计划停电时段已结束，但云准 Windows 跳板机尚未上线",
            rows=[
                ("当前时间", cur_str),
                ("原计划窗口", expired_maint["label"]),
                ("累计离线时长", down_dur),
                ("当前探测诊断", probe["detail"]),
                ("当前排队任务", impact_str),
            ],
            suggestion="公司来电后那台 Windows 跳板机很可能没有自动按电源开机，或者卡在登录锁屏未拉起隧道，建议现在在群里喊一声帮忙开机。",
            wechat_copy_text="大家好，看时间公司应该恢复供电啦，不过内网 Windows 跳板机目前还没连上，麻烦帮忙看下是不是来电后需要手动开机或拉起一下远程隧道哈，谢谢！",
            monitor_url=args.monitor_url,
        )
        return

    # Prolonged outage periodic gentle reminder (every 6 hours max, never during active planned maintenance)
    if not find_active_maintenance(cur_dt) and smtp_pass:
        last_sent = float(st.get("last_alert_sent_at_ts") or 0.0)
        if cur_ts - last_sent >= args.remind_hours * 3600:
            down_dur = fmt_duration(cur_ts - float(st.get("down_since_ts") or cur_ts))
            st["last_alert_sent_at_ts"] = cur_ts
            st["last_alert_summary"] = f"持续断联 {down_dur}，已于 {cur_str} 发送周期提醒"
            atomic_write_json(state_file, st)
            send_alert_email(
                args.smtp_host,
                args.smtp_port,
                from_addr,
                smtp_pass,
                to_addrs,
                subject=f"⚠️【持续离线提醒】云准内网跳板机已连续离线 {down_dur}",
                badge_color="#d97706",
                headline=f"⚠️ 云准内网 Windows 跳板机仍处于离线状态（已持续 {down_dur}）",
                rows=[
                    ("当前时间", cur_str),
                    ("断联起始时间", st.get("down_since") or "--"),
                    ("故障诊断", probe["detail"]),
                    ("当前排队任务", impact_str),
                ],
                suggestion="如云准人员尚未处理，可在群里跟进一下跳板机恢复进展。",
                wechat_copy_text="",
                monitor_url=args.monitor_url,
            )
            return

    atomic_write_json(state_file, st)


if __name__ == "__main__":
    main()
