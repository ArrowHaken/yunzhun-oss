(function () {
  "use strict";

  let latestData = null;
  let isAuthenticated = false;
  let currentAuditTab = "all";
  let auditSearchQuery = "";
  const collapsedBatches = new Set();

  const VENDOR_NAMES = {
    xingyuan: "星源生物 · 华为云 OBS",
    novogene: "诺禾致源 · 阿里云 OSS",
    haplox: "海普洛斯 · Rayfile 高速传输",
    jiema: "解码生物 · 阿里云 OSS",
    skyseq: "闪测商城 · 火山云 TOS",
    local: "集群本地标准化清单",
  };

  const SAMPLE_STATUS_MAP = {
    awaiting_download: { text: "等待下载 & 校验完成", cls: "badge" },
    waiting_libraries: { text: "等待同源配对文库齐套", cls: "badge-warn" },
    waiting_metadata: { text: "⚠️ 等待确认物种", cls: "badge-warn" },
    ready: { text: "已就绪 · 排队待投递", cls: "badge-active" },
    submitted: { text: "已投递 SGE 队列", cls: "badge-active" },
    running: { text: "计算节点高速运行中", cls: "badge-active" },
    done: { text: "已归档完成 (SSD已清理)", cls: "badge-ok" },
    failed: { text: "运行失败", cls: "badge-err" },
    blocked: { text: "⚠️ 安全拦截 · 待确认", cls: "badge-warn" },
    ignored: { text: "🔕 跳过自动生信 (数据已留存)", cls: "badge-muted" },
  };

  const MAIL_DECISION_MAP = {
    accepted: { text: "✅ 已接管交付", cls: "badge-ok" },
    attention: { text: "⚠️ 待人工确认", cls: "badge-warn" },
    filtered: { text: "⚪ 自动过滤", cls: "badge-muted" },
    baseline: { text: "⏭️ 历史基线跳过", cls: "badge" },
    ignored_manual: { text: "🔕 人工已忽略", cls: "badge-muted" },
    blocked: { text: "🛑 校验拦截", cls: "badge-err" },
  };

  function esc(str) {
    return String(str == null ? "" : str)
      .replace(/&/g, "&amp;")
      .replace(/</g, "&lt;")
      .replace(/>/g, "&gt;")
      .replace(/"/g, "&quot;");
  }

  function showToast(msg) {
    const el = document.getElementById("toast");
    el.textContent = msg;
    el.classList.remove("hidden");
    clearTimeout(showToast._t);
    showToast._t = setTimeout(() => el.classList.add("hidden"), 4500);
  }

  async function loadViewer() {
    const pill = document.getElementById("viewer-pill");
    try {
      const resp = await fetch("api/me", { credentials: "same-origin" });
      const data = await resp.json();
      if (data && data.authenticated && data.viewer) {
        isAuthenticated = true;
        pill.textContent = "👤 " + (data.viewer.username || "已登录管理员");
      } else {
        isAuthenticated = false;
        pill.textContent = "👀 访客只读视图";
      }
    } catch (_) {
      isAuthenticated = false;
      pill.textContent = "👀 本地/只读视图";
    }
  }

  function renderTunnelStatus(tunnel, probeOk) {
    const pill = document.getElementById("tunnel-pill");
    const banner = document.getElementById("tunnel-alert-banner");
    const t = tunnel || {};
    const st = t.state || (probeOk ? "up" : "suspect");

    if (st === "up" && probeOk !== false) {
      const lat = t.latency_ms ? ` (${t.latency_ms}ms)` : "";
      pill.className = "pill pill-live";
      pill.textContent = `🟢 内网跳板机在线${lat}`;
      banner.classList.add("hidden");
      banner.innerHTML = "";
      return;
    }

    if (st === "suspect") {
      pill.className = "pill pill-warn";
      pill.textContent = "🟡 跳板机波动重试中";
      banner.classList.add("hidden");
      banner.innerHTML = "";
      return;
    }

    // Confirmed DOWN (or live probe failed while down)
    const isPlanned = Boolean(t.maintenance_label) && !t.post_maintenance_escalated;
    pill.className = isPlanned ? "pill pill-warn" : "pill pill-err";
    pill.textContent = isPlanned ? "ℹ️ 跳板机计划停电离线" : "🔴 内网跳板机已断联";

    banner.className = "panel tunnel-banner" + (isPlanned ? " planned" : "");
    const title = isPlanned
      ? `ℹ️ 计划维护窗口离线：${t.maintenance_label}`
      : `🚨 云准内网 Windows 跳板机连接中断（${t.last_error_short || "无法访问内网集群"}）`;
    const detail = t.last_error_detail || "云服务器当前无法通过反向隧道连接云准内网集群，下方集群指标暂显上次在线缓存。";
    const metaParts = [];
    if (t.down_since) metaParts.push(`断联起始: ${t.down_since}`);
    if (t.last_ok_at) metaParts.push(`上次正常在线: ${t.last_ok_at}`);
    if (t.last_alert_summary) metaParts.push(`邮件预警: ${t.last_alert_summary}`);
    metaParts.push("公网收信不受影响：断联期间新收到的交付邮件将自动安全排队，待跳板机恢复后自动接力下载");

    banner.innerHTML = `
      <div style="font-size:14.5px;font-weight:700;color:${isPlanned ? "#0369a1" : "#b91c1c"}">${esc(title)}</div>
      <div style="font-size:12.5px;margin-top:4px;color:#334155">${esc(detail)}</div>
      <div class="meta-text" style="margin-top:6px">${metaParts.map(esc).join("  ·  ")}</div>
    `;
  }

  function renderShimoAndDispatchStatus(shimoSync, pauseDispatch, ledger) {
    const pill = document.getElementById("shimo-pill");
    if (pill) {
      const st = (shimoSync || {}).state || "";
      const cnt = (ledger || {}).shimo_records || (shimoSync || {}).resolved_count || 0;
      if (st === "auth_expired") {
        pill.className = "pill pill-err";
        pill.textContent = "🔴 石墨登录态已过期";
        pill.title = (shimoSync || {}).last_error || "需重新扫一次微信二维码";
      } else if (st === "ok") {
        pill.className = "pill pill-live";
        pill.textContent = `🟢 石墨自动查表在线 (${cnt}条)`;
        pill.title = "最近同步: " + ((shimoSync || {}).last_sync_ok_at || "--");
      } else {
        pill.className = "pill pill-muted";
        pill.textContent = `📋 石墨台账 (${cnt}条)`;
      }
    }
    const gBadge = document.getElementById("guardrail-badge");
    if (gBadge) {
      if (pauseDispatch) {
        gBadge.className = "badge badge-warn";
        gBadge.textContent = "⏸️ 已按指令暂停集群 qsub 投递";
      } else {
        gBadge.className = "badge badge-ok";
        gBadge.textContent = "4 道护栏守护中";
      }
    }
  }

  function renderKPIs(data) {
    const ms = data.mail_stats || {};
    const batches = data.mail_batches || [];
    const samples = data.samples || [];
    const ledger = data.species_ledger_stats || {};
    const doneSamples = samples.filter((s) => s.status === "done").length;
    const runSamples = samples.filter((s) => s.status === "running" || s.status === "submitted").length;
    const waitSamples = samples.filter((s) => s.status === "waiting_metadata" || s.status === "blocked" || s.status === "failed").length;
    const notifiedBatches = batches.filter((b) => b.notified_at).length;
    const doneBatches = batches.filter((b) => b.batch_status === "done").length;

    document.getElementById("kpi-strip").innerHTML = `
      <div class="kpi-card">
        <div class="kpi-label">📬 邮箱累计巡检邮件</div>
        <div class="kpi-val">${ms.total || 0} <span style="font-size:13px;font-weight:600;color:#64748b">封</span></div>
        <div class="kpi-sub">接管 ${(ms.accepted || 0) + (ms.attention || 0)} · 自动过滤 ${ms.filtered || 0} · 历史基线 ${ms.baseline || 0}</div>
      </div>
      <div class="kpi-card">
        <div class="kpi-label">📦 交付邮件批次</div>
        <div class="kpi-val">${batches.length} <span style="font-size:13px;font-weight:600;color:#64748b">批</span></div>
        <div class="kpi-sub">全链路完成 ${doneBatches} 批 · 待人工确认 ${(data.attention_items || []).length} 项</div>
      </div>
      <div class="kpi-card">
        <div class="kpi-label">🧬 纳管单细胞样本</div>
        <div class="kpi-val">${doneSamples} / ${samples.length} <span style="font-size:13px;font-weight:600;color:#059669">已归档</span></div>
        <div class="kpi-sub">计算中 ${runSamples} · 待确认/阻断 ${waitSamples}</div>
      </div>
      <div class="kpi-card">
        <div class="kpi-label">✉️ 自动回执 & 物种台账</div>
        <div class="kpi-val">${notifiedBatches} <span style="font-size:13px;font-weight:600;color:#64748b">封回执已发</span></div>
        <div class="kpi-sub">石墨台账 ${ledger.shimo_records || 0} 条 · 手动指定 ${ledger.manual_overrides || 0} 条</div>
      </div>
    `;
  }

  function renderStepper(steps) {
    const grid = document.getElementById("stepper-grid");
    grid.innerHTML = (steps || [])
      .map((s) => {
        const icon = s.state === "done" ? "✓" : s.idx;
        return `
          <div class="step-card ${esc(s.state)}">
            <div class="step-num">${esc(icon)}</div>
            <div>
              <div class="step-title">${esc(s.title)}</div>
              <div class="step-desc">${esc(s.desc)}</div>
            </div>
          </div>
        `;
      })
      .join("");
  }

  function renderAttention(items) {
    const panel = document.getElementById("attention-panel");
    const list = document.getElementById("attention-list");
    const badge = document.getElementById("attention-count");
    if (!items || items.length === 0) {
      panel.classList.add("hidden");
      list.innerHTML = "";
      return;
    }
    panel.classList.remove("hidden");
    badge.textContent = `${items.length} 项待确认`;

    list.innerHTML = items
      .map((it) => {
        let actions = "";
        let extraChips = "";
        if (it.kind === "failed_task") {
          actions = `
            <div class="topbar-actions">
              <button class="btn btn-sm btn-ghost btn-task-action" data-task="${esc(it.task_id)}" data-action="ignore" type="button">忽略此批次</button>
              <button class="btn btn-sm btn-primary btn-task-action" data-task="${esc(it.task_id)}" data-action="release" data-is-retry="1" type="button">🔄 修复后重新下载</button>
            </div>
          `;
        } else if (it.kind === "held_task") {
          if (it.unknown_samples && it.unknown_samples.length) {
            extraChips = `<div class="chip-row">${it.unknown_samples.map((u) => `<span class="chip chip-warn">${esc(u)}</span>`).join("")}</div>`;
          }
          actions = `
            <div class="topbar-actions">
              <button class="btn btn-sm btn-ghost btn-task-action" data-task="${esc(it.task_id)}" data-action="ignore" type="button">忽略此批次</button>
              <button class="btn btn-sm btn-warn btn-task-action" data-task="${esc(it.task_id)}" data-action="release" type="button">确认放行下载</button>
            </div>
          `;
        } else if (it.kind === "missing_species") {
          if (it.allow_quick_species === false) {
            actions = `
              <div class="topbar-actions">
                <span class="badge badge-warn">待与生信确认集群参考基因组路径</span>
              </div>
            `;
          } else {
            const opts = (it.species_options && it.species_options.length)
              ? it.species_options
              : [
                  { code: "Homo_sapiens", label: "人类 (GRCh38)", btn_cls: "btn-primary" },
                  { code: "Mus_musculus", label: "小鼠 (mm10)", btn_cls: "btn-ok" },
                ];
            actions = `
              <div class="topbar-actions">
                ${opts
                  .map(
                    (o) =>
                      `<button class="btn btn-sm ${esc(o.btn_cls || "btn-ghost")} btn-set-species" data-sample="${esc(it.sample_id)}" data-species="${esc(o.code)}" type="button">设为: ${esc(o.label)}</button>`
                  )
                  .join("")}
              </div>
            `;
          }
        } else if (it.kind === "blocked_sample" && it.group_key) {
          actions = `
            <div class="topbar-actions">
              <button class="btn btn-sm btn-ghost btn-sample-action" data-group="${esc(it.group_key)}" data-sample="${esc(it.sample_id)}" data-action="ignore" type="button">忽略此样本 (不跑生信)</button>
              <button class="btn btn-sm btn-ghost btn-view-log" data-group="${esc(it.group_key)}" data-sample="${esc(it.sample_id)}" type="button">查看日志排查</button>
            </div>
          `;
        }
        return `
          <div class="attention-item">
            <div class="attention-main">
              <div class="attention-title">${esc(it.title)}</div>
              <div class="attention-reason">${esc(it.reason)}</div>
              ${extraChips}
            </div>
            ${actions}
          </div>
        `;
      })
      .join("");

    bindActionButtons(list);
  }

  function renderSampleCardHTML(s) {
    const stInfo = SAMPLE_STATUS_MAP[s.status] || { text: s.status, cls: "badge" };
    const cardCls =
      s.status === "done"
        ? "done"
        : s.status === "running" || s.status === "submitted"
        ? "running"
        : s.status === "waiting_metadata" || s.status === "blocked" || s.status === "failed"
        ? "attention"
        : "";
    const sp = s.species || {};
    const sub = s.substage || { step: 0, total: 6, label: "", percent: 0 };
    const m = s.metrics || {};

    let metricsHtml = "";
    if (s.status === "done" && Object.keys(m).length > 0) {
      const pickCI = (...keys) => {
        for (const k of keys) {
          if (m[k]) return m[k];
        }
        for (const k of keys) {
          const kl = k.toLowerCase();
          for (const [mk, mv] of Object.entries(m)) {
            if (mk.trim().toLowerCase() === kl && mv) return mv;
          }
        }
        return "";
      };
      const pick = [
        ["捕获细胞数", pickCI("Estimated Number of Cells", "Estimated number of cell", "Cells", "Annotated Cells")],
        ["平均 Reads/Cell", pickCI("Mean Reads per Cell", "Mean Raw Reads per Cell")],
        ["中位基因数/Cell", pickCI("Median Genes per Cell")],
        ["有效 Barcode", pickCI("Valid Barcodes", "cDNA Valid barcodes")],
        ["测序饱和度", pickCI("Sequencing Saturation")],
        ["基因组比对率", pickCI("Reads Mapped to Genome", "Mapped to genome", "Reads mapped to probe set")],
      ].filter((x) => x[1]);
      metricsHtml = `
        <div class="metrics-grid">
          ${pick
            .map(
              ([k, v]) => `
            <div class="metric-item">
              <div class="meta-text">${esc(k)}</div>
              <div class="metric-val">${esc(v)}</div>
            </div>`
            )
            .join("")}
        </div>
      `;
    }

    let speciesQuickBtns = "";
    if (s.status === "waiting_metadata") {
      if (s.shimo_unresolved_status === "unsupported_species") {
        speciesQuickBtns = `
          <div class="meta-text" style="margin-top:6px">
            石墨登记物种尚未配置当前平台默认参考基因组，待与生信确认集群路径后接入
          </div>
        `;
      } else {
        const opts = (s.species_options && s.species_options.length)
          ? s.species_options
          : [
              { code: "Homo_sapiens", short: "人类", btn_cls: "btn-primary" },
              { code: "Mus_musculus", short: "小鼠", btn_cls: "btn-ok" },
            ];
        speciesQuickBtns = `
          <div class="topbar-actions" style="flex-wrap:wrap">
            <span class="meta-text">手动指定 (已对齐基因组):</span>
            ${opts
              .map(
                (o) =>
                  `<button class="btn btn-sm ${esc(o.btn_cls || "btn-ghost")} btn-set-species" data-sample="${esc(s.sample_id)}" data-species="${esc(o.code)}" type="button">设为: ${esc(o.short || o.label)}</button>`
              )
              .join("")}
          </div>
        `;
      }
    }

    let flexHtml = "";
    const flexList = s.flex_samples || [];
    if (flexList.length > 0) {
      const flexChips = flexList
        .map((fs) => {
          const origHint = fs.original_name && fs.original_name !== fs.sample_id ? `原名: ${fs.original_name}` : fs.sample_id;
          const cellTxt = fs.cells ? ` · ${fs.cells} cells` : "";
          const label = `${fs.sample_id} [${fs.probe_barcode_ids}]${cellTxt}`;
          if (fs.has_report) {
            const url = `api/web-summary?group=${encodeURIComponent(s.group_key)}&sub=${encodeURIComponent(fs.sample_id)}`;
            return `<a class="chip" style="text-decoration:none;color:#0369a1;border-color:#7dd3fc;background:#f0f9ff" href="${url}" target="_blank" rel="noopener" title="${esc(origHint)} (点击打开该子样本 QC 报告)">📊 ${esc(label)}</a>`;
          }
          return `<span class="chip" title="${esc(origHint)}">${esc(label)}</span>`;
        })
        .join("");
      flexHtml = `
        <div class="chip-row" style="margin-top:6px">
          <span class="meta-text">Flex 拆分子样本 (${flexList.length}):</span>
          ${flexChips}
        </div>
      `;
    }

    let actionsHtml = "";
    if (s.sge_job_id) {
      actionsHtml += `<button class="btn btn-sm btn-ghost btn-view-log" data-group="${esc(s.group_key)}" data-sample="${esc(s.sample_id)}" type="button">查看 SGE 日志</button>`;
    }
    if (s.status === "blocked" && s.group_key && !s.group_key.startsWith("UPCOMING-")) {
      actionsHtml += `<button class="btn btn-sm btn-ghost btn-sample-action" data-group="${esc(s.group_key)}" data-sample="${esc(s.sample_id)}" data-action="ignore" type="button">忽略此样本 (不跑生信)</button>`;
    } else if (s.status === "ignored" && s.group_key) {
      actionsHtml += `<button class="btn btn-sm btn-ghost btn-sample-action" data-group="${esc(s.group_key)}" data-sample="${esc(s.sample_id)}" data-action="release" type="button">🔄 恢复自动计算</button>`;
    }
    if (s.has_web_summary && flexList.length <= 1) {
      actionsHtml += `<a class="btn btn-sm btn-ok" href="api/web-summary?group=${encodeURIComponent(s.group_key)}" target="_blank" rel="noopener">打开官方 QC 报告</a>`;
      actionsHtml += `<a class="btn btn-sm btn-ghost" href="api/web-summary?group=${encodeURIComponent(s.group_key)}&download=1" title="下载原始 10x web_summary.html 到本地电脑">⬇️ 下载原版</a>`;
    }

    return `
      <div class="sample-card ${cardCls}">
        <div class="sample-head">
          <span class="sample-id">${esc(s.sample_id)}</span>
          <span class="badge ${stInfo.cls}">${esc(stInfo.text)}</span>
        </div>

        <div class="kv-grid">
          <span class="kv-label">物种/基因组</span>
          <span><strong>${esc(sp.label || "待定")}</strong> <span class="mono meta-text">(${esc(sp.genome || "")})</span></span>
          <span class="kv-label">建库/石墨号</span>
          <span>${esc(s.kit_category)} <span class="mono meta-text">[${esc(s.shimo_base_id || s.sample_id)}]</span></span>
          <span class="kv-label">生信流程</span>
          <span class="mono">${esc(s.engine)}</span>
          <span class="kv-label">计算节点</span>
          <span>${esc(s.target_node || "待分配")} ${s.sge_job_id ? `<span class="badge badge-active">Job #${esc(s.sge_job_id)} (${esc(s.sge_live_state || s.status)})</span>` : ""}</span>
          <span class="kv-label">归档路径</span>
          <span class="mono meta-text">${esc(s.archive_dir || "--")}</span>
        </div>

        <div class="progress-box">
          <div class="progress-stats">
            <span>子阶段 (${sub.step}/${sub.total}): ${esc(sub.label)}</span>
            <span>${sub.percent}%</span>
          </div>
          <div class="progress-track">
            <div class="progress-fill ${s.status === "done" ? "done" : ""}" style="width: ${sub.percent}%"></div>
          </div>
        </div>

        ${flexHtml}
        ${s.reason ? `<div class="badge badge-warn" style="white-space:normal;line-height:1.4">${esc(s.reason)}</div>` : ""}
        ${speciesQuickBtns}
        ${metricsHtml}
        ${actionsHtml ? `<div class="topbar-actions">${actionsHtml}</div>` : ""}
      </div>
    `;
  }

  function renderDeliverySubcardHTML(d) {
    const vName = VENDOR_NAMES[d.vendor] || d.vendor;
    const p = d.progress || {};
    const md5 = d.md5 || {};
    let stageBadge = `<span class="badge">排队等待拉取</span>`;
    let pct = p.percent != null ? p.percent : 0;
    let barCls = "";
    let statusLine = "";
    let actionBtns = "";

    if (d.manual_ignored) {
      stageBadge = `<span class="badge badge-muted">人工已确认忽略</span>`;
      statusLine = d.error || "已忽略此批次，不执行自动下载";
    } else if (d.phase_a_stage === "downloading") {
      stageBadge = `<span class="badge badge-active">阶段 ② 云端高速下载中</span>`;
      statusLine = `实时速度: ${p.speed || "计算中"}  |  已拉取: ${p.downloaded || "--"} / ${p.total || d.estimated_gb + "GB"}  |  预计剩余: ${p.eta || "--"}`;
    } else if (d.phase_a_stage === "verifying_md5") {
      stageBadge = `<span class="badge badge-warn">阶段 ③ MD5 完整性校验中</span>`;
      pct = 100;
      statusLine = `下载已 100% 完成，正在集群执行逐文件 md5sum -c 核验 (已通过: ${md5.ok_count || 0} 个文件)...`;
    } else if (d.status === "done") {
      stageBadge = `<span class="badge badge-ok">阶段 ①~④ 全部完成 (下载 + MD5 + 软链重命名)</span>`;
      pct = 100;
      barCls = "done";
      statusLine = `MD5 校验通过 (${md5.ok_count || (d.samples || []).length * 2} 个文件 OK) · 标准化目录: ${d.standardized_dir || d.output_dir}`;
    } else if (d.status === "failed") {
      stageBadge = `<span class="badge badge-err">❌ 云端下载失败 (已重试 ${d.attempts || 0} 次)</span>`;
      statusLine = d.error || "云端下载执行失败，请检查配置或网络后重试";
      actionBtns = `
        <div class="topbar-actions" style="margin-top:8px">
          <button class="btn btn-sm btn-ghost btn-task-action" data-task="${esc(d.full_id)}" data-action="ignore" type="button">忽略此批次</button>
          <button class="btn btn-sm btn-primary btn-task-action" data-task="${esc(d.full_id)}" data-action="release" data-is-retry="1" type="button">🔄 修复后重新下载</button>
        </div>
      `;
    } else if (d.status === "blocked") {
      const isDiskHold = (d.error || "").includes("磁盘安全护栏");
      const hasUnknown = d.unknown_samples && d.unknown_samples.length > 0;
      stageBadge = isDiskHold
        ? `<span class="badge badge-warn">⏸️ 磁盘空间不足 · 清理后自动续跑</span>`
        : hasUnknown
        ? `<span class="badge badge-warn">⚠️ 陌生样本号安全暂停</span>`
        : `<span class="badge badge-warn">⚠️ 下载阻断待处理</span>`;
      statusLine = d.error || "检测到不确定编号，等待人工确认";
      actionBtns = `
        <div class="topbar-actions" style="margin-top:8px">
          <button class="btn btn-sm btn-ghost btn-task-action" data-task="${esc(d.full_id)}" data-action="ignore" type="button">忽略此批次</button>
          <button class="btn btn-sm btn-warn btn-task-action" data-task="${esc(d.full_id)}" data-action="release" type="button">${isDiskHold ? "立即重试下载" : "确认放行下载"}</button>
        </div>
      `;
    }

    const sampleChips = (d.samples || []).map((s) => `<span class="chip">${esc(s)}</span>`).join("");
    const unknownChips = (d.unknown_samples || []).map((u) => `<span class="chip chip-warn">未知前缀: ${esc(u)}</span>`).join("");

    return `
      <div class="delivery-subcard">
        <div class="delivery-top">
          <div>
            <strong>阶段 ①~④ 云端源：${esc(vName)}</strong>
            ${d.is_supplement ? '<span class="badge badge-warn">补测批次</span>' : ""}
            <div class="mono meta-text">${esc(d.address)}</div>
          </div>
          <div>${stageBadge}</div>
        </div>
        <div class="progress-box">
          <div class="progress-stats">
            <span>${esc(statusLine)}</span>
            <span>${pct != null ? pct.toFixed(2) + "%" : "--"}</span>
          </div>
          <div class="progress-track">
            <div class="progress-fill ${barCls}" style="width: ${Math.min(100, Math.max(0, pct))}%"></div>
          </div>
        </div>
        <div class="chip-row">
          <span class="meta-text">识别样本:</span>
          ${sampleChips}
          ${unknownChips}
          ${!sampleChips && !unknownChips ? '<span class="meta-text">下载完成后从目录识别</span>' : ""}
        </div>
        ${actionBtns}
      </div>
    `;
  }

  function renderMailBatches(batches) {
    document.getElementById("mail-batch-summary").textContent = `${batches.length} 封交付邮件批次`;
    const wrap = document.getElementById("mail-batches-list");
    if (!batches.length) {
      wrap.innerHTML = `<div class="meta-text">当前尚无已接管的交付邮件批次（新厂商交付邮件到达后将自动按邮件归类展示在此）。</div>`;
      return;
    }

    wrap.innerHTML = batches
      .map((b) => {
        const isCollapsed = collapsedBatches.has(b.batch_key);
        const badgeCls =
          b.batch_status === "done"
            ? "badge-ok"
            : b.batch_status === "running"
            ? "badge-active"
            : b.batch_status === "attention"
            ? "badge-warn"
            : "badge-muted";
        const vName = VENDOR_NAMES[b.vendor] || b.vendor;
        const notifyTag = b.notified_at
          ? `<span class="badge badge-ok">✉️ 已发完成回执 (${esc(b.notified_at)})</span>`
          : `<span class="badge badge-muted">✉️ 待全部样本完成后发信</span>`;

        const deliveriesHtml = (b.deliveries || []).map(renderDeliverySubcardHTML).join("");
        const samplesHtml = (b.samples || []).length
          ? `
            <div class="batch-samples-title">
              <span>阶段 ⑤~⑥：本邮件内样本生信计算与质控明细（共 ${b.samples.length} 例样本 · 已完成 ${b.sample_counts.done} 例）</span>
            </div>
            <div class="samples-grid">
              ${b.samples.map(renderSampleCardHTML).join("")}
            </div>
          `
          : `<div class="meta-text">该邮件当前无标准可投递样本（若因未识别前缀暂停，请先在上方确认忽略或放行）。</div>`;

        return `
          <div class="mail-batch-card status-${esc(b.batch_status)}">
            <div class="mail-batch-header" data-toggle-batch="${esc(b.batch_key)}">
              <div class="mail-batch-title-wrap">
                <div class="mail-batch-subject">
                  <span>${isCollapsed ? "▶" : "▼"} 📧 ${esc(b.subject)}</span>
                  ${b.is_supplement ? '<span class="badge badge-warn">补测/加测</span>' : ""}
                </div>
                <div class="mail-batch-meta">
                  <span>厂商: <strong>${esc(vName)}</strong></span>
                  ${b.sender ? `<span>发件人: ${esc(b.sender)}</span>` : ""}
                  ${b.date_cst && b.date_cst !== "--" ? `<span>邮件时间: ${esc(b.date_cst)}</span>` : ""}
                  ${b.mailbox && b.mailbox !== "--" ? `<span>收件箱: ${esc(b.mailbox)}${b.uid ? " (UID " + esc(b.uid) + ")" : ""}</span>` : ""}
                </div>
              </div>
              <div class="topbar-actions">
                ${notifyTag}
                <span class="badge ${badgeCls}">${esc(b.batch_badge)}</span>
              </div>
            </div>
            <div class="mail-batch-body ${isCollapsed ? "hidden" : ""}">
              ${deliveriesHtml}
              ${samplesHtml}
            </div>
          </div>
        `;
      })
      .join("");

    wrap.querySelectorAll("[data-toggle-batch]").forEach((hdr) => {
      hdr.addEventListener("click", () => {
        const key = hdr.getAttribute("data-toggle-batch");
        if (collapsedBatches.has(key)) collapsedBatches.delete(key);
        else collapsedBatches.add(key);
        if (latestData) renderMailBatches(latestData.mail_batches || []);
      });
    });

    bindActionButtons(wrap);
  }

  function renderMailAudit(records, stats) {
    const s = stats || {};
    document.getElementById("mail-audit-badge").textContent =
      `累计巡检 ${s.total || 0} 封 · 接管 ${s.accepted || 0} · 待确认 ${s.attention || 0} · 过滤 ${s.filtered || 0} · 基线跳过 ${s.baseline || 0}`;

    const tabs = [
      { id: "all", label: `全部邮件 (${s.total || 0})` },
      { id: "accepted", label: `✅ 已接管交付 (${s.accepted || 0})` },
      { id: "attention", label: `⚠️ 待人工确认 (${(s.attention || 0) + (s.blocked || 0)})` },
      { id: "filtered", label: `⚪ 自动过滤 (${s.filtered || 0})` },
      { id: "baseline", label: `⏭️ 历史基线跳过 (${(s.baseline || 0) + (s.ignored_manual || 0)})` },
    ];

    const tabsWrap = document.getElementById("mail-filter-tabs");
    tabsWrap.innerHTML = tabs
      .map(
        (t) =>
          `<button type="button" class="tab-btn ${currentAuditTab === t.id ? "active" : ""}" data-audit-tab="${esc(t.id)}">${esc(t.label)}</button>`
      )
      .join("");
    tabsWrap.querySelectorAll("[data-audit-tab]").forEach((btn) => {
      btn.addEventListener("click", () => {
        currentAuditTab = btn.getAttribute("data-audit-tab");
        if (latestData) renderMailAudit(latestData.mail_audit || [], latestData.mail_stats || {});
      });
    });

    const q = (auditSearchQuery || "").trim().toLowerCase();
    const filtered = (records || []).filter((r) => {
      if (currentAuditTab === "accepted" && r.decision !== "accepted") return false;
      if (currentAuditTab === "attention" && r.decision !== "attention" && r.decision !== "blocked") return false;
      if (currentAuditTab === "filtered" && r.decision !== "filtered") return false;
      if (currentAuditTab === "baseline" && r.decision !== "baseline" && r.decision !== "ignored_manual") return false;
      if (q) {
        const hay = `${r.subject} ${r.sender} ${r.reason} ${r.uid} ${r.mailbox}`.toLowerCase();
        if (!hay.includes(q)) return false;
      }
      return true;
    });

    const tableWrap = document.getElementById("mail-audit-table-wrap");
    if (!filtered.length) {
      tableWrap.innerHTML = `<div class="meta-text" style="padding:14px">当前筛选条件下暂无匹配的邮件记录。</div>`;
      return;
    }

    tableWrap.innerHTML = `
      <table>
        <thead>
          <tr>
            <th style="width:148px">邮件时间 (CST)</th>
            <th style="width:190px">收件箱 / UID</th>
            <th style="width:185px">发件人</th>
            <th>邮件主题</th>
            <th style="width:128px">系统判定</th>
            <th style="width:290px">过滤 / 接管原因说明</th>
          </tr>
        </thead>
        <tbody>
          ${filtered
            .map((r) => {
              const dInfo = MAIL_DECISION_MAP[r.decision] || { text: r.decision, cls: "badge" };
              const rowStyle =
                r.decision === "attention" || r.decision === "blocked"
                  ? "background:#fffdf5"
                  : r.decision === "accepted"
                  ? "background:#f8fffc"
                  : "";
              return `
                <tr style="${rowStyle}">
                  <td class="mono">${esc(r.date_cst)}</td>
                  <td class="mono">${esc(r.mailbox)}<br><span class="meta-text">UID ${esc(r.uid)}</span></td>
                  <td>${esc(r.sender)}</td>
                  <td><strong>${esc(r.subject)}</strong></td>
                  <td><span class="badge ${dInfo.cls}">${esc(dInfo.text)}</span></td>
                  <td>${esc(r.reason)}</td>
                </tr>
              `;
            })
            .join("")}
        </tbody>
      </table>
    `;
  }

  function renderCluster(cluster) {
    const wrap = document.getElementById("cluster-overview");
    const nodes = cluster.nodes || {};
    const ssd = cluster.node_ssd || {};

    const nodeCards = ["node01", "node02", "master01"]
      .filter((n) => nodes[n])
      .map((name) => {
        const n = nodes[name];
        const isMaster = name === "master01";
        const loadPct = n.load != null ? Math.min(100, Math.round((n.load / n.nthr) * 100)) : 0;
        const memPct = n.mem_total_gb > 0 ? Math.min(100, Math.round((n.mem_used_gb / n.mem_total_gb) * 100)) : 0;
        const ssdInfo = ssd[name];
        const ssdLine = ssdInfo
          ? `<div class="meter-row"><div class="meter-head"><span>本地 NVMe SSD (/share1) 余量</span><strong>${ssdInfo.free_gb} GB 可用</strong></div></div>`
          : `<div class="meter-row meta-text">角色: 管理节点 (已自动排除投递，零干扰)</div>`;

        return `
          <div class="node-card">
            <div class="sample-head">
              <strong>🖥️ ${esc(name)} (${n.nthr} 线程)</strong>
              <span class="badge ${isMaster ? "" : "badge-ok"}">${isMaster ? "管理节点 · 避让" : "计算节点 · 允许投递"}</span>
            </div>
            <div class="meter-row">
              <div class="meter-head"><span>CPU Load</span><span>${n.load != null ? n.load.toFixed(2) : "--"} / ${n.nthr}</span></div>
              <div class="progress-track"><div class="progress-fill" style="width:${loadPct}%"></div></div>
            </div>
            <div class="meter-row">
              <div class="meter-head"><span>内存 (可用 ${n.mem_avail_gb}G)</span><span>${n.mem_used_gb}G / ${n.mem_total_gb}G</span></div>
              <div class="progress-track"><div class="progress-fill" style="width:${memPct}%"></div></div>
            </div>
            ${ssdLine}
          </div>
        `;
      })
      .join("");

    const quotaPct = Math.min(100, Math.round(((cluster.home_used_gb || 0) / (cluster.home_quota_gb || 2800)) * 100));
    const workList =
      (cluster.ssd_workdirs || []).map((w) => `<div class="mono">${esc(w.node)}: ${esc(w.size)} (${esc(w.path)})</div>`).join("") ||
      "<span class='meta-text'>当前无临时中间目录 (空闲或已自动清理)</span>";

    const storageCard = `
      <div class="node-card">
        <div class="sample-head">
          <strong>💾 存储盘水位 & 4 道护栏</strong>
          <span class="badge badge-ok">并发 ${cluster.active_guests04_jobs || 0}/${cluster.max_concurrent_jobs || 2}</span>
        </div>
        <div class="meter-row">
          <div class="meter-head"><span>guests04 空间配额</span><span>${cluster.home_used_gb}G / ${cluster.home_quota_gb}G 红线</span></div>
          <div class="progress-track"><div class="progress-fill done" style="width:${quotaPct}%"></div></div>
        </div>
        <div class="meter-row">
          <div class="meter-head"><span>/share 共享存储盘余量</span><strong>${cluster.share_free_gb} GB (底线 ≥${cluster.min_share_free_gb}G)</strong></div>
        </div>
        <div class="meter-row">
          <div class="meta-text">单任务限额: ${cluster.local_cores} 核 / ${cluster.local_mem_gb}G 内存 / nice -n ${cluster.nice_level}</div>
        </div>
        <div class="meter-row">
          <div class="meta-text">SSD 活跃工作区:</div>
          ${workList}
        </div>
      </div>
    `;

    wrap.innerHTML = nodeCards + storageCard;

    const jobs = cluster.qstat_all || [];
    const qWrap = document.getElementById("qstat-table-wrap");
    if (!jobs.length) {
      qWrap.innerHTML = `<div class="meta-text">当前 SGE 队列无运行作业。</div>`;
    } else {
      qWrap.innerHTML = `
        <table>
          <thead><tr><th>Job ID</th><th>用户</th><th>名称</th><th>状态</th><th>队列/节点</th><th>启动时间</th></tr></thead>
          <tbody>
            ${jobs
              .map(
                (j) => `
              <tr style="${j.user === "guests04" ? "background:#eff6ff;font-weight:600" : ""}">
                <td class="mono">${esc(j.job_id)}</td>
                <td>${esc(j.user)}</td>
                <td class="mono">${esc(j.name)}</td>
                <td>${esc(j.state)}</td>
                <td class="mono">${esc(j.queue)}</td>
                <td class="mono">${esc(j.start_at)}</td>
              </tr>`
              )
              .join("")}
          </tbody>
        </table>
      `;
    }
  }

  function bindActionButtons(root) {
    root.querySelectorAll(".btn-view-log").forEach((btn) => {
      btn.addEventListener("click", (e) => {
        e.stopPropagation();
        openLogModal(btn.dataset.group, btn.dataset.sample);
      });
    });

    root.querySelectorAll(".btn-set-species").forEach((btn) => {
      btn.addEventListener("click", async (e) => {
        e.stopPropagation();
        if (!isAuthenticated) {
          showToast("请先登录 CatsCo 账号后再执行物种指定操作");
          return;
        }
        const sid = btn.dataset.sample;
        const sp = btn.dataset.species;
        btn.disabled = true;
        try {
          const resp = await fetch("api/set-species", {
            method: "POST",
            credentials: "same-origin",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify({ sample_id: sid, species: sp }),
          });
          const res = await resp.json();
          if (!resp.ok || !res.ok) {
            showToast("❌ " + (res.error || "设置失败"));
          } else {
            showToast(`✅ 已将 ${sid} 物种设为 ${res.label}，正在触发调度器投递！`);
            setTimeout(refreshOverview, 1200);
          }
        } catch (err) {
          showToast("请求异常: " + err);
        } finally {
          btn.disabled = false;
        }
      });
    });

    root.querySelectorAll(".btn-task-action").forEach((btn) => {
      btn.addEventListener("click", async (e) => {
        e.stopPropagation();
        if (!isAuthenticated) {
          showToast("请先登录 CatsCo 账号后再执行人工确认操作");
          return;
        }
        const tid = btn.dataset.task;
        const act = btn.dataset.action;
        const isRetry = btn.dataset.isRetry === "1";
        const confirmMsg =
          act === "ignore"
            ? "确认忽略该邮件批次吗？（系统将不再提示，也不下载该批次数据）"
            : isRetry
            ? "确认重置重试次数并重新启动云端下载吗？"
            : "确认放行该邮件批次进入下载队列吗？（对于未知编号样本，下载后仍需确认流程才会运行生信）";
        if (!window.confirm(confirmMsg)) return;
        btn.disabled = true;
        try {
          const resp = await fetch("api/task-action", {
            method: "POST",
            credentials: "same-origin",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify({ task_id: tid, action: act }),
          });
          const res = await resp.json();
          if (!resp.ok || !res.ok) {
            showToast("❌ " + (res.error || "操作失败"));
          } else {
            showToast(act === "ignore" ? "✅ 已标记忽略该批次" : "✅ 已放行该批次进入下载队列");
            refreshOverview();
          }
        } catch (err) {
          showToast("请求异常: " + err);
        } finally {
          btn.disabled = false;
        }
      });
    });

    root.querySelectorAll(".btn-sample-action").forEach((btn) => {
      btn.addEventListener("click", async (e) => {
        e.stopPropagation();
        if (!isAuthenticated) {
          showToast("请先登录 CatsCo 账号后再执行样本确认操作");
          return;
        }
        const gk = btn.dataset.group;
        const sid = btn.dataset.sample || gk;
        const act = btn.dataset.action;
        const confirmMsg =
          act === "ignore"
            ? `确认跳过样本 ${sid} 的自动生信计算吗？（集群已下载的原始 FASTQ 与软链将继续保留，后续可随时恢复）`
            : `确认恢复样本 ${sid} 进入自动生信调度队列吗？`;
        if (!window.confirm(confirmMsg)) return;
        btn.disabled = true;
        try {
          const resp = await fetch("api/sample-action", {
            method: "POST",
            credentials: "same-origin",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify({ group_key: gk, action: act }),
          });
          const res = await resp.json();
          if (!resp.ok || !res.ok) {
            showToast("❌ " + (res.error || "操作失败"));
          } else {
            showToast(act === "ignore" ? `✅ 已将样本 ${sid} 标记为跳过自动生信` : `✅ 已恢复样本 ${sid} 自动计算`);
            refreshOverview();
          }
        } catch (err) {
          showToast("请求异常: " + err);
        } finally {
          btn.disabled = false;
        }
      });
    });
  }

  async function openLogModal(groupKey, sampleId) {
    const modal = document.getElementById("log-modal");
    const title = document.getElementById("modal-title");
    const body = document.getElementById("modal-body");
    title.textContent = `${sampleId} (${groupKey}) — SGE 实时日志尾部`;
    body.textContent = "正在从集群读取日志...";
    modal.classList.remove("hidden");
    try {
      const resp = await fetch(`api/job-log?group=${encodeURIComponent(groupKey)}`);
      const data = await resp.json();
      body.textContent = data.log || "(空)";
    } catch (e) {
      body.textContent = "读取失败: " + e;
    }
  }

  async function submitShimoPaste() {
    if (!isAuthenticated) {
      showToast("请先登录 CatsCo 账号后再导入物种台账");
      return;
    }
    const ta = document.getElementById("shimo-tsv-input");
    const btn = document.getElementById("btn-submit-shimo");
    const text = (ta.value || "").trim();
    if (!text) {
      showToast("请先粘贴石墨表格行");
      return;
    }
    btn.disabled = true;
    try {
      const resp = await fetch("api/import-shimo-tsv", {
        method: "POST",
        credentials: "same-origin",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ tsv_text: text }),
      });
      const res = await resp.json();
      if (!resp.ok || !res.ok) {
        showToast("❌ " + (res.error || "导入失败"));
      } else {
        showToast(`✅ 成功导入 ${res.imported} 条物种记录（当前台账共 ${res.total} 条），已触发样本匹配！`);
        ta.value = "";
        document.getElementById("species-modal").classList.add("hidden");
        setTimeout(refreshOverview, 1200);
      }
    } catch (err) {
      showToast("导入异常: " + err);
    } finally {
      btn.disabled = false;
    }
  }

  async function refreshOverview() {
    try {
      const resp = await fetch("api/overview");
      const data = await resp.json();
      latestData = data;
      document.getElementById("server-time").textContent =
        `最后更新: ${data.server_time}` + (data.probe_ok ? " · 集群探针在线" : " · 本地状态缓存");
      renderTunnelStatus(data.tunnel || {}, data.probe_ok);
      renderShimoAndDispatchStatus(data.shimo_sync || {}, Boolean(data.pause_dispatch), data.species_ledger_stats || {});
      renderKPIs(data);
      renderStepper(data.stepper || []);
      renderAttention(data.attention_items || []);
      renderMailBatches(data.mail_batches || []);
      renderMailAudit(data.mail_audit || [], data.mail_stats || {});
      renderCluster(data.cluster || {});
      document.getElementById("app-logs").textContent = (data.logs || []).join("\n") || "(暂无日志)";
      const ledger = data.species_ledger_stats || {};
      document.getElementById("ledger-status-hint").textContent =
        `当前已存石墨记录 ${ledger.shimo_records || 0} 条 · 手动指定 ${ledger.manual_overrides || 0} 条`;
    } catch (e) {
      document.getElementById("server-time").textContent = "刷新异常: " + e;
    }
  }

  function injectProgressToChat() {
    if (!latestData) {
      showToast("数据尚未加载完成，请稍后再试");
      return;
    }
    const ms = latestData.mail_stats || {};
    const lines = [
      `来自 云准 · 生信交付监控台 V2 实时摘要 (${latestData.server_time})：`,
      `- 邮箱巡检: 共 ${ms.total || 0} 封 (接管 ${ms.accepted || 0} · 待确认 ${ms.attention || 0} · 自动过滤 ${ms.filtered || 0} · 历史基线跳过 ${ms.baseline || 0})`,
    ];
    (latestData.mail_batches || []).forEach((b) => {
      lines.push(`- 邮件批次《${b.subject}》: ${b.batch_badge} ${b.notified_at ? "[已发回执]" : ""}`);
      (b.samples || []).forEach((s) => {
        const sp = (s.species || {}).label || "";
        lines.push(`  · ${s.sample_id} [${sp}]: ${s.status} ${s.target_node ? "@" + s.target_node : ""}`);
      });
    });
    const summaryText = lines.join("\n");

    const api = window.CatsCoAnnotations;
    if (!api || typeof api.instance !== "function" || !api.instance()) {
      if (navigator.clipboard && navigator.clipboard.writeText) {
        navigator.clipboard.writeText(summaryText).then(
          () => showToast("当前不在 CatsCo 会话侧栏内，已将进度摘要复制到剪贴板！"),
          () => showToast("请在 CatsCo 会话右侧侧栏中打开本应用以直接注入消息")
        );
      } else {
        showToast("请在 CatsCo 会话右侧侧栏中打开本应用以直接注入消息");
      }
      return;
    }
    const inst = api.instance();
    inst.onComposeAck(({ accepted, reason }) => {
      if (accepted) showToast("✅ 已将进度摘要注入到当前会话！");
      else showToast("注入未成功: " + reason);
    });
    inst.proposeCompose({ text: summaryText });
  }

  document.getElementById("btn-refresh").addEventListener("click", refreshOverview);
  document.getElementById("btn-inject").addEventListener("click", injectProgressToChat);
  document.getElementById("modal-close").addEventListener("click", () => {
    document.getElementById("log-modal").classList.add("hidden");
  });
  document.getElementById("btn-species-modal").addEventListener("click", () => {
    document.getElementById("species-modal").classList.remove("hidden");
  });
  document.getElementById("species-modal-close").addEventListener("click", () => {
    document.getElementById("species-modal").classList.add("hidden");
  });
  document.getElementById("btn-submit-shimo").addEventListener("click", submitShimoPaste);
  document.getElementById("mail-search-input").addEventListener("input", (e) => {
    auditSearchQuery = e.target.value || "";
    if (latestData) renderMailAudit(latestData.mail_audit || [], latestData.mail_stats || {});
  });

  loadViewer();
  refreshOverview();
  setInterval(refreshOverview, 5000);
})();
