#!/usr/bin/env python3
"""Yunzhun Bioinfo Delivery & SGE Pipeline Full-Lifecycle Monitor V2 (CatsCo Artifact App).

Serves:
  - GET  /.well-known/catsco-app.json   (CatsCo Artifact identity contract v1)
  - GET  /api/me                        (Forwards viewer cookie/auth to CatsCo gateway)
  - GET  /api/overview                  (Mail-centric batches, inbox filter audit, attention center, cluster radar)
  - GET  /api/job-log?group=<key>       (Reads tail of sample SGE log)
  - GET  /api/web-summary?group=<key>   (Streams archived 10x web_summary.html safely)
  - POST /api/set-species               (Authenticated: assigns sample species in sample_metadata.yaml & triggers sync)
  - POST /api/import-shimo-tsv          (Authenticated: merges pasted Shimo TSV/CSV rows into shimo_species.tsv)
  - POST /api/task-action               (Authenticated: ignore or release a held unknown-prefix delivery task)
  - GET  / , /style.css , /app.js       (Zero-CDN, strict-CSP-compliant responsive UI)
"""

import argparse
import datetime
import email.utils
import json
import mimetypes
import os
import posixpath
import re
import shlex
import subprocess
import tempfile
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
from http import HTTPStatus
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

try:
    import fcntl
except ImportError:
    fcntl = None

try:
    import yaml  # Optional; lightweight fallback parser/writer also included
except ImportError:
    yaml = None


CST_TZ = datetime.timezone(datetime.timedelta(hours=8))

OBS_PROGRESS_RE = re.compile(
    r"\]\s*([0-9]+(?:\.[0-9]+)?)%\s+(?:tps:[0-9.]+\s+)?([0-9.]+\s*[KMGTP]?B/s|\?/s)\s+"
    r"(?:([0-9]+/[0-9]+)\s+)?([0-9.]+\s*[KMGTP]?B)/([0-9.]+\s*[KMGTP]?B)\s+([0-9hms]+)"
)

OSS_PROGRESS_RE = re.compile(
    r"Total num:\s*(\d+),\s*size:\s*([0-9,]+)\.\s*Dealed num:\s*(\d+)"
    r"(?:[^,]*),\s*OK size:\s*([0-9,]+),\s*Progress:\s*([0-9]+(?:\.[0-9]+)?)%"
)

ARIA2_PROGRESS_RE = re.compile(
    r"\[#[0-9a-fA-F]+\s+([0-9.]+[KMGTP]?i?B)/([0-9.]+[KMGTP]?i?B)\((\d+)%\)\s+CN:\d+\s+DL:([0-9.]+[KMGTP]?i?B)(?:\s+ETA:([^\]]+))?\]"
)

SEE_LOG_PATH_RE = re.compile(r"see\s+(/share/home/guests04/[^\s;]+?\.(?:log|txt))")

SAMPLE_PREFIX_INFO = [
    (re.compile(r"^(?:AM3)?(PHX)(\d{1,6}(?:-\d{1,2})?)$"), "PHX", "HX", "10X 3端 v4（GEMX）+表面蛋白", True, "cellranger-9.0.1"),
    (re.compile(r"^(?:AM3)?(HX)(\d{1,6}(?:-\d{1,2})?)$"), "HX", "HX", "10X 3端 v4（GEMX）", True, "cellranger-9.0.1"),
    (re.compile(r"^(?:AM3)?(PH)(\d{1,6}(?:-\d{1,2})?)$"), "PH", "H", "10X 3端 v3.1+表面蛋白", False, "cellranger-7.1.0"),
    (re.compile(r"^(?:AM3)?(H)(\d{1,6}(?:-\d{1,2})?)$"), "H", "H", "10X 3端 v3.1", False, "cellranger-7.1.0"),
    (re.compile(r"^(?:AM5)?(CFX|TFX|BFX|PFX|RFX|FX)(\d{1,6}(?:-\d{1,2})?)$"), "CFX", "FX", "10X 5端 v3（GEMX）", True, "cellranger-9.0.1"),
    (re.compile(r"^(?:AM5)?(CF|TF|BF|PF|RF|F)(\d{1,6}(?:-\d{1,2})?)$"), "CF", "F", "10X 5端 v2", False, "cellranger-7.1.0"),
    (re.compile(r"^(MA)(\d{1,6})([AG])$"), "MA", "MA", "10X Multiome ATAC+RNA", False, "cellranger-arc-2.0.2"),
    (re.compile(r"^(AT)(\d{1,6}(?:-\d{1,2})?)$"), "AT", "AT", "10X ATAC v2", False, "cellranger-atac-2.1.0"),
    (re.compile(r"(?i)^(Fix)(\d{1,6}(?:-\d{1,2})?)$"), "Fix", "Fix", "10X Flex", False, "cellranger-9.0.1"),
    (re.compile(r"(?i)^(20\d{6}-F)(\d{1,3})$"), "DateFlex", "DateFlex", "10X Flex", False, "cellranger-9.0.1"),
    (re.compile(r"^(CMGI|OMGI)(\d{1,6}(?:-\d{1,2})?)$"), "HUADA", "MGI", "华大 3端 C4", False, "dnbc4tools3.0"),
    (re.compile(r"^(HAT)(\d{1,6}(?:-\d{1,2})?)$"), "HAT", "HAT", "华大 ATAC", False, "huada-atac"),
]

SAFE_CODE_RE = re.compile(r"^[A-Za-z0-9._-]{2,48}$")


def infer_sample_hint(sample_id: str) -> dict:
    s = (sample_id or "").strip()
    for pat, fam, shimo_pfx, kit, gemx, engine in SAMPLE_PREFIX_INFO:
        m = pat.match(s)
        if m:
            serial = m.group(2)
            oa_id = f"{m.group(1).upper() if fam == 'DateFlex' else m.group(1)}{serial}" + (m.group(3).upper() if m.lastindex and m.lastindex >= 3 else "")
            base_id = oa_id if shimo_pfx == "DateFlex" else f"{shimo_pfx}{serial}"
            parent_id = base_id if shimo_pfx == "DateFlex" else f"{shimo_pfx}{serial.split('-', 1)[0]}"
            return {
                "recognized": True,
                "kit_category": kit,
                "is_gemx": gemx,
                "engine": engine,
                "family": fam,
                "oa_id": oa_id,
                "shimo_base_id": base_id,
                "shimo_parent_id": parent_id,
            }
    return {
        "recognized": False,
        "kit_category": "未识别前缀文库（需人工确认）",
        "is_gemx": False,
        "engine": "待人工确认",
        "family": "UNKNOWN",
        "oa_id": s,
        "shimo_base_id": s,
        "shimo_parent_id": s,
    }


def format_mail_datetime(raw_date: str) -> tuple:
    """Returns (sortable_epoch, formatted_cst_string)."""
    s = (raw_date or "").strip()
    if not s:
        return (0.0, "--")
    # Try ISO-8601 / RFC3339 first
    try:
        iso = s.replace("Z", "+00:00")
        dt = datetime.datetime.fromisoformat(iso)
        if dt.tzinfo is None:
            dt = dt.replace(tzinfo=datetime.timezone.utc)
        dt_cst = dt.astimezone(CST_TZ)
        return (dt.timestamp(), dt_cst.strftime("%Y-%m-%d %H:%M:%S"))
    except Exception:
        pass
    # Try RFC 2822 email Date header
    try:
        dt = email.utils.parsedate_to_datetime(s)
        if dt.tzinfo is None:
            dt = dt.replace(tzinfo=datetime.timezone.utc)
        dt_cst = dt.astimezone(CST_TZ)
        return (dt.timestamp(), dt_cst.strftime("%Y-%m-%d %H:%M:%S"))
    except Exception:
        return (0.0, s)


def parse_simple_sample_metadata(path: Path) -> dict:
    if not path.is_file():
        return {}
    raw = path.read_text(encoding="utf-8", errors="replace")
    if yaml is not None:
        try:
            doc = yaml.safe_load(raw) or {}
            return doc.get("samples") or {}
        except Exception:
            pass
    samples = {}
    in_samples = False
    cur_sample = None
    for line in raw.splitlines():
        if not line.strip() or line.strip().startswith("#"):
            continue
        indent = len(line) - len(line.lstrip(" "))
        stripped = line.strip()
        if indent == 0:
            in_samples = stripped.startswith("samples:")
            cur_sample = None
        elif in_samples and indent == 2 and stripped.endswith(":"):
            cur_sample = stripped[:-1].strip()
            samples[cur_sample] = {}
        elif in_samples and cur_sample and indent >= 4 and ":" in stripped:
            k, v = stripped.split(":", 1)
            samples[cur_sample][k.strip()] = v.strip().strip('"').strip("'")
    return samples


def parse_shimo_tsv_map(path: Path) -> dict:
    """Reads shimo_species.tsv into an uppercase lookup dict {CODE: {'species': ...}}."""
    if not path.is_file():
        return {}
    out = {}
    raw = path.read_text(encoding="utf-8-sig", errors="replace")
    sep = "\t" if "\t" in raw else ","
    id_col, sp_col, client_col, name_col = -1, -1, -1, -1
    for line in raw.splitlines():
        if not line.strip():
            continue
        cols = [c.strip() for c in line.split(sep)]
        lower_cols = [c.lower() for c in cols]
        # Header check
        h_id = next((i for i, h in enumerate(lower_cols) if h in ("测序标号", "测序编号", "文库编号", "样本编号", "样品编号", "sample_id", "sample")), -1)
        h_sp = next((i for i, h in enumerate(lower_cols) if h in ("物种名称", "物种", "样本物种", "species")), -1)
        if h_id >= 0 and h_sp >= 0:
            id_col, sp_col = h_id, h_sp
            client_col = next((i for i, h in enumerate(lower_cols) if h in ("客户单位", "客户名称", "客户", "client")), -1)
            name_col = next((i for i, h in enumerate(lower_cols) if h in ("样品名称", "样本名称", "sample_name")), -1)
            continue
        code, sp, client, sname = "", "", "", ""
        if id_col >= 0 and sp_col >= 0:
            code = cols[id_col] if id_col < len(cols) else ""
            sp = cols[sp_col] if sp_col < len(cols) else ""
            client = cols[client_col] if 0 <= client_col < len(cols) else ""
            sname = cols[name_col] if 0 <= name_col < len(cols) else ""
        elif len(cols) >= 2:
            code, sp = cols[0], cols[1]
        if code and sp:
            rec = {"species": sp, "client_name": client, "sample_name": sname, "source": "shimo_tsv"}
            out[code.upper()] = rec
            hint = infer_sample_hint(code)
            if hint["recognized"]:
                out[hint["oa_id"].upper()] = rec
                out[hint["shimo_base_id"].upper()] = rec
    return out


def atomic_write_text(target: Path, content: str, mode: int = 0o600):
    target.parent.mkdir(parents=True, exist_ok=True)
    fd, tmp_name = tempfile.mkstemp(prefix=f".{target.name}.", suffix=".tmp", dir=str(target.parent))
    try:
        with os.fdopen(fd, "w", encoding="utf-8", newline="\n") as f:
            f.write(content)
            f.flush()
            os.fsync(f.fileno())
        os.chmod(tmp_name, mode)
        os.replace(tmp_name, str(target))
    finally:
        if os.path.exists(tmp_name):
            try:
                os.remove(tmp_name)
            except OSError:
                pass


def species_display(sp: str, family: str = "") -> dict:
    s = (sp or "").strip()
    low = s.lower().replace("-", "_").replace(" ", "_")
    is_huada = (family or "").upper() == "HUADA"
    if low in ("homo_sapiens", "human", "人", "人类", "grch38", "hg38", "hsapiens"):
        return {
            "code": "Homo_sapiens",
            "label": "人类 (Homo sapiens)",
            "genome": "huada/gencode.v32" if is_huada else "refdata-gex-GRCh38-2020-A",
            "supported": True,
        }
    if low in ("mus_musculus", "mouse", "鼠", "小鼠", "mm10", "grcm38", "mmusculus"):
        return {
            "code": "Mus_musculus",
            "label": "小鼠 (Mus musculus)",
            "genome": "huada/gencode.vM23" if is_huada else "refdata-gex-mm10-2020-A",
            "supported": True,
        }
    if low in ("rattus_norvegicus", "rat", "大鼠", "rn6", "rn7", "mratbn7", "mratbn7.2"):
        if is_huada:
            return {
                "code": "Rattus_norvegicus",
                "label": "大鼠 (Rattus norvegicus)",
                "genome": "Rattus_norvegicus/transcriptome/huada",
                "supported": True,
            }
        return {
            "code": "Rattus_norvegicus",
            "label": "大鼠 (Rattus norvegicus)",
            "genome": "10x大鼠待确认 (Rn6 / mRatBN7.2)",
            "supported": False,
        }
    if low in ("danio_rerio", "daniorerio", "zebrafish", "斑马鱼", "grcz11", "grcz11.115", "grcz11_115"):
        if not is_huada:
            return {
                "code": "Danio_rerio",
                "label": "斑马鱼 (Danio rerio)",
                "genome": "Danio_rerio/transcriptome/GRCz11.115",
                "supported": True,
            }
        return {
            "code": "Danio_rerio",
            "label": "斑马鱼 (Danio rerio)",
            "genome": "华大斑马鱼待确认",
            "supported": False,
        }
    if not low:
        return {"code": "", "label": "待关联物种", "genome": "待台账同步或指定", "supported": False}
    return {"code": s, "label": f"{s} (待对齐基因组)", "genome": "需与生信确认参考基因组路径", "supported": False}


def aligned_species_options(family: str) -> list:
    if (family or "").upper() == "HUADA":
        return [
            {"code": "Homo_sapiens", "label": "人类 (gencode.v32)", "short": "人类", "btn_cls": "btn-primary"},
            {"code": "Mus_musculus", "label": "小鼠 (gencode.vM23)", "short": "小鼠", "btn_cls": "btn-ok"},
            {"code": "Rattus_norvegicus", "label": "大鼠 (Huada Rat)", "short": "大鼠", "btn_cls": "btn-warn"},
        ]
    return [
        {"code": "Homo_sapiens", "label": "人类 (GRCh38)", "short": "人类", "btn_cls": "btn-primary"},
        {"code": "Mus_musculus", "label": "小鼠 (mm10)", "short": "小鼠", "btn_cls": "btn-ok"},
        {"code": "Danio_rerio", "label": "斑马鱼 (GRCz11.115)", "short": "斑马鱼", "btn_cls": "btn-warn"},
    ]


def detect_cellranger_substage(log_tail: str, status: str, missing_roles: list = None, pause_dispatch: bool = False) -> dict:
    if status == "done":
        return {"step": 6, "total": 6, "label": "已完成成果归档 & 本地 SSD 清理", "percent": 100}
    if status == "ignored":
        return {"step": 4, "total": 6, "label": "原始数据已下载校验并建好软链 · 按确认跳过自动生信计算", "percent": 100}
    if status == "waiting_libraries":
        role_labels = {"gex": "主转录组(C)", "tcr": "TCR(T)", "bcr": "BCR(B)", "huada_cdna": "华大cDNA", "huada_oligo": "华大Oligo"}
        miss_txt = "、".join(role_labels.get(r, r) for r in (missing_roles or [])) or "配对文库"
        return {"step": 0, "total": 6, "label": f"等待分批下机：同一样品尚缺 {miss_txt}，齐套后自动合并计算", "percent": 0}
    if status == "waiting_metadata":
        return {"step": 0, "total": 6, "label": "暂停中：等待物种信息确认后投递计算节点", "percent": 0}
    if status == "blocked":
        return {"step": 0, "total": 6, "label": "已安全拦截：不在自动编码规则内，等待人工确认流程", "percent": 0}
    if status == "failed":
        return {"step": 0, "total": 6, "label": "计算异常终止：请查看 SGE 日志", "percent": 0}
    if status not in ("running", "submitted"):
        if pause_dispatch:
            return {"step": 0, "total": 6, "label": "数据与物种均已就绪 · 当前按指令暂停集群 qsub 投递", "percent": 0}
        return {"step": 0, "total": 6, "label": "已就绪 · 等待计算节点空闲槽位", "percent": 0}
    if not log_tail.strip() or status == "submitted":
        return {"step": 1, "total": 6, "label": "SGE 队列已接单，准备启动本地 NVMe 工作区", "percent": 10}

    text = log_tail
    if "STAGE='archive'" in text or "Saving pipestance info" in text or "Pipestance completed successfully" in text or "Analysis Finished Elapsed Time" in text:
        return {"step": 6, "total": 6, "label": "回传归档 outs/ 至 /share 并清理本地 SSD", "percent": 95}
    if any(k in text for k in ("MULTI_REPORTER", "SUMMARIZE_REPORTS", "CLUSTERING", "RUN_PCA", "RUN_TSNE", "RUN_UMAP", "CHOOSE_CLOUPE", "Generating analysis report", "Performing dimensionality reduction")):
        return {"step": 5, "total": 6, "label": "降维聚类 & 生成官方质控报告", "percent": 84}
    if any(k in text for k in ("SORT_BY_POS", "WRITE_POS_BAM", "MERGE_POS_BAM", "INDEX_POS_BAM", "ATTACH_BCS_AND_UMIS", "Generating position-sorted BAM")):
        return {"step": 4, "total": 6, "label": "合成并排序基因组比对 BAM", "percent": 68}
    if any(k in text for k in ("ALIGN_AND_COUNT", "INITIAL_ALIGN_AND_COUNT", "SUBSAMPLE_BARCODES", "Performing read alignment and UMI counting", "Generating raw gene expression matrix")):
        return {"step": 3, "total": 6, "label": "STAR 参考基因组比对 & UMI 表达矩阵定量", "percent": 48}
    if any(k in text for k in ("MAKE_SHARD", "BARCODE_CORRECTION", "MAKE_CORRECTION_MAP", "WRITE_BARCODE_INDEX", "Starting oligo library filtering", "Starting cDNA library filtering")):
        return {"step": 2, "total": 6, "label": "FASTQ 分片 & 细胞 Barcode 校验纠错", "percent": 26}
    return {"step": 1, "total": 6, "label": "生信运行时初始化 & 输入/基因组预检", "percent": 14}


class TelemetryCollector:
    def __init__(self, base_dir: Path, ssh_alias: str, cache_ttl: float = 4.0):
        self.base_dir = base_dir
        self.ssh_alias = ssh_alias
        self.cache_ttl = cache_ttl
        self._lock = threading.Lock()
        self._cached_at = 0.0
        self._cached_remote = {}

    def read_json(self, rel: str, default):
        p = self.base_dir / rel
        if not p.is_file():
            return default
        try:
            return json.loads(p.read_text(encoding="utf-8", errors="replace"))
        except Exception:
            return default

    def read_tail_lines(self, rel: str, max_lines: int = 35) -> list:
        p = self.base_dir / rel
        if not p.is_file():
            return []
        try:
            lines = p.read_text(encoding="utf-8", errors="replace").splitlines()
            return lines[-max_lines:]
        except Exception:
            return []

    def trigger_analysis_sync_async(self):
        binary = self.base_dir / "bin" / "yunzhun-oss"
        cfg = self.base_dir / "config.yaml"
        if not binary.is_file() or not cfg.is_file():
            return
        try:
            subprocess.Popen(
                [str(binary), "-c", str(cfg), "-execute", "-analysis-only"],
                cwd=str(self.base_dir),
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
            )
        except Exception:
            pass

    def update_sample_species(self, sample_id: str, species: str) -> dict:
        sid = (sample_id or "").strip()
        if not sid or not SAFE_CODE_RE.match(sid):
            raise ValueError("样本编号格式不合法")
        hint = infer_sample_hint(sid)
        sp_info = species_display(species, hint["family"])
        if sp_info["code"] not in ("Homo_sapiens", "Mus_musculus", "Rattus_norvegicus", "Danio_rerio") or not sp_info["supported"]:
            if sp_info["code"] == "Rattus_norvegicus":
                raise ValueError("10x 平台大鼠参考基因组尚未与生信确认（集群存在 Rn6 与 mRatBN7.2 两版），当前仅华大平台已启用大鼠自动分析")
            if sp_info["code"] == "Danio_rerio":
                raise ValueError("华大平台斑马鱼参考基因组尚未配置，当前仅 10x 平台已启用斑马鱼 (GRCz11.115) 自动分析")
            raise ValueError("当前仅支持指定已与云准对齐参考基因组的物种（10x: 人类/小鼠/斑马鱼；华大: 人类/小鼠/大鼠）")

        meta_path = self.base_dir / "sample_metadata.yaml"
        existing = parse_simple_sample_metadata(meta_path)
        updated = {}
        for k, v in existing.items():
            if isinstance(v, dict):
                updated[str(k)] = dict(v)
        entry = updated.get(sid, {})
        entry["species"] = sp_info["code"]
        updated[sid] = entry

        if yaml is not None:
            content = yaml.safe_dump({"samples": updated}, allow_unicode=True, sort_keys=True)
        else:
            lines = ["samples:"]
            for k in sorted(updated.keys()):
                lines.append(f"  {k}:")
                for fk, fv in sorted(updated[k].items()):
                    lines.append(f"    {fk}: {json.dumps(str(fv), ensure_ascii=False)}")
            content = "\n".join(lines) + "\n"

        atomic_write_text(meta_path, content, mode=0o600)
        self.trigger_analysis_sync_async()
        return {"ok": True, "sample_id": sid, "species": sp_info["code"], "label": sp_info["label"]}

    def import_shimo_tsv(self, tsv_text: str) -> dict:
        text = (tsv_text or "").strip()
        if not text:
            raise ValueError("粘贴内容为空")
        if len(text) > 2_000_000:
            raise ValueError("单次粘贴文本过大（上限 2MB）")

        tsv_path = self.base_dir / "shimo_species.tsv"
        # Preserve full 9-column canonical schema:
        # [0:测序标号, 1:物种名称, 2:建库类型, 3:预期文库, 4:客户单位, 5:样品名称, 6:来源工作表, 7:Flex子样本, 8:蛋白标签明细]
        records = {}
        order_keys = []
        if tsv_path.is_file():
            for line in tsv_path.read_text(encoding="utf-8-sig", errors="replace").splitlines()[1:]:
                parts = line.split("\t")
                if len(parts) >= 2 and parts[0].strip() and parts[1].strip():
                    while len(parts) < 9:
                        parts.append("")
                    c = parts[0].strip()
                    ku = c.upper()
                    if ku not in records:
                        order_keys.append(ku)
                    records[ku] = [p.strip() for p in parts[:9]]

        sep = "\t" if "\t" in text else ","
        id_col, sp_col, cl_col, nm_col = -1, -1, -1, -1
        imported = 0
        known_sp_tokens = {
            "人", "人类", "human", "homo_sapiens", "homo sapiens", "grch38", "hg38",
            "鼠", "小鼠", "mouse", "mus_musculus", "mus musculus", "mm10", "grcm38",
            "大鼠", "rat", "rattus_norvegicus", "斑马鱼", "zebrafish", "猪", "pig", "食蟹猴", "猴", "恒河猴",
        }
        mgi_re = re.compile(r"(?i)^MGI\d{1,6}$")

        for raw_line in text.splitlines():
            if not raw_line.strip():
                continue
            cols = [c.strip() for c in raw_line.split(sep)]
            lows = [c.lower() for c in cols]
            h_id = next((i for i, h in enumerate(lows) if h in ("测序标号", "测序编号", "文库编号", "样本编号", "样品编号", "sample_id", "sample")), -1)
            h_sp = next((i for i, h in enumerate(lows) if h in ("物种名称", "物种", "样本物种", "species")), -1)
            if h_id >= 0 and h_sp >= 0:
                id_col, sp_col = h_id, h_sp
                cl_col = next((i for i, h in enumerate(lows) if h in ("客户单位", "客户名称", "客户", "client")), -1)
                nm_col = next((i for i, h in enumerate(lows) if h in ("样品名称", "样本名称", "sample_name")), -1)
                continue

            code, sp, cl, nm = "", "", "", ""
            if id_col >= 0 and sp_col >= 0:
                code = cols[id_col] if id_col < len(cols) else ""
                sp = cols[sp_col] if sp_col < len(cols) else ""
                cl = cols[cl_col] if 0 <= cl_col < len(cols) else ""
                nm = cols[nm_col] if 0 <= nm_col < len(cols) else ""
            elif len(cols) == 2 and SAFE_CODE_RE.match(cols[0]) and cols[1]:
                code, sp = cols[0], cols[1]
            else:
                # Headerless full Shimo row paste fallback
                for c in cols:
                    if not c:
                        continue
                    if not code and (infer_sample_hint(c)["recognized"] or mgi_re.match(c)):
                        code = c
                        continue
                    if not sp and c.lower() in known_sp_tokens:
                        sp = c
            if code and sp and SAFE_CODE_RE.match(code):
                ku = code.upper()
                prev = records.get(ku, [code, "", "", "", "", "", "manual_paste", "", ""])
                if ku not in records:
                    order_keys.append(ku)
                records[ku] = [
                    code,
                    sp,
                    prev[2],
                    prev[3],
                    cl or prev[4],
                    nm or prev[5],
                    prev[6] or "manual_paste",
                    prev[7],
                    prev[8],
                ]
                imported += 1

        if imported == 0:
            raise ValueError("未在粘贴内容中识别到有效的【测序标号 + 物种名称】记录（可直接从石墨复制包含表头的多行，或按 `FX486\t小鼠` 格式粘贴）")

        out_lines = ["测序标号\t物种名称\t建库类型\t预期文库\t客户单位\t样品名称\t来源工作表\tFlex子样本\t蛋白标签明细"]
        for k in order_keys:
            if k in records:
                out_lines.append("\t".join(records[k]))
        atomic_write_text(tsv_path, "\n".join(out_lines) + "\n", mode=0o600)
        self.trigger_analysis_sync_async()
        return {"ok": True, "imported": imported, "total": len(records)}

    def apply_task_action(self, task_id: str, action: str) -> dict:
        tid_prefix = (task_id or "").strip()
        if not tid_prefix or action not in ("ignore", "release"):
            raise ValueError("无效的批次操作参数")

        state_path = self.base_dir / ".state" / "tasks.json"
        lock_path = self.base_dir / ".state" / "tasks.json.lock"
        if not state_path.is_file():
            raise ValueError("状态文件 tasks.json 不存在")

        lock_path.parent.mkdir(parents=True, exist_ok=True)
        with open(lock_path, "a+", encoding="utf-8") as lf:
            if fcntl is not None:
                fcntl.flock(lf.fileno(), fcntl.LOCK_EX)
            try:
                doc = json.loads(state_path.read_text(encoding="utf-8"))
                tasks = doc.get("tasks") or {}
                matched_id = next((k for k in tasks.keys() if k == tid_prefix or k.startswith(tid_prefix)), None)
                if not matched_id:
                    raise ValueError(f"未找到任务 {tid_prefix}")
                t = tasks[matched_id]
                mail_key = t.get("source_mail_key", "")
                msgs = doc.get("messages") or {}
                if action == "ignore":
                    t["manual_ignored"] = True
                    t["status"] = "blocked"
                    t["error"] = "已由人工确认忽略此批次（不执行下载与生信计算）"
                    if mail_key and mail_key in msgs:
                        msgs[mail_key]["decision"] = "ignored_manual"
                        msgs[mail_key]["filter_reason"] = "人工已确认忽略此批次（含未识别编号或无需自动处理）"
                elif action == "release":
                    t["manual_ignored"] = False
                    t["status"] = "pending"
                    t["attempts"] = 0
                    t["error"] = ""
                    if mail_key and mail_key in msgs:
                        msgs[mail_key]["decision"] = "accepted"
                        msgs[mail_key]["filter_reason"] = "人工已确认放行此交付批次，进入下载队列"
                t["updated_at"] = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
                atomic_write_text(state_path, json.dumps(doc, ensure_ascii=False, indent=2) + "\n", mode=0o600)
            finally:
                if fcntl is not None:
                    fcntl.flock(lf.fileno(), fcntl.LOCK_UN)
        return {"ok": True, "task_id": matched_id[:12], "action": action}

    def apply_sample_action(self, group_key: str, action: str) -> dict:
        gk = (group_key or "").strip()
        if not gk or action not in ("ignore", "release"):
            raise ValueError("无效的样本操作参数")

        state_path = self.base_dir / ".state" / "analysis.json"
        lock_path = self.base_dir / ".state" / "analysis.json.lock"
        if not state_path.is_file():
            raise ValueError("状态文件 analysis.json 不存在")

        lock_path.parent.mkdir(parents=True, exist_ok=True)
        with open(lock_path, "a+", encoding="utf-8") as lf:
            if fcntl is not None:
                fcntl.flock(lf.fileno(), fcntl.LOCK_EX)
            try:
                doc = json.loads(state_path.read_text(encoding="utf-8"))
                groups = doc.get("groups") or {}
                if gk not in groups:
                    raise ValueError(f"未找到样本组 {gk}")
                g = groups[gk]
                if g.get("status") in ("submitted", "running", "done"):
                    raise ValueError(f"样本当前状态为 {g.get('status')}，不支持忽略或重置")
                if action == "ignore":
                    g["manual_ignored"] = True
                    g["status"] = "blocked"
                    g["blocked_reason"] = "按生信确认无需自动运行生信计算（原始 FASTQ 与标准化软链已完整保留在集群）"
                elif action == "release":
                    g["manual_ignored"] = False
                    g["status"] = "waiting_libraries"
                    g["blocked_reason"] = ""
                    g["error"] = ""
                    g["attempts"] = 0
                g["updated_at"] = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
                atomic_write_text(state_path, json.dumps(doc, ensure_ascii=False, indent=2) + "\n", mode=0o600)
            finally:
                if fcntl is not None:
                    fcntl.flock(lf.fileno(), fcntl.LOCK_UN)
        if action == "release":
            self.trigger_analysis_sync_async()
        return {"ok": True, "group_key": gk, "action": action}

    def fetch_remote_probe(self, active_script_dirs: list, failed_log_paths: list = None) -> dict:
        now = time.time()
        with self._lock:
            if self._cached_remote and (now - self._cached_at) < self.cache_ttl:
                return self._cached_remote

        quoted_dirs = " ".join(shlex.quote(d) for d in active_script_dirs[:6] if d.startswith("/share/"))
        safe_err_logs = [p for p in (failed_log_paths or [])[:6] if p.startswith("/share/home/guests04/")]
        quoted_err_logs = " ".join(shlex.quote(p) for p in safe_err_logs)
        probe_sh = f"""
export PATH=/opt/gridengine/bin/lx-amd64:$PATH
echo "===QHOST==="
qhost 2>/dev/null || true
echo "===QSTAT_ALL==="
qstat -u '*' 2>/dev/null || true
echo "===DISK==="
df -BG -P /share /share1 /share1/node-01 /share1/node-02 2>/dev/null || true
echo "===HOME_DU==="
du -sBG /share/home/guests04 2>/dev/null || true
echo "===SSD_WORK==="
du -sh /share1/node-01/guests04/work/* /share1/node-02/guests04/work/* 2>/dev/null || true
echo "===GUESTS04_PROCS==="
ps -u guests04 -o pid,comm,args --no-headers 2>/dev/null || true
echo "===DL_LOGS==="
for v in xingyuan novogene haplox jiema skyseq; do
  dlog=$(ls -t /share/home/guests04/auto_deliver/raw/$v/.yunzhun/*/*/download.log /share/home/guests04/raw/$v/.yunzhun/*/*/download.log 2>/dev/null | head -n 1)
  if [ -n "$dlog" ]; then
    echo "@@VENDOR:$v@@FILE:$dlog"
    tr '\\r' '\\n' < "$dlog" | grep -v '^$' | tail -n 8
  fi
  mlog=$(ls -t /share/home/guests04/auto_deliver/raw/$v/.yunzhun/*/*/md5.log /share/home/guests04/raw/$v/.yunzhun/*/*/md5.log 2>/dev/null | head -n 1)
  if [ -n "$mlog" ] && [ -s "$mlog" ]; then
    echo "@@MD5:$v@@FILE:$mlog"
    cat "$mlog" | tail -n 30
  fi
done
echo "===STD_DIRS==="
find /share/home/guests04/auto_deliver/raw/*/deliveries/*/*/standardized /share/home/guests04/raw/*/deliveries/*/*/standardized -maxdepth 2 -mindepth 1 -type d 2>/dev/null | head -n 60 || true
echo "===SGE_LOGS==="
for sd in {quoted_dirs}; do
  if [ -f "$sd/sge.log" ]; then
    echo "@@SGELOG:$sd"
    tail -n 35 "$sd/sge.log"
  fi
done
echo "===ERR_LOGS==="
for elog in {quoted_err_logs}; do
  if [ -f "$elog" ]; then
    echo "@@ERRLOG:$elog"
    tr '\\r' '\\n' < "$elog" | grep -v '^$' | tail -n 10
  fi
done
"""
        try:
            proc = subprocess.run(
                ["ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=6", self.ssh_alias, "bash -s"],
                input=probe_sh.encode("utf-8"),
                capture_output=True,
                timeout=10,
            )
            if proc.returncode == 0:
                parsed = self._parse_probe_stdout(proc.stdout.decode("utf-8", errors="replace"))
                parsed["probe_ok"] = True
                parsed["probed_at"] = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
                with self._lock:
                    self._cached_remote = parsed
                    self._cached_at = time.time()
                return parsed
        except Exception as exc:
            with self._lock:
                if self._cached_remote:
                    fallback = dict(self._cached_remote)
                    fallback["probe_warning"] = str(exc)
                    return fallback
            return {"probe_ok": False, "probe_warning": str(exc)}

        return {"probe_ok": False}

    def _parse_probe_stdout(self, text: str) -> dict:
        sections = {}
        cur = None
        buf = []
        for line in text.splitlines():
            s = line.strip()
            if s.startswith("===") and s.endswith("===") and len(s) > 6:
                if cur is not None:
                    sections[cur] = "\n".join(buf)
                cur = s[3:-3]
                buf = []
            else:
                buf.append(line)
        if cur is not None:
            sections[cur] = "\n".join(buf)

        nodes = {}
        for line in sections.get("QHOST", "").splitlines():
            f = line.split()
            if len(f) >= 11 and f[0] not in ("HOSTNAME", "global") and not f[0].startswith("---"):
                def to_gb(tok):
                    tok = tok.upper()
                    if tok == "-":
                        return 0.0
                    mult = 1.0
                    if tok.endswith("T"):
                        mult, tok = 1024.0, tok[:-1]
                    elif tok.endswith("G"):
                        mult, tok = 1.0, tok[:-1]
                    elif tok.endswith("M"):
                        mult, tok = 1.0 / 1024.0, tok[:-1]
                    try:
                        return round(float(tok) * mult, 1)
                    except ValueError:
                        return 0.0

                tot = to_gb(f[7])
                used = to_gb(f[8])
                nodes[f[0]] = {
                    "hostname": f[0],
                    "nthr": int(f[5]) if f[5].isdigit() else 64,
                    "load": float(f[6]) if f[6] not in ("-", "") else None,
                    "mem_total_gb": tot,
                    "mem_used_gb": used,
                    "mem_avail_gb": round(max(0.0, tot - used), 1),
                }

        qstat_jobs = []
        for line in sections.get("QSTAT_ALL", "").splitlines():
            f = line.split()
            if len(f) >= 5 and f[0].isdigit():
                qstat_jobs.append({
                    "job_id": f[0],
                    "name": f[2],
                    "user": f[3],
                    "state": f[4],
                    "start_at": f"{f[5]} {f[6]}" if len(f) >= 7 else "",
                    "queue": f[7] if len(f) >= 8 else "",
                })

        disks = {}
        for line in sections.get("DISK", "").splitlines():
            f = line.split()
            if len(f) >= 6 and f[5].startswith("/"):
                def g_int(s):
                    s = re.sub(r"[^0-9]", "", s)
                    return int(s) if s else 0
                disks[f[5]] = {
                    "total_gb": g_int(f[1]),
                    "used_gb": g_int(f[2]),
                    "avail_gb": g_int(f[3]),
                    "use_pct": f[4],
                }

        home_used_gb = 0
        hm = sections.get("HOME_DU", "").split()
        if hm:
            digits = re.sub(r"[^0-9]", "", hm[0])
            home_used_gb = int(digits) if digits else 0

        ssd_workdirs = []
        for line in sections.get("SSD_WORK", "").splitlines():
            parts = line.strip().split(None, 1)
            if len(parts) == 2 and "guests04/work/" in parts[1]:
                node = "node01" if "node-01" in parts[1] else ("node02" if "node-02" in parts[1] else "master01")
                ssd_workdirs.append({"node": node, "size": parts[0], "path": parts[1]})

        procs = sections.get("GUESTS04_PROCS", "")
        comm_set = set()
        for pline in procs.splitlines():
            pfields = pline.split()
            if len(pfields) >= 2:
                comm_set.add(pfields[1].strip())
        active_baidu_tids = set(re.findall(r"/\.yunzhun/([0-9a-f]{64})/baidu_[^/\s]+/pull_baidu_svip\.py", procs))
        aria2_running = "aria2c" in comm_set
        dl_proc_running = bool(comm_set & {"obsutil", "ossutil64", "ossutil", "rayfile-c", "tosutil", "aria2c"})
        md5_running = ("md5sum" in comm_set) and not dl_proc_running

        dl_progress = {}
        md5_logs = {}
        cur_type, cur_vendor, cur_lines = None, None, []

        def flush_dl():
            if cur_type == "VENDOR" and cur_vendor:
                dl_progress[cur_vendor] = self._extract_dl_progress(cur_lines)
            elif cur_type == "MD5" and cur_vendor:
                ok_files = [l.split(": OK")[0].strip() for l in cur_lines if l.strip().endswith(": OK")]
                fail_files = [l.split(": FAILED")[0].strip() for l in cur_lines if ": FAILED" in l]
                md5_logs[cur_vendor] = {"ok_count": len(ok_files), "fail_count": len(fail_files), "ok_files": ok_files, "fail_files": fail_files, "raw": cur_lines[-12:]}

        for line in sections.get("DL_LOGS", "").splitlines():
            if line.startswith("@@VENDOR:"):
                flush_dl()
                cur_type = "VENDOR"
                cur_vendor = line.split("@@")[1].split(":", 1)[1]
                cur_lines = []
            elif line.startswith("@@MD5:"):
                flush_dl()
                cur_type = "MD5"
                cur_vendor = line.split("@@")[1].split(":", 1)[1]
                cur_lines = []
            else:
                cur_lines.append(line)
        flush_dl()

        std_dirs = [l.strip() for l in sections.get("STD_DIRS", "").splitlines() if l.strip()]

        sge_logs = {}
        cur_sd, sd_lines = None, []
        for line in sections.get("SGE_LOGS", "").splitlines():
            if line.startswith("@@SGELOG:"):
                if cur_sd:
                    sge_logs[cur_sd] = "\n".join(sd_lines)
                cur_sd = line.split(":", 1)[1].strip()
                sd_lines = []
            else:
                sd_lines.append(line)
        if cur_sd:
            sge_logs[cur_sd] = "\n".join(sd_lines)

        err_logs = {}
        cur_el, el_lines = None, []
        for line in sections.get("ERR_LOGS", "").splitlines():
            if line.startswith("@@ERRLOG:"):
                if cur_el:
                    err_logs[cur_el] = "\n".join(el_lines)
                cur_el = line.split(":", 1)[1].strip()
                el_lines = []
            else:
                el_lines.append(line)
        if cur_el:
            err_logs[cur_el] = "\n".join(el_lines)

        return {
            "nodes": nodes,
            "qstat_jobs": qstat_jobs,
            "disks": disks,
            "home_used_gb": home_used_gb,
            "ssd_workdirs": ssd_workdirs,
            "active_baidu_tids": active_baidu_tids,
            "aria2_running": aria2_running,
            "md5_running": md5_running,
            "dl_proc_running": dl_proc_running,
            "dl_progress": dl_progress,
            "md5_logs": md5_logs,
            "std_dirs": std_dirs,
            "sge_logs": sge_logs,
            "err_logs": err_logs,
        }

    def _extract_dl_progress(self, lines: list) -> dict:
        pct = None
        speed = ""
        files_ratio = ""
        downloaded = ""
        total = ""
        eta = ""
        finished_summary = ""
        def fmt_bytes(num_str: str) -> str:
            try:
                val = int(num_str.replace(",", ""))
            except ValueError:
                return num_str
            if val >= 1024 ** 3:
                return f"{val / (1024 ** 3):.2f}GB"
            if val >= 1024 ** 2:
                return f"{val / (1024 ** 2):.1f}MB"
            return f"{val}B"

        for line in reversed(lines):
            m = OBS_PROGRESS_RE.search(line)
            if m and pct is None:
                pct = float(m.group(1))
                speed = m.group(2)
                files_ratio = m.group(3) or ""
                downloaded = m.group(4)
                total = m.group(5)
                eta = m.group(6)
            m_oss = OSS_PROGRESS_RE.search(line)
            if m_oss and pct is None:
                tot_num, tot_sz, deal_num, ok_sz, oss_pct = m_oss.groups()
                pct = float(oss_pct)
                files_ratio = f"{deal_num}/{tot_num}"
                downloaded = fmt_bytes(ok_sz)
                total = fmt_bytes(tot_sz)
                speed = "ossutil 多并发拉取中"
            m_aria = ARIA2_PROGRESS_RE.search(line)
            if m_aria and pct is None:
                dl_sz, tot_sz, aria_pct, aria_spd, aria_eta = m_aria.groups()
                pct = float(aria_pct)
                downloaded = dl_sz
                total = tot_sz
                speed = f"{aria_spd}/s (SVIP 16线程)"
                eta = aria_eta or ""
            if "Succeed count" in line or "succeed" in line.lower():
                finished_summary = line.strip()
        return {
            "percent": pct,
            "speed": speed,
            "files_ratio": files_ratio,
            "downloaded": downloaded,
            "total": total,
            "eta": eta,
            "finished_summary": finished_summary,
            "raw_tail": lines[-5:],
        }

    def _lookup_local_species(self, raw_id: str, sample_meta: dict, shimo_map: dict) -> dict:
        hint = infer_sample_hint(raw_id)
        for cand in [raw_id, hint["oa_id"], hint["shimo_base_id"], hint.get("shimo_parent_id", "")]:
            if not cand:
                continue
            if cand in sample_meta and isinstance(sample_meta[cand], dict) and sample_meta[cand].get("species"):
                return sample_meta[cand]
            for k, v in sample_meta.items():
                if k.upper() == cand.upper() and isinstance(v, dict) and v.get("species"):
                    return v
            if cand.upper() in shimo_map:
                return shimo_map[cand.upper()]
        return {}

    def _humanize_task_error(self, raw_error: str, err_logs: dict) -> tuple:
        """Translates cryptic task rc=XX error strings & remote download.log tails into plain Chinese.
        Returns (friendly_cn_message, raw_log_detail).
        """
        raw = (raw_error or "").strip()
        if not raw:
            return ("", "")
        if "检测到未识别的样本编号" in raw or "已由人工确认忽略" in raw:
            return (raw, "")

        log_tail = ""
        m = SEE_LOG_PATH_RE.search(raw)
        if m:
            log_path = m.group(1)
            log_tail = (err_logs.get(log_path) or "").strip()

        combined = f"{raw}\n{log_tail}".lower()
        if ".ossutilconfig" in combined and "no such file" in combined:
            return (
                "云端下载技术报错（非生信/样本问题）：集群账号 guests04 缺少阿里云 OSS 访问凭证文件 (/share/home/guests04/.ossutilconfig)。配置好凭证后点击「修复后重新下载」即可。",
                log_tail or raw,
            )
        if "tosutil credentials not configured" in combined or ("please set ak" in combined and "configuration file" in combined):
            return (
                "等待集群火山云凭证就绪：/share/home/guests04/.tosutilconfig 当前仍为 tosutil 自动生成的空白模板（未填 AK/SK）。洪工将 download_user/.tosutilconfig 覆盖拷贝过来后，系统将在 2 分钟内自动开始下载，无需手动点击重试。",
                log_tail or raw,
            )
        if any(k in combined for k in ("invalidaccesskeyid", "signaturedoesnotmatch", "accessdenied", "statuscode=403", "403 forbidden")):
            return (
                "云端下载技术报错（云存储权限不足）：厂商 OSS/OBS 访问密钥失效或无权访问该交付路径，请核对厂商密钥后重新下载。",
                log_tail or raw,
            )
        if any(k in combined for k in ("nosuchbucket", "nosuchkey", "statuscode=404", "404 not found")):
            return (
                "云端下载技术报错（源路径不存在）：厂商云端 Bucket 或交付目录不存在（可能尚未释放完毕或已过期清理）。",
                log_tail or raw,
            )
        if "rc=71" in combined or "insufficient free disk space" in combined or "quota exceeded" in combined:
            m_av = re.search(r"avail=(\d+)g,\s*required>=(\d+)g", combined)
            if m_av:
                av_g, req_g = int(m_av.group(1)), int(m_av.group(2))
                res_g = req_g + 100
                return (
                    f"磁盘安全护栏暂停（空间恢复后自动续跑）：集群 /share 剩余 {av_g} GB（本批下载需 >= {req_g} GB）。清理集群空间至 >= {res_g} GB 后，系统将在 2 分钟内自动解封续跑，无需手动点击。",
                    log_tail or raw,
                )
            return (
                "磁盘安全护栏暂停（空间恢复后自动续跑）：集群 /share 剩余空间或配额不足以容纳本批次预估体积。清理集群空间达标后系统将在 2 分钟内自动解封续跑，无需手动点击。",
                log_tail or raw,
            )
        if "rc=67" in combined or "checksum" in combined or ": failed" in combined:
            return (
                "MD5 完整性校验未通过：下载过程中部分文件校验值不一致，请点击「修复后重新下载」重新拉取。",
                log_tail or raw,
            )
        if "duplicate target fastq slot" in combined:
            return (
                "标准软链重命名防呆拦截：同一交付目录内检测到同一样本与同 Lane 的多份同名 FASTQ（例如相邻补测目录前缀重叠），需核实去重后归并。",
                log_tail or raw,
            )
        if "rc=70" in combined or "download failed" in combined:
            first_err = ""
            if log_tail:
                for ln in reversed(log_tail.splitlines()):
                    if ln.strip():
                        first_err = ln.strip()
                        break
            msg = "云端下载执行失败（技术/网络报错，非样本编号问题）"
            if first_err:
                msg += f"：{first_err}"
            return (msg, log_tail or raw)
        return (raw, log_tail)

    def build_overview(self) -> dict:
        tasks_doc = self.read_json(".state/tasks.json", {"tasks": {}, "messages": {}})
        analysis_doc = self.read_json(".state/analysis.json", {"groups": {}})
        summary_doc = self.read_json(".state/live-summary.json", {})
        watchdog_doc = self.read_json(".state/tunnel-watchdog.json", {})
        shimo_sync_doc = self.read_json(".state/shimo-sync.json", {})
        sample_meta = parse_simple_sample_metadata(self.base_dir / "sample_metadata.yaml")
        shimo_map = parse_shimo_tsv_map(self.base_dir / "shimo_species.tsv")
        app_logs = self.read_tail_lines("logs/yunzhun-oss.log", 35)
        cfg_raw = ""
        try:
            cfg_raw = (self.base_dir / "config.yaml").read_text(encoding="utf-8", errors="replace")
        except Exception:
            pass
        pause_dispatch = bool(
            re.search(r"(?m)^\s*pause_dispatch:\s*true\b", cfg_raw)
            or re.search(r"(?m)^analysis:\s*\n\s*enabled:\s*false\b", cfg_raw)
        )
        m_hq = re.search(r"(?m)^\s*max_home_usage_gb:\s*(\d+)\b", cfg_raw)
        home_quota_gb = int(m_hq.group(1)) if m_hq else 5200
        m_mc = re.search(r"(?m)^\s*max_concurrent_jobs:\s*(\d+)\b", cfg_raw)
        max_concurrent_jobs = int(m_mc.group(1)) if m_mc else 4
        shimo_unres_all = (shimo_sync_doc or {}).get("unresolved") or {}

        groups_map = analysis_doc.get("groups") or {}
        tasks_map = tasks_doc.get("tasks") or {}
        messages_map = tasks_doc.get("messages") or {}

        active_script_dirs = [
            g.get("script_dir", "")
            for g in groups_map.values()
            if g and g.get("status") in ("submitted", "running", "failed") and g.get("script_dir")
        ]
        failed_log_paths = []
        for t in tasks_map.values():
            if t and t.get("status") in ("failed", "blocked") and t.get("error"):
                m_log = SEE_LOG_PATH_RE.search(t["error"])
                if m_log and m_log.group(1) not in failed_log_paths:
                    failed_log_paths.append(m_log.group(1))

        remote = self.fetch_remote_probe(active_script_dirs, failed_log_paths)
        qstat_by_id = {j["job_id"]: j for j in remote.get("qstat_jobs", [])}

        # Map task_id -> mail_key from messages_map as fallback for older tasks
        task_to_mail_key = {}
        for mkey, mrec in messages_map.items():
            if not mrec:
                continue
            for tid in (mrec.get("tasks") or []):
                task_to_mail_key[tid] = mkey

        # 1. Build Phase A delivery task objects
        deliveries_by_id = {}
        deliveries = []
        for tid, t in sorted(tasks_map.items(), key=lambda kv: kv[1].get("updated_at", ""), reverse=True):
            subj_chk = (t.get("source_subject") or "").strip()
            if "【生信自动交付完成】" in subj_chk or "[生信自动交付完成]" in subj_chk or "单细胞标准生信自动交付" in subj_chk:
                continue
            vendor = t.get("vendor", "")
            status = t.get("status", "pending")
            manual_ignored = bool(t.get("manual_ignored", False))
            raw_t_err = (t.get("error") or "").strip()
            baidu_active = (tid in (remote.get("active_baidu_tids") or set())) or (
                raw_t_err.startswith("BAIDU_PULL_ACTIVE") and (remote.get("dl_proc_running") or remote.get("md5_running"))
            )
            if baidu_active:
                status = "running"
                manual_ignored = False
                raw_t_err = ""
            has_started_dl = baidu_active or bool(t.get("output_dir")) or int(t.get("attempts") or 0) > 0
            prog = remote.get("dl_progress", {}).get(vendor, {}) if (status == "running" or (has_started_dl and status == "failed")) else {}
            md5_info = remote.get("md5_logs", {}).get(vendor, {}) if (status == "running" or (has_started_dl and status in ("done", "failed"))) else {}

            phase_a_stage = "queued"
            if manual_ignored:
                phase_a_stage = "ignored"
            elif status == "done":
                phase_a_stage = "standardized" if t.get("standardized_dir") else "verified"
            elif status == "running":
                if baidu_active:
                    phase_a_stage = "downloading" if remote.get("aria2_running") else "verifying_md5"
                elif remote.get("md5_running") or (prog.get("percent") is not None and prog.get("percent") >= 99.9 and not remote.get("dl_proc_running")):
                    phase_a_stage = "verifying_md5"
                else:
                    phase_a_stage = "downloading"
            elif status in ("failed", "blocked"):
                phase_a_stage = status

            mkey = t.get("source_mail_key") or task_to_mail_key.get(tid, "")
            mrec = messages_map.get(mkey) or {}
            _, notified_cst = format_mail_datetime(t.get("notified_at", ""))
            friendly_err, raw_err_log = self._humanize_task_error(raw_t_err, remote.get("err_logs") or {})

            d_obj = {
                "id": tid[:12],
                "full_id": tid,
                "vendor": vendor,
                "address": t.get("address", ""),
                "status": status,
                "manual_ignored": manual_ignored,
                "phase_a_stage": phase_a_stage,
                "estimated_gb": t.get("estimated_gb", 0),
                "is_supplement": t.get("is_supplement", False),
                "attempts": t.get("attempts", 0),
                "output_dir": t.get("output_dir", ""),
                "standardized_dir": t.get("standardized_dir", ""),
                "samples": [s.get("raw_id") for s in (t.get("samples") or []) if s.get("raw_id")],
                "unknown_samples": t.get("unknown_samples") or [],
                "source_mail_key": mkey,
                "source_mailbox": t.get("source_mailbox") or mrec.get("mailbox") or "",
                "source_uid": t.get("source_uid") or mrec.get("uid") or "",
                "source_subject": t.get("source_subject") or mrec.get("subject") or "",
                "source_sender": t.get("source_sender") or mrec.get("sender") or "",
                "source_date": t.get("source_date") or mrec.get("date") or "",
                "notified_at": notified_cst if t.get("notified_at") else "",
                "updated_at": t.get("updated_at", ""),
                "error": friendly_err or raw_t_err,
                "raw_error_log": raw_err_log,
                "progress": prog,
                "md5": md5_info,
            }
            deliveries.append(d_obj)
            deliveries_by_id[tid] = d_obj

        # 2. Build unified sample cards & index which task IDs each sample belongs to
        sample_cards = []
        covered_raw_ids = set()

        for gkey in sorted(groups_map.keys()):
            g = groups_map[gkey]
            disp = g.get("display_id", gkey)
            task_ids = list(g.get("source_task_ids") or [])
            for lib in (g.get("libraries") or {}).values():
                if lib.get("sample_id"):
                    covered_raw_ids.add(lib["sample_id"])
                for ltid in (lib.get("task_ids") or []):
                    if ltid not in task_ids:
                        task_ids.append(ltid)
            covered_raw_ids.add(disp)

            meta = g.get("metadata") or self._lookup_local_species(disp, sample_meta, shimo_map)
            hint = infer_sample_hint(disp)
            sp = species_display(meta.get("species", ""), hint["family"])
            unres_entry = shimo_unres_all.get(disp) or shimo_unres_all.get(hint["shimo_base_id"]) or {}
            sdir = g.get("script_dir", "")
            log_tail = remote.get("sge_logs", {}).get(sdir, "")
            sample_ignored = bool(g.get("manual_ignored", False))
            st = "ignored" if sample_ignored else g.get("status", "waiting_libraries")
            missing_roles = g.get("missing_roles") or []
            substage = detect_cellranger_substage(log_tail, st, missing_roles=missing_roles, pause_dispatch=pause_dispatch)
            live_job = qstat_by_id.get(g.get("sge_job_id", ""), {})
            deliv = g.get("deliverables") or {}
            has_ws = bool(deliv.get("web_summary")) or (st == "done" and bool(g.get("archive_dir")))
            shimo_kit = (meta.get("kit_type") or "").strip()
            shimo_client = (meta.get("client_name") or "").strip()
            flex_list = meta.get("flex_samples") or []
            fref_list = meta.get("feature_refs") or []
            pipe_override = (meta.get("pipeline_override") or "").strip()
            kit_disp = g.get("kit_category") or hint["kit_category"]
            engine_disp = g.get("pipeline") or hint["engine"]
            if flex_list or pipe_override == "cellranger_flex_v9":
                kit_disp = f"10X Flex 混样拆分 ({len(flex_list)}子样本)" + (f" · {shimo_client}" if shimo_client else "")
                engine_disp = "cellranger-9.0.1 multi (Flex 2020-A v1.0.1)"
            elif fref_list:
                kit_disp = f"{kit_disp} · 已关联 {len(fref_list)} 个抗体/标签"
            elif bool(g.get("has_unknown_code", False)) and shimo_kit:
                kit_disp = f"外部/特殊建库：石墨登记为「{shimo_kit}」" + (f" ({shimo_client})" if shimo_client else "")
            reason_disp = g.get("blocked_reason") or g.get("error") or ""
            if "lacks an absolute custom_feature_ref CSV" in reason_disp:
                reason_disp = (
                    f"该样本含 5' 蛋白/Hashtag 标签文库（石墨登记：{shimo_kit or '5端+蛋白/标签'}），"
                    "为防跑错抗体或客户自定义标签序列，等待生信在石墨补充/确认标签参考表 (feature_ref.csv) 后自动合并计算"
                )
            elif st == "blocked" and bool(g.get("has_unknown_code", False)) and shimo_kit and not reason_disp:
                reason_disp = f"石墨《外部文库送测记录》登记为「{shimo_kit}」，等待《Flex混样明细》补充子样本与探针对应关系"

            metrics_map = g.get("metrics") or {}
            flex_ui = []
            for fs in flex_list:
                sid = (fs.get("sample_id") or "").strip()
                if not sid:
                    continue
                flex_ui.append({
                    "sample_id": sid,
                    "original_name": fs.get("original_name") or sid,
                    "probe_barcode_ids": fs.get("probe_barcode_ids") or "",
                    "cells": metrics_map.get(f"sub_cells::{sid}", ""),
                    "has_report": bool(deliv.get(f"web_summary::{sid}")) or (st == "done" and bool(g.get("archive_dir"))),
                })

            sample_cards.append({
                "group_key": gkey,
                "sample_id": disp,
                "shimo_base_id": hint["shimo_base_id"],
                "recognized_code": (not bool(g.get("has_unknown_code", False)) and hint["recognized"]) or bool(pipe_override),
                "kit_category": kit_disp,
                "engine": engine_disp,
                "species": sp,
                "species_options": aligned_species_options(hint["family"]),
                "shimo_unresolved_status": unres_entry.get("status", ""),
                "shimo_detected_species": unres_entry.get("raw_species", ""),
                "status": st,
                "manual_ignored": sample_ignored,
                "task_ids": task_ids,
                "missing_roles": missing_roles,
                "flex_samples": flex_ui,
                "sge_job_id": g.get("sge_job_id", ""),
                "sge_live_state": live_job.get("state", ""),
                "sge_start_at": live_job.get("start_at", ""),
                "target_node": g.get("target_node", ""),
                "work_dir": g.get("work_dir", ""),
                "archive_dir": g.get("archive_dir", ""),
                "deliverables": deliv,
                "metrics": g.get("metrics") or {},
                "reason": reason_disp,
                "substage": substage,
                "log_tail": log_tail.splitlines()[-15:] if log_tail else [],
                "has_web_summary": has_ws,
            })

        # Add upcoming samples from pending/running/held tasks not yet in analysis.json
        for tid, d in deliveries_by_id.items():
            if d["manual_ignored"]:
                continue
            t_status = d["status"]
            for raw_id in d["samples"]:
                if not raw_id or raw_id in covered_raw_ids:
                    continue
                covered_raw_ids.add(raw_id)
                meta = self._lookup_local_species(raw_id, sample_meta, shimo_map)
                hint = infer_sample_hint(raw_id)
                sp = species_display(meta.get("species", ""), hint["family"])
                wait_label = "等待当前邮件批次云端下载与 MD5 核验完成" if t_status == "running" else (
                    "批次已暂停，等待人工确认" if t_status == "blocked" else "等待批次启动下载"
                )
                sample_cards.append({
                    "group_key": f"UPCOMING-{raw_id}",
                    "sample_id": raw_id,
                    "shimo_base_id": hint["shimo_base_id"],
                    "recognized_code": hint["recognized"],
                    "kit_category": hint["kit_category"],
                    "engine": f"{hint['engine']} count" + (" (--create-bam=true)" if hint["is_gemx"] else ""),
                    "species": sp,
                    "status": "blocked" if t_status == "blocked" else "awaiting_download",
                    "task_ids": [tid],
                    "missing_roles": [],
                    "sge_job_id": "",
                    "sge_live_state": "",
                    "sge_start_at": "",
                    "target_node": "待择优 (node01 / node02)",
                    "work_dir": "/share1/guests04/work/<auto>",
                    "archive_dir": f"/share/home/guests04/auto_deliver/results/{raw_id}",
                    "deliverables": {},
                    "metrics": {},
                    "reason": d["error"] if t_status == "blocked" else "",
                    "substage": {"step": 0, "total": 6, "label": wait_label, "percent": 0},
                    "log_tail": [],
                    "has_web_summary": False,
                })

        # 3. Group deliveries + sample_cards into Mail-Centric Batches!
        mail_batches = self._build_mail_batches(deliveries, sample_cards, messages_map)

        # 4. Build Inbox Mail Audit Stream + counts
        mail_audit, mail_stats = self._build_mail_audit(messages_map, deliveries_by_id)

        # 5. Build Attention / Fail-Closed Action Required Items
        attention_items = self._build_attention_items(deliveries, sample_cards, shimo_sync_doc)

        stepper = self._compute_overall_stepper(deliveries, sample_cards)

        snap = summary_doc.get("cluster_snapshot") or {}
        nodes = remote.get("nodes") or snap.get("nodes") or {}
        disks = remote.get("disks") or {}
        share_free = disks.get("/share", {}).get("avail_gb") or snap.get("share_free_gb") or 0
        share_total = disks.get("/share", {}).get("total_gb") or 148870
        home_used = remote.get("home_used_gb") or snap.get("home_usage_gb") or 0
        node01_ssd_free = disks.get("/share1/node-01", {}).get("avail_gb") or (snap.get("work_free_gb") or {}).get("node01") or 0
        node01_ssd_total = disks.get("/share1/node-01", {}).get("total_gb") or 3725
        node02_ssd_free = disks.get("/share1/node-02", {}).get("avail_gb") or (snap.get("work_free_gb") or {}).get("node02") or 0
        node02_ssd_total = disks.get("/share1/node-02", {}).get("total_gb") or 7098

        guests04_jobs = [j for j in remote.get("qstat_jobs", []) if j.get("user") == "guests04"]

        if not watchdog_doc:
            watchdog_doc = {
                "state": "up" if remote.get("probe_ok") else "suspect",
                "last_check_at": time.strftime("%Y-%m-%d %H:%M:%S CST", time.localtime()),
            }

        return {
            "server_time": time.strftime("%Y-%m-%d %H:%M:%S CST", time.localtime()),
            "probe_ok": remote.get("probe_ok", False),
            "probe_warning": remote.get("probe_warning", ""),
            "tunnel": watchdog_doc,
            "shimo_sync": shimo_sync_doc,
            "pause_dispatch": pause_dispatch,
            "stepper": stepper,
            "mail_batches": mail_batches,
            "mail_audit": mail_audit,
            "mail_stats": mail_stats,
            "attention_items": attention_items,
            "species_ledger_stats": {
                "manual_overrides": len(sample_meta),
                "shimo_records": len(shimo_map),
            },
            "deliveries": deliveries,
            "samples": sample_cards,
            "cluster": {
                "nodes": nodes,
                "share_free_gb": share_free,
                "share_total_gb": share_total,
                "home_used_gb": home_used,
                "home_quota_gb": home_quota_gb,
                "min_share_free_gb": 1024,
                "min_work_free_gb": 500,
                "max_concurrent_jobs": max_concurrent_jobs,
                "local_cores": 12,
                "local_mem_gb": 96,
                "nice_level": 10,
                "node_ssd": {
                    "node01": {"free_gb": node01_ssd_free, "total_gb": node01_ssd_total},
                    "node02": {"free_gb": node02_ssd_free, "total_gb": node02_ssd_total},
                },
                "ssd_workdirs": remote.get("ssd_workdirs", []),
                "qstat_all": remote.get("qstat_jobs", []),
                "active_guests04_jobs": len(guests04_jobs),
            },
            "logs": app_logs,
        }

    def _build_mail_batches(self, deliveries: list, sample_cards: list, messages_map: dict) -> list:
        grouped = {}
        order = []
        for d in deliveries:
            bkey = d["source_mail_key"] or f"task:{d['full_id']}"
            if bkey not in grouped:
                grouped[bkey] = []
                order.append(bkey)
            grouped[bkey].append(d)

        assigned_groups = set()
        batches = []

        for bkey in order:
            d_list = grouped[bkey]
            first = d_list[0]
            mrec = messages_map.get(bkey) or {}
            task_id_set = {d["full_id"] for d in d_list}
            sample_name_set = {s.upper() for d in d_list for s in d["samples"]}

            batch_samples = []
            for sc in sample_cards:
                if sc["group_key"] in assigned_groups:
                    continue
                if (set(sc.get("task_ids") or []) & task_id_set) or (sc["sample_id"].upper() in sample_name_set):
                    batch_samples.append(sc)
                    assigned_groups.add(sc["group_key"])

            batch_samples.sort(key=lambda x: x["sample_id"])

            raw_date = first["source_date"] or mrec.get("date") or first["updated_at"]
            sort_ts, date_cst = format_mail_datetime(raw_date)
            subject = first["source_subject"] or mrec.get("subject") or f"[{first['vendor']}] 数据交付批次 ({first['address']})"
            sender = first["source_sender"] or mrec.get("sender") or "厂商交付邮件"
            mailbox = first["source_mailbox"] or mrec.get("mailbox") or ""
            uid = first["source_uid"] or mrec.get("uid") or ""

            unknowns = []
            for d in d_list:
                for u in d["unknown_samples"]:
                    if u not in unknowns:
                        unknowns.append(u)

            all_ignored = all(d["manual_ignored"] for d in d_list)
            all_samples_ignored = len(batch_samples) > 0 and all(s["status"] == "ignored" for s in batch_samples)
            non_ignored_samples = [s for s in batch_samples if s["status"] != "ignored"]
            any_blocked_task = any(d["status"] in ("blocked", "failed") and not d["manual_ignored"] for d in d_list)
            any_attention_sample = any(s["status"] in ("waiting_metadata", "blocked", "failed") for s in batch_samples)
            all_tasks_done = all(d["status"] == "done" for d in d_list)
            all_samples_done = len(non_ignored_samples) > 0 and all(s["status"] == "done" for s in non_ignored_samples)
            any_running = any(d["status"] == "running" for d in d_list) or any(s["status"] in ("submitted", "running", "ready") for s in batch_samples)

            if all_ignored:
                b_status = "ignored"
                b_badge = "🔕 人工已忽略"
            elif all_tasks_done and all_samples_ignored:
                b_status = "ignored"
                b_badge = f"🔕 数据已入库 · 跳过自动生信 ({len(batch_samples)}例)"
            elif any(d["status"] == "failed" and not d["manual_ignored"] for d in d_list):
                b_status = "attention"
                b_badge = "❌ 云端下载报错 · 待重试"
            elif any_blocked_task or any_attention_sample:
                b_status = "attention"
                b_badge = "⚠️ 待人工确认"
            elif all_tasks_done and all_samples_done:
                b_status = "done"
                b_badge = f"✅ 全链路交付完成 ({len(batch_samples)}/{len(batch_samples)})"
            elif any_running:
                done_cnt = sum(1 for s in batch_samples if s["status"] == "done")
                b_status = "running"
                b_badge = f"⚡ 全速处理中 ({done_cnt}/{len(batch_samples)} 样本完成)"
            else:
                b_status = "queued"
                b_badge = "⏳ 排队等待中"

            notified_at = next((d["notified_at"] for d in d_list if d["notified_at"]), "")

            batches.append({
                "batch_key": bkey,
                "sort_ts": sort_ts,
                "subject": subject,
                "sender": sender,
                "mailbox": mailbox,
                "uid": uid,
                "date_cst": date_cst,
                "vendor": first["vendor"],
                "is_supplement": any(d["is_supplement"] for d in d_list),
                "batch_status": b_status,
                "batch_badge": b_badge,
                "notified_at": notified_at,
                "unknown_samples": unknowns,
                "deliveries": d_list,
                "samples": batch_samples,
                "sample_counts": {
                    "total": len(batch_samples),
                    "done": sum(1 for s in batch_samples if s["status"] == "done"),
                    "running": sum(1 for s in batch_samples if s["status"] in ("submitted", "running")),
                    "attention": sum(1 for s in batch_samples if s["status"] in ("waiting_metadata", "blocked", "failed")),
                },
            })

        # Fallback card for any orphan samples from extra_manifests
        orphan_samples = [sc for sc in sample_cards if sc["group_key"] not in assigned_groups]
        if orphan_samples:
            all_done = all(s["status"] == "done" for s in orphan_samples)
            batches.append({
                "batch_key": "manual:extra_manifests",
                "sort_ts": 1.0,
                "subject": "集群本地标准化清单接入样本批次",
                "sender": "本地配置 (extra_manifests)",
                "mailbox": "--",
                "uid": "--",
                "date_cst": "--",
                "vendor": "local",
                "is_supplement": False,
                "batch_status": "done" if all_done else "running",
                "batch_badge": f"✅ 全链路交付完成 ({len(orphan_samples)}/{len(orphan_samples)})" if all_done else "⚡ 处理中",
                "notified_at": "",
                "unknown_samples": [],
                "deliveries": [],
                "samples": orphan_samples,
                "sample_counts": {
                    "total": len(orphan_samples),
                    "done": sum(1 for s in orphan_samples if s["status"] == "done"),
                    "running": sum(1 for s in orphan_samples if s["status"] in ("submitted", "running")),
                    "attention": sum(1 for s in orphan_samples if s["status"] in ("waiting_metadata", "blocked", "failed")),
                },
            })

        # Sort attention & running batches first, then newest mail first
        priority = {"attention": 0, "running": 1, "queued": 2, "done": 3, "ignored": 4}
        batches.sort(key=lambda b: (priority.get(b["batch_status"], 3), -b["sort_ts"]))
        return batches

    def _build_mail_audit(self, messages_map: dict, deliveries_by_id: dict) -> tuple:
        records = []
        stats = {"total": 0, "accepted": 0, "attention": 0, "filtered": 0, "baseline": 0, "blocked": 0, "ignored_manual": 0}
        for mkey, m in messages_map.items():
            if not m:
                continue
            decision = (m.get("decision") or "").strip()
            reason = (m.get("filter_reason") or "").strip()
            tids = m.get("tasks") or []

            # Backfill legacy MessageState entries saved before V2
            if not decision:
                if m.get("error"):
                    decision = "blocked"
                    reason = reason or m["error"]
                elif m.get("ignored") or not tids:
                    decision = "filtered"
                    reason = reason or "非数据交付邮件：正文未检测到云准合作厂商的数据交付地址"
                else:
                    decision = "accepted"

            subject = (m.get("subject") or "").strip()
            if "【生信自动交付完成】" in subject or "[生信自动交付完成]" in subject or "单细胞标准生信自动交付" in subject:
                decision = "filtered"
                reason = "系统自身发送的生信交付完成回执通知，自动忽略"
                tids = []
            sender = (m.get("sender") or "").strip()
            mailbox = (m.get("mailbox") or "").strip()
            raw_date = (m.get("date") or "").strip()
            if tids and deliveries_by_id.get(tids[0]):
                d0 = deliveries_by_id[tids[0]]
                subject = subject or d0["source_subject"] or f"[{d0['vendor']}] 数据交付邮件 ({d0['address']})"
                sender = sender or d0["source_sender"] or "--"
                mailbox = mailbox or d0["source_mailbox"] or "--"
                raw_date = raw_date or d0["source_date"] or d0["updated_at"]
                if d0.get("status") == "running" and decision in ("ignored_manual", "blocked", "attention"):
                    decision = "accepted"
                    s_str = ", ".join(d0["samples"][:5]) if d0["samples"] else "自动识别"
                    reason = f"已接管 {d0['vendor']} 数据交付，高速拉取中（样本：{s_str}）"
                elif not reason and decision == "accepted":
                    s_str = ", ".join(d0["samples"][:5]) if d0["samples"] else "自动识别"
                    reason = f"已接管 {d0['vendor']} 数据交付（样本：{s_str}）"

            sort_ts, date_cst = format_mail_datetime(raw_date)
            if sort_ts == 0.0 and m.get("recorded_at"):
                sort_ts, date_cst = format_mail_datetime(m["recorded_at"])

            uid = str(m.get("uid") or "")
            uid_num = int(uid) if uid.isdigit() else 0

            if decision not in stats:
                decision = "filtered"
            stats["total"] += 1
            stats[decision] += 1

            records.append({
                "mail_key": mkey,
                "uid": uid,
                "uid_num": uid_num,
                "mailbox": mailbox or "--",
                "sender": sender or "--",
                "subject": subject or "(无主题邮件)",
                "date_cst": date_cst,
                "sort_ts": sort_ts,
                "decision": decision,
                "reason": reason or "--",
                "acknowledged": bool(m.get("acknowledged", False)),
                "task_count": len(tids),
            })

        records.sort(key=lambda r: (r["sort_ts"], r["uid_num"]), reverse=True)
        return records, stats

    def _build_attention_items(self, deliveries: list, sample_cards: list, shimo_sync_doc: dict = None) -> list:
        items = []
        shimo_sync_doc = shimo_sync_doc or {}
        shimo_unres = shimo_sync_doc.get("unresolved") or {}
        if shimo_sync_doc.get("state") == "auth_expired":
            items.append({
                "kind": "shimo_auth",
                "title": "⚠️ [石墨台账登录过期] 服务器上的石墨文档登录会话已失效",
                "reason": shimo_sync_doc.get("last_error") or "请重新扫一次石墨微信二维码以恢复全自动物种查询，或在下方直接手动点选物种。",
            })
        for d in deliveries:
            if d["manual_ignored"]:
                continue
            if d["status"] == "failed":
                items.append({
                    "kind": "failed_task",
                    "task_id": d["full_id"],
                    "title": f"🚨 [云端下载故障] {d['source_subject'] or ('[' + d['vendor'] + '] ' + d['address'])}",
                    "unknown_samples": [],
                    "reason": d["error"] or "云端下载或校验失败，请检查配置后重新下载",
                    "raw_log": d.get("raw_error_log", ""),
                })
            elif d["status"] == "blocked":
                if d.get("unknown_samples"):
                    badge_label = "[陌生样本编号待确认]"
                elif "磁盘安全护栏" in (d.get("error") or ""):
                    badge_label = "[磁盘空间不足 · 清理达标后自动续跑]"
                else:
                    badge_label = "[下载批次阻断待处理]"
                items.append({
                    "kind": "held_task",
                    "task_id": d["full_id"],
                    "title": f"⚠️ {badge_label} {d['source_subject'] or ('[' + d['vendor'] + '] ' + d['address'])}",
                    "unknown_samples": d["unknown_samples"],
                    "reason": d["error"] or "检测到编码规则外的陌生样本号，系统已安全暂停自动下载，待云准人员确认",
                    "raw_log": d.get("raw_error_log", ""),
                })
        for sc in sample_cards:
            if sc["group_key"].startswith("UPCOMING-"):
                continue
            if sc["status"] == "waiting_metadata":
                unres_info = shimo_unres.get(sc["sample_id"]) or shimo_unres.get(sc["shimo_base_id"]) or {}
                unres_status = unres_info.get("status", "")
                shimo_reason = unres_info.get("reason", "")
                sp_opts = sc.get("species_options") or []
                if unres_status == "unsupported_species":
                    items.append({
                        "kind": "missing_species",
                        "group_key": sc["group_key"],
                        "sample_id": sc["sample_id"],
                        "shimo_base_id": sc["shimo_base_id"],
                        "allow_quick_species": False,
                        "species_options": [],
                        "title": f"样本 {sc['sample_id']}（石墨基础号: {sc['shimo_base_id']}）登记为尚未接入默认基因组的物种",
                        "reason": (f"{shimo_reason}。 " if shimo_reason else "") + "集群 /share/database/genome/ 共建有 42 个物种目录，但该物种在当前平台尚未对齐默认版本；为防跑错，请与生信老师确认路径后再接入（不提供误导性的其他物种快捷按钮）。",
                    })
                else:
                    opt_names = " / ".join(o["short"] for o in sp_opts) or "已对齐物种"
                    items.append({
                        "kind": "missing_species",
                        "group_key": sc["group_key"],
                        "sample_id": sc["sample_id"],
                        "shimo_base_id": sc["shimo_base_id"],
                        "allow_quick_species": True,
                        "species_options": sp_opts,
                        "title": f"样本 {sc['sample_id']}（石墨基础号: {sc['shimo_base_id']}）待补充物种信息",
                        "reason": (f"石墨自动查表结果：{shimo_reason}。 " if shimo_reason else "") + f"为防止用错参考基因组，系统已自动暂停该样本投递；请等石墨补填后自动同步，或从右侧当前平台已对齐基因组的物种（{opt_names}）中手动指定。",
                    })
            elif sc["status"] in ("blocked", "failed"):
                items.append({
                    "kind": "blocked_sample",
                    "group_key": sc["group_key"],
                    "sample_id": sc["sample_id"],
                    "title": f"样本 {sc['sample_id']} 已暂停自动生信计算 ({sc['status']})",
                    "reason": sc["reason"] or "请人工核查编码前缀、非常规物种基因组或 SGE 运行日志",
                })
        return items

    def _compute_overall_stepper(self, deliveries: list, samples: list) -> list:
        active_delivs = [d for d in deliveries if not d.get("manual_ignored")]
        has_mail = len(active_delivs) > 0
        any_dl_running = any(d["phase_a_stage"] == "downloading" for d in active_delivs)
        any_md5_running = any(d["phase_a_stage"] == "verifying_md5" for d in active_delivs)
        any_dl_done = any(d["status"] == "done" for d in active_delivs)
        any_std = any(bool(d.get("standardized_dir")) for d in active_delivs)

        any_sge_running = any(s["status"] in ("submitted", "running") for s in samples)
        all_samples_done = len(samples) > 0 and all(s["status"] == "done" for s in samples)
        any_sample_done = any(s["status"] == "done" for s in samples)

        def st(done_cond, active_cond):
            if done_cond:
                return "done"
            if active_cond:
                return "active"
            return "pending"

        return [
            {"idx": 1, "title": "邮件巡检 & 过滤", "desc": "识别交付链接 · 拦截陌生号", "state": st(has_mail, False)},
            {"idx": 2, "title": "云端高速拉取", "desc": "OBS / OSS / Rayfile", "state": st(any_dl_done or any_md5_running, any_dl_running)},
            {"idx": 3, "title": "MD5 完整性核验", "desc": "逐文件校验防损坏", "state": st(any_dl_done, any_md5_running)},
            {"idx": 4, "title": "标准软链重命名", "desc": "10x / 华大规范命名", "state": st(any_std, False)},
            {"idx": 5, "title": "节点 SSD 生信计算", "desc": "node01/02 读写分离", "state": st(all_samples_done, any_sge_running or (any_std and not all_samples_done))},
            {"idx": 6, "title": "归档清理 & 邮件回执", "desc": "auto_deliver + 飞书通知", "state": st(all_samples_done, any_sample_done and not all_samples_done)},
        ]

    def fetch_job_log(self, group_key: str) -> str:
        analysis_doc = self.read_json(".state/analysis.json", {"groups": {}})
        g = (analysis_doc.get("groups") or {}).get(group_key)
        if not g or not g.get("script_dir", "").startswith("/share/home/guests04/"):
            return "暂无该样本的 SGE 运行日志（可能尚未投递到计算节点）。"
        log_path = posixpath.join(g["script_dir"], "sge.log")
        try:
            proc = subprocess.run(
                ["ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=6", self.ssh_alias, f"tail -n 120 {shlex.quote(log_path)} 2>&1"],
                capture_output=True,
                timeout=10,
            )
            return proc.stdout.decode("utf-8", errors="replace") or "(日志文件为空)"
        except Exception as exc:
            return f"读取远端日志失败: {exc}"

    def fetch_web_summary_html(self, group_key: str, sub_id: str = "") -> tuple:
        """Returns (sample_id, raw_html_bytes) or (None, None)."""
        analysis_doc = self.read_json(".state/analysis.json", {"groups": {}})
        g = (analysis_doc.get("groups") or {}).get(group_key)
        if not g:
            return None, None
        disp = g.get("display_id") or group_key
        deliv = g.get("deliverables") or {}
        clean_sub = re.sub(r"[^A-Za-z0-9_-]+", "", (sub_id or "").strip())
        candidates = []
        if clean_sub:
            if deliv.get(f"web_summary::{clean_sub}"):
                candidates.append(deliv[f"web_summary::{clean_sub}"])
            if g.get("archive_dir"):
                candidates.append(posixpath.join(g["archive_dir"], "outs", "per_sample_outs", clean_sub, "web_summary.html"))
            out_label = f"{disp}_{clean_sub}"
        else:
            ws_deliv = deliv.get("web_summary", "")
            if ws_deliv:
                candidates.append(ws_deliv)
            if g.get("archive_dir"):
                candidates.append(posixpath.join(g["archive_dir"], "outs", "web_summary.html"))
                clean_disp = re.sub(r"[^A-Za-z0-9_-]+", "_", (disp or "").strip()).strip("_-")
                if clean_disp:
                    candidates.append(posixpath.join(g["archive_dir"], "outs", f"{clean_disp}_scRNA_report.html"))
                    candidates.append(posixpath.join(g["archive_dir"], "outs", "per_sample_outs", clean_disp, "web_summary.html"))
            out_label = disp
        for ws in candidates:
            if not ws.startswith("/share/home/guests04/") or not ws.endswith(".html"):
                continue
            try:
                proc = subprocess.run(
                    ["ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=8", self.ssh_alias, f"cat -- {shlex.quote(ws)}"],
                    capture_output=True,
                    timeout=25,
                )
                if proc.returncode == 0 and proc.stdout:
                    return out_label, proc.stdout
            except Exception:
                continue
        return None, None


CSP_SAFE_PLOTLY_SHIM = (
    b"<script>(function(){try{new Function('return 1')()}catch(_){"
    b"var g=HTMLCanvasElement.prototype.getContext;"
    b"HTMLCanvasElement.prototype.getContext=function(t){"
    b"if(t&&String(t).toLowerCase().indexOf('webgl')!==-1)return null;"
    b"return g.apply(this,arguments)}}})();</script>"
)


def adapt_web_summary_for_gateway_csp(html_bytes: bytes) -> bytes:
    """Adapts 10x web_summary.html for online viewing behind strict CSP (without 'unsafe-eval').

    10x Cell Ranger embeds Plotly `scattergl` traces whose `regl` WebGL compiler calls `new Function(...)`.
    When served behind a gateway CSP lacking 'unsafe-eval', `regl` throws EvalError and Plotly displays
    a misleading 'WebGL is not supported by your browser' banner. Switching scattergl traces to 10x's
    built-in CSP-safe 2D `scatter` renderer makes all Barcode Rank & UMAP/t-SNE plots render cleanly online.
    """
    patched = html_bytes.replace(b'"type":"scattergl"', b'"type":"scatter"')
    patched = patched.replace(b'"type": "scattergl"', b'"type": "scatter"')
    patched = patched.replace(b'type:"scattergl",mode:', b'type:"scatter",mode:')
    head_idx = patched.lower().find(b"<head>")
    if head_idx != -1:
        insert_at = head_idx + len(b"<head>")
        patched = patched[:insert_at] + CSP_SAFE_PLOTLY_SHIM + patched[insert_at:]
    return patched


def make_handler(static_dir: Path, app_id: str, collector: TelemetryCollector):
    class Handler(BaseHTTPRequestHandler):
        def log_message(self, fmt, *args):
            return

        def _send_json(self, payload: dict, status: int = 200):
            raw = json.dumps(payload, ensure_ascii=False).encode("utf-8")
            self.send_response(status)
            self.send_header("Content-Type", "application/json; charset=utf-8")
            self.send_header("Cache-Control", "no-store")
            self.send_header("Content-Length", str(len(raw)))
            self.end_headers()
            self.wfile.write(raw)

        def _fetch_viewer_identity(self) -> dict:
            req = urllib.request.Request(
                f"https://artifact.catsco.cc/_gateway/me?app={urllib.parse.quote(app_id)}",
                headers={
                    "cookie": self.headers.get("cookie", ""),
                    "authorization": self.headers.get("authorization", ""),
                },
            )
            try:
                with urllib.request.urlopen(req, timeout=4) as resp:
                    return json.loads(resp.read().decode("utf-8", errors="replace"))
            except Exception:
                return {"authenticated": False, "viewer": None}

        def _read_json_body(self, max_bytes: int = 2_500_000) -> dict:
            length = int(self.headers.get("Content-Length") or "0")
            if length <= 0 or length > max_bytes:
                raise ValueError("请求体大小超出允许范围")
            raw = self.rfile.read(length)
            return json.loads(raw.decode("utf-8", errors="replace"))

        def do_POST(self):
            parsed = urllib.parse.urlparse(self.path)
            route = parsed.path

            identity = self._fetch_viewer_identity()
            if not identity.get("authenticated"):
                return self._send_json({"ok": False, "error": "需要已登录 CatsCo 账号才可执行人工确认或修改物种台账"}, 403)

            try:
                body = self._read_json_body()
                if route == "/api/set-species":
                    res = collector.update_sample_species(body.get("sample_id", ""), body.get("species", ""))
                    return self._send_json(res)
                if route == "/api/import-shimo-tsv":
                    res = collector.import_shimo_tsv(body.get("tsv_text", ""))
                    return self._send_json(res)
                if route == "/api/task-action":
                    res = collector.apply_task_action(body.get("task_id", ""), body.get("action", ""))
                    return self._send_json(res)
                if route == "/api/sample-action":
                    res = collector.apply_sample_action(body.get("group_key", ""), body.get("action", ""))
                    return self._send_json(res)
                return self._send_json({"ok": False, "error": "未知接口"}, 404)
            except ValueError as exc:
                return self._send_json({"ok": False, "error": str(exc)}, 400)
            except Exception as exc:
                return self._send_json({"ok": False, "error": f"操作失败: {exc}"}, 500)

        def do_GET(self):
            parsed = urllib.parse.urlparse(self.path)
            route = parsed.path
            qs = urllib.parse.parse_qs(parsed.query)

            if route == "/.well-known/catsco-app.json":
                return self._send_json({"contract": "catsco.artifact-identity.v1", "app_id": app_id})

            if route == "/api/me":
                return self._send_json(self._fetch_viewer_identity())

            if route == "/api/overview":
                return self._send_json(collector.build_overview())

            if route == "/api/job-log":
                gk = (qs.get("group") or [""])[0]
                return self._send_json({"group": gk, "log": collector.fetch_job_log(gk)})

            if route == "/api/web-summary":
                gk = (qs.get("group") or [""])[0]
                sub_q = (qs.get("sub") or [""])[0]
                as_download = (qs.get("download") or [""])[0] in ("1", "true", "yes")
                sample_id, html_bytes = collector.fetch_web_summary_html(gk, sub_q)
                if not html_bytes:
                    return self._send_json({"error": "web_summary.html not available yet"}, 404)
                safe_name = re.sub(r"[^A-Za-z0-9._-]+", "_", sample_id or "sample") + "_web_summary.html"
                if not as_download:
                    html_bytes = adapt_web_summary_for_gateway_csp(html_bytes)
                self.send_response(HTTPStatus.OK)
                self.send_header("Content-Type", "text/html; charset=utf-8")
                if as_download:
                    self.send_header("Content-Disposition", f'attachment; filename="{safe_name}"')
                self.send_header("Content-Length", str(len(html_bytes)))
                self.end_headers()
                self.wfile.write(html_bytes)
                return

            rel = route.lstrip("/") or "index.html"
            target = (static_dir / rel).resolve()
            if not str(target).startswith(str(static_dir.resolve())) or not target.is_file():
                if route in ("/", "/index.html"):
                    return self._send_json({"error": "index.html missing"}, 404)
                self.send_error(HTTPStatus.NOT_FOUND)
                return

            ctype, _ = mimetypes.guess_type(str(target))
            if target.suffix == ".js":
                ctype = "application/javascript; charset=utf-8"
            elif target.suffix == ".css":
                ctype = "text/css; charset=utf-8"
            elif target.suffix == ".html":
                ctype = "text/html; charset=utf-8"
            data = target.read_bytes()
            self.send_response(HTTPStatus.OK)
            self.send_header("Content-Type", ctype or "application/octet-stream")
            self.send_header("Cache-Control", "no-cache")
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)

    return Handler


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--host", default="127.0.0.1")
    ap.add_argument("--port", type=int, default=18986)
    ap.add_argument("--base-dir", default="/srv/catsco-agent/yunzhun-oss")
    ap.add_argument("--ssh-alias", default="yunzhun-cluster-test")
    ap.add_argument("--app-id", default="yunzhun-oss-monitor")
    args = ap.parse_args()

    static_dir = Path(__file__).resolve().parent / "static"
    collector = TelemetryCollector(Path(args.base_dir).resolve(), args.ssh_alias)
    server = ThreadingHTTPServer((args.host, args.port), make_handler(static_dir, args.app_id, collector))
    print(f"[{args.app_id}] V2 listening on http://{args.host}:{args.port} (base={args.base_dir})", flush=True)
    server.serve_forever()


if __name__ == "__main__":
    main()
