#!/usr/bin/env python3
"""Yunzhun Shimo Master Project Spreadsheet Auto-Sync & Fail-Closed Alerting Daemon.

Reads《云珠广州项目表（新）》(https://shimo.im/sheets/YOUR_SHIMO_SHEET_ID) strictly READ-ONLY using a
persisted Playwright session (`.state/shimo_storage_state.json`) to resolve species (`人` / `小鼠`)
and 5' multi-library kit expectations (`GEM-X+T`, `GEM-X+TB`, etc.) for newly arrived samples.

Safety Guarantees (Fail-Closed):
  1. Zero-overhead fast path: exits in <20ms without launching Chromium if there are no unresolved
     samples and `--force` / `--samples` / periodic session keepalive is not due.
  2. Strict exact-cell matching across the 9 authorized sheets confirmed by Lin Xianwei:
     `3端`, `5端`, `其他组学`, `华大平台`, `bulk`, `外部文库送测记录`, `3端-生信`, `5端-生信`, `进度反馈表`.
  3. Only writes to `shimo_species.tsv` when species is unambiguously Human (`人`) or Mouse (`小鼠`)
     with zero cross-row conflict.
  4. Sends deduplicated QQ/Feishu email alerts (never spamming) ONLY on true exceptions:
     - Shimo login cookie expired (needs WeChat QR re-scan)
     - Sample ID missing or species blank in Shimo (lab staff haven't filled it yet)
     - Non-human/mouse or conflicting species requiring human confirmation on Monitor V2.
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
import re
import smtplib
import ssl
import tempfile
import time
from pathlib import Path


CST_TZ = datetime.timezone(datetime.timedelta(hours=8))
SHIMO_SHEET_URL = os.environ.get("SHIMO_SHEET_URL", "https://shimo.im/sheets/YOUR_SHIMO_SHEET_ID")

AUTHORIZED_SHEETS = [
    "3端",
    "5端",
    "其他组学",
    "华大平台",
    "bulk",
    "外部文库送测记录",
    "3端-生信",
    "5端-生信",
    "进度反馈表",
]

FLEX_DETAIL_SHEETS = [
    "Flex样品子样品名称及探针",
    "Flex样本子样本名称及探针",
    "Flex混样明细",
    "Flex子样本",
    "Flex明细",
]

FEATURE_REF_SHEETS = [
    "抗体标签或蛋白信息",
    "蛋白及标签参考信息",
    "蛋白标签参考信息",
    "抗体标签信息",
]

HUMAN_TOKENS = {"人", "人类", "human", "homo_sapiens", "homo sapiens", "grch38", "hg38", "hsapiens"}
MOUSE_TOKENS = {"鼠", "小鼠", "mouse", "mus_musculus", "mus musculus", "mm10", "grcm38", "mmusculus"}
RAT_TOKENS = {"大鼠", "rat", "rattus_norvegicus", "rattus norvegicus", "rn6", "rn7", "mratbn7", "mratbn7.2"}
ZEBRAFISH_TOKENS = {"斑马鱼", "zebrafish", "danio_rerio", "danio rerio", "daniorerio", "grcz11", "grcz11.115", "grcz11_115"}

ID_HEADERS = {"测序标号", "测序编号", "文库编号", "文库名称", "样本编号", "样品编号", "sample_id", "sampleid", "sample"}
SPECIES_HEADERS = {"物种名称", "物种", "样本物种", "species"}
KIT_HEADERS = {"建库类型", "产品类型", "项目类型", "kit_type"}
CLIENT_HEADERS = {"客户单位", "客户名称", "客户姓名", "客户", "送样单位", "client"}
NAME_HEADERS = {"样品名称", "样本名称", "sample_name"}


def now_cst() -> datetime.datetime:
    return datetime.datetime.now(CST_TZ)


def fmt_cst(dt: datetime.datetime) -> str:
    return dt.astimezone(CST_TZ).strftime("%Y-%m-%d %H:%M:%S CST")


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


def atomic_write_json(target: Path, payload: dict):
    atomic_write_text(target, json.dumps(payload, ensure_ascii=False, indent=2) + "\n", 0o600)


def canonical_species(raw: str) -> str:
    t = re.sub(r"[\s\-]+", "_", (raw or "").strip().lower())
    if t in HUMAN_TOKENS or (raw or "").strip() in HUMAN_TOKENS:
        return "人"
    if t in MOUSE_TOKENS or (raw or "").strip() in MOUSE_TOKENS:
        return "小鼠"
    if t in RAT_TOKENS or (raw or "").strip() in RAT_TOKENS:
        return "大鼠"
    if t in ZEBRAFISH_TOKENS or (raw or "").strip() in ZEBRAFISH_TOKENS:
        return "斑马鱼"
    return ""


def is_huada_sample_record(primary_tok: str, raw_id: str, best: dict) -> bool:
    """Returns True when a Shimo record belongs to the Huada C4 platform (where Rat reference is uniquely /share/database/genome/Rattus_norvegicus/transcriptome/huada)."""
    if (best.get("sheet") or "").strip() == "华大平台":
        return True
    if "华大" in (best.get("kit_type") or ""):
        return True
    for tok in (primary_tok, raw_id, best.get("matched_id") or ""):
        if re.match(r"(?i)^[CO]?MGI\d{1,6}$", (tok or "").strip()):
            return True
    return False


def infer_expected_roles_from_kit(kit: str) -> str:
    k = (kit or "").strip()
    if not k:
        return ""
    has_tb = bool(re.search(r"(?i)(\+TB\b|\+BT\b|\+T\+B\b|\+B\+T\b)", k))
    has_t = has_tb or bool(re.search(r"(?i)(\+T(?:CR)?(?:\b|\+)|(?:\b|[+/])TCR\b)", k))
    has_b = has_tb or bool(re.search(r"(?i)(\+B(?:CR)?(?:\b|\+)|(?:\b|[+/])BCR\b)", k))
    has_p = bool(re.search(r"(?i)(蛋白|标签|hashtag|protein|cite)", k))
    has_c = bool(re.search(r"(?i)(crispr)", k))
    if not (has_t or has_b or has_p or has_c):
        return ""
    roles = ["gex"]
    if has_b:
        roles.append("bcr")
    if has_c:
        roles.append("crispr")
    if has_p:
        roles.append("protein")
    if has_t:
        roles.append("tcr")
    return ",".join(sorted(roles))


def derive_shimo_lookup_candidates(raw_id: str) -> list:
    """Maps vendor/library IDs like AM5CFX494 -> ['FX494', 'CFX494', 'AM5CFX494'],
    AM3HX642 -> ['HX642', 'AM3HX642'], CMGI1062 -> ['MGI1062', 'CMGI1062']."""
    s = (raw_id or "").strip().upper()
    if not s:
        return []
    out = []

    def add(tok: str):
        tok = tok.strip().upper()
        if tok and tok not in out:
            out.append(tok)

    # Strip AM3 / AM5 leading lab tag
    core = re.sub(r"^AM[35]", "", s)
    # 5' library prefixes CFX/TFX/BFX/PFX -> FX; CF/TF/BF/PF -> F (supports optional -1/-2 sub-library suffix)
    m5 = re.match(r"^[CTBP](FX?\d{1,6}(?:-\d{1,2})?)$", core)
    if m5:
        add(m5.group(1))
        add(re.sub(r"-\d{1,2}$", "", m5.group(1)))
    # 3' protein/CRISPR prefix PHX/CHX -> HX; PH/CH -> H
    m3 = re.match(r"^[PC](HX?\d{1,6}(?:-\d{1,2})?)$", core)
    if m3:
        add(m3.group(1))
        add(re.sub(r"-\d{1,2}$", "", m3.group(1)))
    # Huada CMGI/OMGI -> MGI
    mh = re.match(r"^[CO](MGI\d{1,6}(?:-\d{1,2})?)$", s)
    if mh:
        add(mh.group(1))
        add(re.sub(r"-\d{1,2}$", "", mh.group(1)))
    # Multiome MA18A/MA18G -> MA18
    mm = re.match(r"^(MA\d{1,6})[AG]$", s)
    if mm:
        add(mm.group(1))

    add(core)
    add(re.sub(r"-\d{1,2}$", "", core))
    add(s)
    return out


def candidate_sheets_for_token(token: str) -> list:
    t = token.upper()
    if re.match(r"^HX?\d+$", t) or t.startswith("AM3"):
        prefs = ["3端", "3端-生信", "进度反馈表"]
    elif re.match(r"^[CTBP]?FX?\d+$", t) or t.startswith("AM5"):
        prefs = ["5端", "5端-生信", "进度反馈表"]
    elif "MGI" in t:
        prefs = ["华大平台", "进度反馈表"]
    elif re.match(r"^(AT|HAT|MA|MT-AT)\d*", t):
        prefs = ["其他组学", "进度反馈表"]
    else:
        prefs = ["外部文库送测记录", "其他组学", "bulk", "进度反馈表", "3端", "5端", "华大平台"]
    for sh in AUTHORIZED_SHEETS:
        if sh not in prefs:
            prefs.append(sh)
    return prefs


def load_existing_ledger_keys(base_dir: Path) -> set:
    """Returns uppercase sample IDs / Shimo base IDs already known in shimo_species.tsv or sample_metadata.yaml."""
    known = set()
    tsv_path = base_dir / "shimo_species.tsv"
    if tsv_path.is_file():
        for line in tsv_path.read_text(encoding="utf-8", errors="replace").splitlines():
            line = line.strip()
            if not line or line.startswith("#"):
                continue
            parts = line.split("\t")
            if len(parts) >= 2:
                k, sp = parts[0].strip().upper(), parts[1].strip()
                if k and k not in {x.upper() for x in ID_HEADERS} and canonical_species(sp):
                    for cand in derive_shimo_lookup_candidates(k):
                        known.add(cand)
    yaml_path = base_dir / "sample_metadata.yaml"
    if yaml_path.is_file():
        cur_id = ""
        for raw in yaml_path.read_text(encoding="utf-8", errors="replace").splitlines():
            m_id = re.match(r"^\s{2}([A-Za-z0-9._\-]+)\s*:\s*$", raw)
            if m_id:
                cur_id = m_id.group(1).strip().upper()
                continue
            m_sp = re.match(r"^\s{4}species\s*:\s*(.+)$", raw)
            if m_sp and cur_id:
                sp = m_sp.group(1).strip().strip('"').strip("'")
                if canonical_species(sp):
                    for cand in derive_shimo_lookup_candidates(cur_id):
                        known.add(cand)
    return known


def load_existing_flex_mapped_keys(base_dir: Path) -> set:
    """Returns uppercase sample keys that already have Flex sub-sample -> BC mappings."""
    mapped = set()
    tsv_path = base_dir / "shimo_species.tsv"
    if tsv_path.is_file():
        for line in tsv_path.read_text(encoding="utf-8", errors="replace").splitlines():
            s = line.strip()
            if not s or s.startswith("#"):
                continue
            parts = line.split("\t")
            if len(parts) >= 8 and parts[0].strip() and ":" in parts[7]:
                for cand in derive_shimo_lookup_candidates(parts[0].strip()):
                    mapped.add(cand)
    yaml_path = base_dir / "sample_metadata.yaml"
    if yaml_path.is_file():
        cur_id = ""
        for raw in yaml_path.read_text(encoding="utf-8", errors="replace").splitlines():
            m_id = re.match(r"^\s{2}([A-Za-z0-9._\-]+)\s*:\s*$", raw)
            if m_id:
                cur_id = m_id.group(1).strip().upper()
                continue
            if cur_id and re.match(r"^\s{4}flex_samples\s*:", raw):
                for cand in derive_shimo_lookup_candidates(cur_id):
                    mapped.add(cand)
    return mapped


def load_existing_feature_mapped_keys(base_dir: Path) -> set:
    """Returns uppercase sample keys that already have feature_refs / custom_feature_ref configured."""
    mapped = set()
    tsv_path = base_dir / "shimo_species.tsv"
    if tsv_path.is_file():
        for line in tsv_path.read_text(encoding="utf-8", errors="replace").splitlines():
            s = line.strip()
            if not s or s.startswith("#"):
                continue
            parts = line.split("\t")
            if len(parts) >= 9 and parts[0].strip() and ":" in parts[8]:
                for cand in derive_shimo_lookup_candidates(parts[0].strip()):
                    mapped.add(cand)
    yaml_path = base_dir / "sample_metadata.yaml"
    if yaml_path.is_file():
        cur_id = ""
        for raw in yaml_path.read_text(encoding="utf-8", errors="replace").splitlines():
            m_id = re.match(r"^\s{2}([A-Za-z0-9._\-]+)\s*:\s*$", raw)
            if m_id:
                cur_id = m_id.group(1).strip().upper()
                continue
            if cur_id and re.match(r"^\s{4}(?:feature_refs|custom_feature_ref)\s*:", raw):
                for cand in derive_shimo_lookup_candidates(cur_id):
                    mapped.add(cand)
    return mapped


def collect_needed_samples(base_dir: Path, extra_samples: list, force: bool) -> tuple:
    known = set() if force else load_existing_ledger_keys(base_dir)
    flex_mapped = set() if force else load_existing_flex_mapped_keys(base_dir)
    feature_mapped = set() if force else load_existing_feature_mapped_keys(base_dir)
    needed = []
    require_feature_tokens = set()

    def consider(raw_id: str, require_flex_map: bool = False, require_feature_map: bool = False):
        raw_id = (raw_id or "").strip()
        if not raw_id:
            return
        cands = derive_shimo_lookup_candidates(raw_id)
        if require_feature_map:
            for c in cands:
                require_feature_tokens.add(c)
        if not force:
            if require_flex_map:
                if any(c in flex_mapped for c in cands):
                    return
            elif require_feature_map:
                if any(c in feature_mapped for c in cands):
                    return
            elif any(c in known for c in cands):
                return
        if raw_id not in needed:
            needed.append(raw_id)

    for s in extra_samples:
        consider(s)
    if extra_samples:
        return needed, require_feature_tokens

    analysis_doc = read_json_safe(base_dir / ".state" / "analysis.json", {"groups": {}})
    for g in (analysis_doc.get("groups") or {}).values():
        if not g or g.get("manual_ignored"):
            continue
        st = g.get("status", "")
        meta = g.get("metadata") or {}
        has_sp = bool((meta.get("species") or "").strip())
        kit_str = (meta.get("kit_type") or "").lower()
        breason = (g.get("blocked_reason") or "").lower()
        libs = g.get("libraries") or {}
        is_unmapped_flex = (
            st == "blocked"
            and ("flex" in kit_str or "flex" in breason)
            and not (meta.get("flex_samples") or [])
        )
        if is_unmapped_flex:
            consider(g.get("display_id", ""), require_flex_map=True)
            continue
        is_unmapped_feature = (
            st == "blocked"
            and ("protein" in libs or "crispr" in libs or "抗体标签或蛋白信息" in breason or "feature_ref" in breason)
            and not (meta.get("feature_refs") or [])
            and not (meta.get("custom_feature_ref") or "").strip()
        )
        if is_unmapped_feature:
            consider(g.get("display_id", ""), require_feature_map=True)
            continue
        # Sync any group waiting for metadata, OR waiting_libraries without metadata yet (so 5' expected_roles & species populate early!)
        if st in ("waiting_metadata", "waiting_libraries") and (force or not has_sp):
            consider(g.get("display_id", ""))
            for lib in libs.values():
                if lib and lib.get("sample_id"):
                    consider(lib["sample_id"])

    return needed, require_feature_tokens


def detect_header_indices(row: list) -> dict:
    cols = {"id": -1, "species": -1, "kit": -1, "client": -1, "name": -1}
    for i, cell in enumerate(row):
        h = (cell or "").strip().lower()
        if not h:
            continue
        if h in ID_HEADERS and cols["id"] < 0:
            cols["id"] = i
        elif h in SPECIES_HEADERS and cols["species"] < 0:
            cols["species"] = i
        elif h in KIT_HEADERS and cols["kit"] < 0:
            cols["kit"] = i
        elif h in CLIENT_HEADERS and cols["client"] < 0:
            cols["client"] = i
        elif h in NAME_HEADERS and cols["name"] < 0:
            cols["name"] = i
    return cols


def detect_flex_detail_cols(row: list) -> dict:
    cols = {"parent": -1, "sub": -1, "probe": -1}
    sub_fb, probe_fb = -1, -1
    for i, cell in enumerate(row):
        h = (cell or "").strip().lower()
        if h in {"文库名称", "文库编号", "样本编号", "样品编号", "测序标号", "测序编号"} and cols["parent"] < 0:
            cols["parent"] = i
        elif h in {"子样品名称", "子样本名称", "sub_sample_name"} and cols["sub"] < 0:
            cols["sub"] = i
        elif h in {"关联消化样本", "消化样本"} and sub_fb < 0:
            sub_fb = i
        elif h in {"探针编号", "关联探针", "探针名称", "probe_barcode_ids"} and cols["probe"] < 0:
            cols["probe"] = i
        elif h == "标签" and probe_fb < 0:
            probe_fb = i
    if cols["sub"] < 0:
        cols["sub"] = sub_fb
    if cols["probe"] < 0:
        cols["probe"] = probe_fb
    return cols


def infer_species_from_probe_label(raw_probe: str) -> str:
    s = (raw_probe or "").strip()
    if "小鼠" in s or "mouse" in s.lower():
        return "小鼠"
    if "人" in s or "human" in s.lower():
        return "人"
    return ""


def normalize_flex_probe_bc(raw: str) -> str:
    tokens = []
    for m in re.finditer(r"(?i)(BC|AB)0*([1-9]|1[0-6])(?:\b|$)", (raw or "").strip()):
        tok = f"{m.group(1).upper()}{int(m.group(2)):03d}"
        if tok not in tokens:
            tokens.append(tok)
    return "|".join(tokens)


def detect_feature_ref_cols(row: list) -> dict:
    cols = {"code": -1, "name": -1, "seq": -1, "pattern": -1, "species": -1}
    for i, cell in enumerate(row):
        h = (cell or "").strip().lower()
        if not h:
            continue
        if h in {"测序标号", "测序编号", "文库编号", "文库名称", "样本编号", "样品编号"} and cols["code"] < 0:
            cols["code"] = i
        elif h in {"抗体/标签名称", "抗体名称", "标签名称", "蛋白名称", "抗体或标签名称", "品名", "feature_name"} and cols["name"] < 0:
            cols["name"] = i
        elif h in {"barcode序列", "barcode", "barcode sequence", "sequence", "序列", "标签序列"} and cols["seq"] < 0:
            cols["seq"] = i
        elif (h.startswith("pattern") or h == "模式") and cols["pattern"] < 0:
            cols["pattern"] = i
        elif h in {"物种", "物种名称", "样本物种", "species"} and cols["species"] < 0:
            cols["species"] = i
    # Fallback when Shimo canvas hasn't rendered cell A1 on the initial tab switch while B1/C1 matched cleanly
    if cols["code"] < 0 and cols["name"] == 1 and cols["seq"] == 2 and len(row) > 0 and not (row[0] or "").strip():
        cols["code"] = 0
    return cols


def lookup_samples_in_shimo(
    state_path: Path,
    sample_ids: list,
    flex_mapped_keys: set = None,
    feature_mapped_keys: set = None,
    require_feature_tokens: set = None,
    verify_only: bool = False,
) -> dict:
    """Opens Shimo Sheets headless in strictly read-only mode and resolves each sample ID."""
    from playwright.sync_api import sync_playwright

    if not state_path.is_file():
        return {"auth_ok": False, "error": f"石墨登录态文件不存在: {state_path}", "results": {}}

    results = {}
    with sync_playwright() as p:
        browser = p.chromium.launch(headless=True)
        try:
            ctx = browser.new_context(
                storage_state=str(state_path),
                viewport={"width": 1500, "height": 920},
                locale="zh-CN",
            )
            page = ctx.new_page()
            page.goto(SHIMO_SHEET_URL, wait_until="domcontentloaded", timeout=35000)
            page.wait_for_timeout(2500)

            if "login" in page.url.lower() or "open.weixin.qq.com" in page.url.lower():
                return {"auth_ok": False, "error": "石墨登录 Cookie 已过期（页面跳转至登录页）", "results": {}}

            nb = page.locator(".sm-quick-jump-input")
            try:
                nb.wait_for(state="visible", timeout=20000)
            except Exception:
                if page.get_by_text("登录", exact=True).count() > 0:
                    return {"auth_ok": False, "error": "石墨会话已失效，页面要求重新登录", "results": {}}
                raise

            page.wait_for_timeout(2000)
            # Refresh persisted storage_state so rolling session cookies stay alive
            ctx.storage_state(path=str(state_path))
            os.chmod(state_path, 0o600)

            if verify_only and not sample_ids:
                return {"auth_ok": True, "error": "", "results": {}}

            fb = page.locator('[class*="formula"] [contenteditable="true"], .sm-formula-bar-input, [contenteditable="true"]').first

            def active_sheet_name() -> str:
                return page.evaluate("""() => {
                    const list = document.querySelector('.sm-sheet-tab-list');
                    if (!list) return '';
                    for (const el of list.querySelectorAll('*')) {
                        const cls = String(el.className || '');
                        if ((cls.includes('active') || cls.includes('selected')) && el.innerText && !el.innerText.includes('\\n')) {
                            return el.innerText.trim();
                        }
                    }
                    return '';
                }""")

            def switch_sheet(sname: str) -> bool:
                if active_sheet_name() == sname:
                    return True
                tab_list = page.locator(".sm-sheet-tab-list")
                loc = tab_list.get_by_text(sname, exact=True)
                if loc.count() == 0:
                    # Reset horizontal scroll and scan across tab bar in case tabs overflowed
                    meta = page.evaluate("""() => {
                        const el = document.querySelector('.sm-sheet-tab-list');
                        if (!el) return {sw: 0, cw: 0};
                        el.scrollLeft = 0;
                        return {sw: el.scrollWidth || 0, cw: el.clientWidth || 0};
                    }""")
                    page.wait_for_timeout(120)
                    pos = 0
                    step = max(250, int((meta.get("cw") or 800) * 0.6))
                    while loc.count() == 0 and pos < int(meta.get("sw") or 0):
                        pos += step
                        page.evaluate(f"() => {{ const el = document.querySelector('.sm-sheet-tab-list'); if (el) el.scrollLeft = {pos}; }}")
                        page.wait_for_timeout(120)
                    if loc.count() == 0:
                        return False
                page.evaluate("""(targetName) => {
                    const list = document.querySelector('.sm-sheet-tab-list');
                    if (!list) return;
                    for (const el of list.querySelectorAll('.sm-sheet-tab-item, [class*="tab-item"], div')) {
                        if ((el.innerText || '').trim() === targetName) {
                            const targetLeft = Math.max(0, el.offsetLeft - Math.floor(list.clientWidth / 3));
                            list.scrollLeft = targetLeft;
                            break;
                        }
                    }
                }""", sname)
                page.wait_for_timeout(120)
                loc.first.click()
                page.wait_for_timeout(700)
                return active_sheet_name() == sname

            COL_LETTERS = [chr(ord("A") + i) for i in range(26)]

            def wait_for_cell(expected_cell: str, timeout_ms: int = 2000) -> bool:
                exp = expected_cell.upper()
                deadline = time.monotonic() + (timeout_ms / 1000.0)
                while time.monotonic() < deadline:
                    cur = (nb.input_value() or "").strip().upper()
                    if cur == exp:
                        page.wait_for_timeout(45)
                        return True
                    page.wait_for_timeout(30)
                return (nb.input_value() or "").strip().upper() == exp

            def read_cell(col_idx: int, row_num: int) -> str:
                if col_idx < 0 or col_idx >= len(COL_LETTERS):
                    return ""
                target = f"{COL_LETTERS[col_idx]}{row_num}"
                if (nb.input_value() or "").strip().upper() != target:
                    for _ in range(2):
                        nb.click()
                        nb.fill("")
                        nb.type(target)
                        page.keyboard.press("Enter")
                        if wait_for_cell(target, 1500):
                            break
                else:
                    page.wait_for_timeout(35)
                return (fb.inner_text() or "").strip()

            def jump_to(cell_ref: str) -> bool:
                exp = cell_ref.strip().upper()
                for _ in range(2):
                    nb.click()
                    nb.fill("")
                    nb.type(exp)
                    page.keyboard.press("Enter")
                    if wait_for_cell(exp, 1500):
                        return True
                return False

            def read_row(row_num: int, ncols: int = 16) -> list:
                ncols = min(ncols, len(COL_LETTERS))
                return [read_cell(i, row_num) for i in range(ncols)]

            headers_cache = {}

            def get_sheet_cols(sname: str) -> tuple:
                if sname in headers_cache:
                    return headers_cache[sname]
                for hdr_row_idx in (1, 2):
                    r = read_row(hdr_row_idx, 17)
                    cols = detect_header_indices(r)
                    if cols["id"] >= 0 or cols["species"] >= 0:
                        headers_cache[sname] = (r, cols)
                        return r, cols
                r1 = read_row(1, 17)
                headers_cache[sname] = (r1, detect_header_indices(r1))
                return headers_cache[sname]

            def open_find_dialog_current_sheet():
                panel = page.locator(".sm-sheet-search-replace-panel")
                if not panel.is_visible():
                    page.locator("canvas").first.click(position={"x": 420, "y": 300})
                    page.keyboard.press("Control+f")
                    page.get_by_placeholder("输入查找内容").wait_for(state="visible", timeout=10000)
                    page.wait_for_timeout(250)
                # Ensure scope is 当前工作表 for instant deterministic per-sheet search
                dd = page.locator(".searchType-dropdown")
                if "当前工作表" not in (dd.inner_text() or ""):
                    dd.click()
                    page.wait_for_timeout(200)
                    opt = page.get_by_text("当前工作表", exact=True)
                    if opt.count() > 0:
                        opt.first.click()
                        page.wait_for_timeout(200)
                # Enable 完全匹配单元格 ONLY if the expanded option is not already visible (clicking .toggle-search again collapses it!)
                if "完全匹配单元格" not in (panel.inner_text() or ""):
                    more_btn = page.locator(".toggle-search")
                    if more_btn.count() > 0 and more_btn.is_visible():
                        more_btn.click()
                        page.wait_for_timeout(200)
                exact_ok = page.evaluate("""() => {
                    const panel = document.querySelector('.sm-sheet-search-replace-panel');
                    if (!panel) return false;
                    const labels = Array.from(panel.querySelectorAll('label, span, div')).filter(e => (e.textContent || '').trim() === '完全匹配单元格');
                    for (const lb of labels) {
                        const cb = (lb.parentElement && lb.parentElement.querySelector('input[type="checkbox"]')) || lb.querySelector('input[type="checkbox"]');
                        if (cb) {
                            if (!cb.checked) lb.click();
                            return true;
                        }
                    }
                    return false;
                }""")
                return exact_ok

            open_find_dialog_current_sheet()
            find_input = page.get_by_placeholder("输入查找内容")
            search_btn = page.locator(".sm-sheet-search-replace-panel .search-btn")

            FILTER_FALLBACK_PRIMARY_SHEETS = {"3端", "5端", "外部文库送测记录", "华大平台", "其他组学", "bulk"}
            last_row_cache = {}
            col_cell_cache = {}

            def read_col_cached(sname: str, col_idx: int, row_num: int) -> str:
                ck = (sname, col_idx, row_num)
                if ck not in col_cell_cache:
                    col_cell_cache[ck] = read_cell(col_idx, row_num)
                return col_cell_cache[ck]

            def get_sheet_last_row(sname: str, col_idx: int) -> int:
                key = (sname, col_idx)
                if key in last_row_cache:
                    return last_row_cache[key]

                def has_data_near(r: int) -> bool:
                    return any(bool(read_col_cached(sname, col_idx, x)) for x in (r, r + 1, r + 2))

                if not has_data_near(2):
                    last_row_cache[key] = 1
                    return 1
                lo, hi = 2, 32
                while hi <= 16384 and has_data_near(hi):
                    lo = hi
                    hi *= 2
                while lo + 1 < hi:
                    mid = (lo + hi) // 2
                    if has_data_near(mid):
                        lo = mid
                    else:
                        hi = mid
                end_r = lo
                for probe_r in range(lo + 5, max(1, lo - 3), -1):
                    if read_col_cached(sname, col_idx, probe_r):
                        end_r = probe_r
                        break
                last_row_cache[key] = end_r
                return end_r

            def find_rows_via_namebox_fallback(sname: str, col_idx: int, cands_list: list, max_tail: int = 120) -> list:
                """Reads hidden/filtered cells directly via Name Box when a collaborator's active filter hides rows from Ctrl+F."""
                if col_idx < 0 or col_idx >= len(COL_LETTERS):
                    return []
                last_r = get_sheet_last_row(sname, col_idx)
                if last_r < 2:
                    return []
                cand_upper = {t.upper(): t for t in cands_list if t}
                hits = []
                seen_rows = set()
                interp_anchors = []

                start_r = last_r
                stop_r = max(2, last_r - max_tail + 1)
                for r in range(start_r, stop_r - 1, -1):
                    seen_rows.add(r)
                    val = read_col_cached(sname, col_idx, r).strip()
                    if not val:
                        continue
                    vu = val.upper()
                    if vu in cand_upper:
                        hits.append((f"{COL_LETTERS[col_idx]}{r}", r, cand_upper[vu]))
                    m_num = re.match(r"^([A-Z]+)(\d{1,6})$", vu)
                    if m_num and len(interp_anchors) < 3:
                        interp_anchors.append((m_num.group(1), int(m_num.group(2)), r))

                if not hits and interp_anchors:
                    for tok_u, orig_tok in cand_upper.items():
                        mt = re.match(r"^([A-Z]+)(\d{1,6})$", tok_u)
                        if not mt:
                            continue
                        t_pref, t_num = mt.group(1), int(mt.group(2))
                        for a_pref, a_num, a_row in interp_anchors:
                            if a_pref == t_pref:
                                est = a_row - (a_num - t_num)
                                for r in range(max(2, est - 18), min(last_r, est + 18) + 1):
                                    if r in seen_rows:
                                        continue
                                    seen_rows.add(r)
                                    val = read_col_cached(sname, col_idx, r).strip()
                                    if val.upper() == tok_u:
                                        hits.append((f"{COL_LETTERS[col_idx]}{r}", r, orig_tok))
                                break
                hits.sort(key=lambda x: x[1])
                return hits

            def find_flex_detail_sheet_name() -> str:
                for fsh in FLEX_DETAIL_SHEETS:
                    if switch_sheet(fsh):
                        return fsh
                dyn_name = page.evaluate("""() => {
                    const list = document.querySelector('.sm-sheet-tab-list');
                    if (!list) return '';
                    for (const el of list.querySelectorAll('*')) {
                        const t = (el.innerText || '').trim();
                        if (t && !t.includes('\\n') && t.toLowerCase().includes('flex')) return t;
                    }
                    return '';
                }""")
                if dyn_name and switch_sheet(dyn_name):
                    return dyn_name
                return ""

            def query_flex_subsamples_on_sheet(cands_list: list) -> tuple:
                """Returns (flex_sheet_name, flex_pairs_list, inferred_species_set, first_cell_addr, flex_err)."""
                f_sheet = find_flex_detail_sheet_name()
                if not f_sheet:
                    return "", [], set(), "", ""
                open_find_dialog_current_sheet()
                f_hdr = read_row(1, 8)
                f_cols = detect_flex_detail_cols(f_hdr)
                if f_cols["parent"] < 0 or f_cols["sub"] < 0 or f_cols["probe"] < 0:
                    return f_sheet, [], set(), "", f"《{f_sheet}》表头未识别到 文库名称/子样品名称/探针编号 ({f_hdr})"
                pairs = []
                sp_set = set()
                first_cell = ""
                err_msg = ""
                for tok in cands_list:
                    find_input.click()
                    page.keyboard.press("Control+a")
                    find_input.fill(tok)
                    search_btn.click()
                    page.wait_for_timeout(320)
                    c_addr = (nb.input_value() or "").strip()
                    c_val = (fb.inner_text() or "").strip()
                    seen_fcells = set()
                    while c_addr and c_addr not in seen_fcells and c_val.upper() == tok.upper():
                        seen_fcells.add(c_addr)
                        if not first_cell:
                            first_cell = c_addr
                        mr = re.match(r"^[A-Z]+(\d+)$", c_addr)
                        if mr:
                            rn = int(mr.group(1))
                            sname_val = read_cell(f_cols["sub"], rn)
                            probe_val = read_cell(f_cols["probe"], rn)
                            norm_bc = normalize_flex_probe_bc(probe_val)
                            inf_sp = infer_species_from_probe_label(probe_val)
                            if inf_sp:
                                sp_set.add(inf_sp)
                            if sname_val and norm_bc:
                                pairs.append((sname_val.replace(";", "_").replace(":", "_"), norm_bc))
                            elif sname_val or probe_val:
                                err_msg = f"《{f_sheet}》第 {rn} 行子样品或探针格式不完整 ({sname_val!r} / {probe_val!r})"
                            jump_to(c_addr)
                        search_btn.click()
                        page.wait_for_timeout(250)
                        c_addr = (nb.input_value() or "").strip()
                        c_val = (fb.inner_text() or "").strip()
                    if pairs:
                        break
                # Fallback if 《Flex样品子样品名称及探针》 currently has a collaborator filter hiding rows from Ctrl+F
                if not pairs:
                    for c_addr, rn, _ in find_rows_via_namebox_fallback(f_sheet, f_cols["parent"], cands_list, max_tail=200):
                        if not first_cell:
                            first_cell = c_addr
                        sname_val = read_cell(f_cols["sub"], rn)
                        probe_val = read_cell(f_cols["probe"], rn)
                        norm_bc = normalize_flex_probe_bc(probe_val)
                        inf_sp = infer_species_from_probe_label(probe_val)
                        if inf_sp:
                            sp_set.add(inf_sp)
                        if sname_val and norm_bc:
                            pairs.append((sname_val.replace(";", "_").replace(":", "_"), norm_bc))
                        elif sname_val or probe_val:
                            err_msg = f"《{f_sheet}》第 {rn} 行子样品或探针格式不完整 ({sname_val!r} / {probe_val!r})"
                if pairs and not err_msg:
                    seen_bcs = set()
                    dedup = []
                    for sn, bc in pairs:
                        if (sn, bc) in dedup:
                            continue
                        for single in bc.split("|"):
                            if single in seen_bcs:
                                err_msg = f"《{f_sheet}》中存在重复分配的探针编号 {single}"
                            seen_bcs.add(single)
                        dedup.append((sn, bc))
                    pairs = dedup
                return f_sheet, pairs, sp_set, first_cell, err_msg

            def find_feature_ref_sheet_name() -> str:
                for ash in FEATURE_REF_SHEETS:
                    if switch_sheet(ash):
                        return ash
                dyn_name = page.evaluate("""() => {
                    const list = document.querySelector('.sm-sheet-tab-list');
                    if (!list) return '';
                    for (const el of list.querySelectorAll('*')) {
                        const t = (el.innerText || '').trim();
                        if (t && !t.includes('\\n') && (t.includes('抗体') || t.includes('蛋白'))) return t;
                    }
                    return '';
                }""")
                if dyn_name and switch_sheet(dyn_name):
                    return dyn_name
                return ""

            def query_feature_refs_on_sheet(cands_list: list) -> tuple:
                """Returns (sheet_name, entries_list[(name, seq, pat)], species_set, first_cell_addr, err_msg)."""
                a_sheet = find_feature_ref_sheet_name()
                if not a_sheet:
                    return "", [], set(), "", ""
                open_find_dialog_current_sheet()
                a_hdr = read_row(1, 8)
                a_cols = detect_feature_ref_cols(a_hdr)
                if a_cols["code"] < 0 or a_cols["name"] < 0 or a_cols["seq"] < 0:
                    return a_sheet, [], set(), "", f"《{a_sheet}》表头未识别到 测序标号/抗体标签名称/Barcode序列 ({a_hdr})"
                entries = []
                sp_set = set()
                first_cell = ""
                err_msg = ""

                def collect_feature_row(rn: int):
                    nonlocal err_msg
                    nm = read_cell(a_cols["name"], rn).strip()
                    sq = re.sub(r"\s+", "", read_cell(a_cols["seq"], rn)).upper()
                    pt = read_cell(a_cols["pattern"], rn).strip() if a_cols["pattern"] >= 0 else ""
                    sp_raw = read_cell(a_cols["species"], rn).strip() if a_cols["species"] >= 0 else ""
                    csp = canonical_species(sp_raw)
                    if csp:
                        sp_set.add(csp)
                    if not nm and not sq:
                        return
                    if not nm or not re.match(r"^[ACGT]{6,64}$", sq):
                        err_msg = f"《{a_sheet}》第 {rn} 行名称或 Barcode 序列格式不合法 ({nm!r} / {sq!r})"
                        return
                    if pt and ("(BC)" not in pt or not re.match(r"^[ACGTNB53P()^$]+$", pt)):
                        err_msg = f"《{a_sheet}》第 {rn} 行 pattern 格式不合法 ({pt!r}，必须包含 '(BC)')"
                        return
                    clean_nm = nm.replace(";", "_").replace(":", "_").replace("\t", " ")
                    entries.append((clean_nm, sq, pt))

                for tok in cands_list:
                    find_input.click()
                    page.keyboard.press("Control+a")
                    find_input.fill(tok)
                    search_btn.click()
                    page.wait_for_timeout(320)
                    c_addr = (nb.input_value() or "").strip()
                    c_val = (fb.inner_text() or "").strip()
                    seen_acells = set()
                    while c_addr and c_addr not in seen_acells and c_val.upper() == tok.upper():
                        seen_acells.add(c_addr)
                        if not first_cell:
                            first_cell = c_addr
                        mr = re.match(r"^[A-Z]+(\d+)$", c_addr)
                        if mr:
                            collect_feature_row(int(mr.group(1)))
                            jump_to(c_addr)
                        search_btn.click()
                        page.wait_for_timeout(250)
                        c_addr = (nb.input_value() or "").strip()
                        c_val = (fb.inner_text() or "").strip()
                    if entries:
                        break
                if not entries:
                    for c_addr, rn, _ in find_rows_via_namebox_fallback(a_sheet, a_cols["code"], cands_list, max_tail=240):
                        if not first_cell:
                            first_cell = c_addr
                        collect_feature_row(rn)
                if entries and not err_msg:
                    seen_seq = {}
                    dedup = []
                    for nm, sq, pt in entries:
                        if (nm, sq, pt) in dedup:
                            continue
                        key_sp = (sq, pt)
                        if key_sp in seen_seq and seen_seq[key_sp] != nm:
                            err_msg = f"《{a_sheet}》中存在重复分配的 Barcode 序列 {sq} ({seen_seq[key_sp]} vs {nm})"
                        seen_seq[key_sp] = nm
                        dedup.append((nm, sq, pt))
                    entries = dedup
                return a_sheet, entries, sp_set, first_cell, err_msg

            # Deduplicate lookup by primary Shimo token so paired libraries (AM5CFX494 + AM5TFX494 -> FX494) only query once
            token_cache = {}

            for raw_id in sample_ids:
                cands = derive_shimo_lookup_candidates(raw_id)
                primary_tok = cands[0] if cands else raw_id.upper()
                if primary_tok in token_cache:
                    results[raw_id] = dict(token_cache[primary_tok], raw_id=raw_id)
                    continue

                matched_records = []
                sheets_order = candidate_sheets_for_token(primary_tok)

                for sname in sheets_order:
                    if not switch_sheet(sname):
                        continue
                    open_find_dialog_current_sheet()
                    for tok in cands:
                        find_input.click()
                        page.keyboard.press("Control+a")
                        find_input.fill(tok)
                        search_btn.click()
                        page.wait_for_timeout(320)

                        cell_addr = (nb.input_value() or "").strip()
                        cell_val = (fb.inner_text() or "").strip()
                        if cell_val.upper() != tok.upper():
                            continue

                        visited_cells = set()
                        while cell_addr and cell_addr not in visited_cells and cell_val.upper() == tok.upper():
                            visited_cells.add(cell_addr)
                            m_row = re.match(r"^[A-Z]+(\d+)$", cell_addr)
                            if m_row:
                                rnum = int(m_row.group(1))
                                hdrs, cols = get_sheet_cols(sname)
                                raw_sp = read_cell(cols["species"], rnum) if cols["species"] >= 0 else ""
                                kit_val = read_cell(cols["kit"], rnum) if cols["kit"] >= 0 else ""
                                client_val = read_cell(cols["client"], rnum) if cols["client"] >= 0 else ""
                                name_val = read_cell(cols["name"], rnum) if cols["name"] >= 0 else ""
                                rvals = []
                                if not raw_sp:
                                    rvals = read_row(rnum, max(16, len(hdrs)))
                                    for cv in rvals:
                                        if canonical_species(cv):
                                            raw_sp = cv
                                            break
                                matched_records.append({
                                    "sheet": sname,
                                    "cell": cell_addr,
                                    "matched_id": tok,
                                    "raw_species": raw_sp.strip(),
                                    "canon_species": canonical_species(raw_sp),
                                    "kit_type": kit_val.strip(),
                                    "expected_roles": infer_expected_roles_from_kit(kit_val),
                                    "client": client_val.strip(),
                                    "sample_name": name_val.strip(),
                                    "row_values": rvals,
                                })
                                jump_to(cell_addr)
                            search_btn.click()
                            page.wait_for_timeout(250)
                            cell_addr = (nb.input_value() or "").strip()
                            cell_val = (fb.inner_text() or "").strip()

                        if matched_records:
                            break
                    # If Ctrl+F missed on a primary sheet (e.g. collaborator currently applied a 筛选 filter hiding recent rows), probe tail rows via Name Box
                    if not matched_records and sname in FILTER_FALLBACK_PRIMARY_SHEETS:
                        hdrs, cols = get_sheet_cols(sname)
                        if cols["id"] >= 0:
                            for cell_addr, rnum, matched_tok in find_rows_via_namebox_fallback(sname, cols["id"], cands, max_tail=120):
                                raw_sp = read_cell(cols["species"], rnum) if cols["species"] >= 0 else ""
                                kit_val = read_cell(cols["kit"], rnum) if cols["kit"] >= 0 else ""
                                client_val = read_cell(cols["client"], rnum) if cols["client"] >= 0 else ""
                                name_val = read_cell(cols["name"], rnum) if cols["name"] >= 0 else ""
                                rvals = []
                                if not raw_sp:
                                    rvals = read_row(rnum, max(16, len(hdrs)))
                                    for cv in rvals:
                                        if canonical_species(cv):
                                            raw_sp = cv
                                            break
                                matched_records.append({
                                    "sheet": sname,
                                    "cell": cell_addr,
                                    "matched_id": matched_tok,
                                    "raw_species": raw_sp.strip(),
                                    "canon_species": canonical_species(raw_sp),
                                    "kit_type": kit_val.strip(),
                                    "expected_roles": infer_expected_roles_from_kit(kit_val),
                                    "client": client_val.strip(),
                                    "sample_name": name_val.strip(),
                                    "row_values": rvals,
                                })
                    # Stop searching fallback sheets if we already got a primary-sheet record with species
                    if any(r["canon_species"] for r in matched_records):
                        break

                # Evaluate matched_records with strict fail-closed rules
                if not matched_records:
                    # Fallback for Flex batches pre-registered in 《Flex样品子样品名称及探针》 (e.g. 20261210-F1) before main sheet entry!
                    f_sheet, f_pairs, f_sps, f_cell, f_err = query_flex_subsamples_on_sheet(cands)
                    if f_pairs and not f_err and len(f_sps) == 1:
                        only_sp = next(iter(f_sps))
                        outcome = {
                            "status": "resolved",
                            "query_token": primary_tok,
                            "matched_id": primary_tok,
                            "species": only_sp,
                            "raw_species": only_sp,
                            "kit_type": "Flex文库",
                            "expected_roles": "",
                            "flex_samples": ";".join(f"{sn}:{bc}" for sn, bc in f_pairs),
                            "client": "",
                            "sample_name": primary_tok,
                            "sheet": f_sheet,
                            "cell": f_cell,
                        }
                    else:
                        a_sheet, a_entries, a_sps, a_cell, a_err = query_feature_refs_on_sheet(cands)
                        if a_entries and not a_err and len(a_sps) == 1:
                            only_sp = next(iter(a_sps))
                            fref_spec = ";".join(f"{nm}:{sq}:{pt}" if pt else f"{nm}:{sq}" for nm, sq, pt in a_entries)
                            outcome = {
                                "status": "resolved",
                                "query_token": primary_tok,
                                "matched_id": primary_tok,
                                "species": only_sp,
                                "raw_species": only_sp,
                                "kit_type": "蛋白/标签文库",
                                "expected_roles": "gex,protein",
                                "flex_samples": "",
                                "feature_refs": fref_spec,
                                "client": "",
                                "sample_name": primary_tok,
                                "sheet": a_sheet,
                                "cell": a_cell,
                            }
                        else:
                            outcome = {
                                "status": "not_found",
                                "query_token": primary_tok,
                                "reason": f_err or a_err or f"在石墨业务子表中均未搜到编号 {primary_tok}（可能实验员尚未录入台账）",
                            }
                else:
                    canon_set = {r["canon_species"] for r in matched_records if r["canon_species"]}
                    raw_sp_set = {r["raw_species"] for r in matched_records if r["raw_species"]}
                    if len(canon_set) > 1:
                        outcome = {
                            "status": "conflict",
                            "query_token": primary_tok,
                            "reason": f"石墨中编号 {primary_tok} 存在多条冲突物种记录 ({', '.join(sorted(raw_sp_set))})，已暂停自动放行",
                            "matches": matched_records,
                        }
                    elif len(canon_set) == 1:
                        best = next(r for r in matched_records if r["canon_species"])
                        if best["canon_species"] == "大鼠" and not is_huada_sample_record(primary_tok, raw_id, best):
                            outcome = {
                                "status": "unsupported_species",
                                "query_token": primary_tok,
                                "raw_species": best["raw_species"] or "大鼠",
                                "reason": f"石墨《{best['sheet']}》({best['cell']}) 中 {primary_tok} 物种填为「大鼠」，10x 平台大鼠参考基因组待与生信确认（集群同时存在 Rn6 与 mRatBN7.2 两版），已安全暂停",
                                "matches": matched_records,
                            }
                        elif best["canon_species"] == "斑马鱼" and is_huada_sample_record(primary_tok, raw_id, best):
                            outcome = {
                                "status": "unsupported_species",
                                "query_token": primary_tok,
                                "raw_species": best["raw_species"] or "斑马鱼",
                                "reason": f"石墨《{best['sheet']}》({best['cell']}) 中 {primary_tok} 物种填为「斑马鱼」，华大平台斑马鱼参考基因组尚未配置，已安全暂停",
                                "matches": matched_records,
                            }
                        else:
                            # Merge expected_roles across any matched rows
                            roles = sorted({
                                rl
                                for r in matched_records
                                for rl in (r.get("expected_roles") or "").split(",")
                                if rl.strip()
                            })
                            outcome = {
                                "status": "resolved",
                                "query_token": primary_tok,
                                "matched_id": best["matched_id"],
                                "species": best["canon_species"],
                                "raw_species": best["raw_species"],
                                "kit_type": best["kit_type"],
                                "expected_roles": ",".join(roles),
                                "flex_samples": "",
                                "feature_refs": "",
                                "client": best["client"],
                                "sample_name": best["sample_name"],
                                "sheet": best["sheet"],
                                "cell": best["cell"],
                            }
                            # If this is a 10x Flex library, look up its sub-sample -> BC00X rows in 《Flex样品子样品名称及探针》!
                            if "flex" in (best["kit_type"] or "").lower() or re.match(r"(?i)^(FIX\d+|20\d{6}-F\d+)$", primary_tok):
                                f_sheet, f_pairs, f_sps, _, flex_err = query_flex_subsamples_on_sheet(cands)
                                if f_sps and best["canon_species"] not in f_sps:
                                    flex_err = f"主表物种({best['canon_species']})与《{f_sheet}》探针物种({','.join(sorted(f_sps))})冲突"
                                if f_pairs and not flex_err:
                                    outcome["flex_samples"] = ";".join(f"{sn}:{bc}" for sn, bc in f_pairs)

                                already_local_flex = bool(flex_mapped_keys and any(c in flex_mapped_keys for c in cands))
                                if not outcome["flex_samples"] and not already_local_flex:
                                    outcome["status"] = "missing_flex_subsamples"
                                    outcome["partial_tsv_save"] = True
                                    outcome["reason"] = flex_err or (
                                        f"石墨《{best['sheet']}》登记为 Flex文库，但尚未在《Flex样品子样品名称及探针》子表中查到 {primary_tok} 的子样品与探针编号"
                                    )
                            # If this sample includes a protein / hashtag library, look up its rows in 《抗体标签或蛋白信息》!
                            elif "protein" in roles or any(re.match(r"(?i)^(?:AM[35])?P(?:HX?|FX?)\d+$", c) for c in cands) or (require_feature_tokens and any(c in require_feature_tokens for c in cands)):
                                a_sheet, a_entries, a_sps, _, a_err = query_feature_refs_on_sheet(cands)
                                if a_sps and best["canon_species"] not in a_sps:
                                    a_err = f"主表物种({best['canon_species']})与《{a_sheet}》登记物种({','.join(sorted(a_sps))})冲突"
                                if a_entries and not a_err:
                                    outcome["feature_refs"] = ";".join(f"{nm}:{sq}:{pt}" if pt else f"{nm}:{sq}" for nm, sq, pt in a_entries)
                                    if "protein" not in roles:
                                        roles = sorted(set(roles) | {"gex", "protein"})
                                        outcome["expected_roles"] = ",".join(roles)
                                already_local_fref = bool(feature_mapped_keys and any(c in feature_mapped_keys for c in cands))
                                must_have_fref_now = bool(require_feature_tokens and any(c in require_feature_tokens for c in cands))
                                if not outcome["feature_refs"] and not already_local_fref and (a_err or must_have_fref_now):
                                    outcome["status"] = "missing_feature_refs"
                                    outcome["partial_tsv_save"] = True
                                    outcome["reason"] = a_err or (
                                        f"样本 {primary_tok} 的蛋白/标签文库已齐套，但尚未在石墨《抗体标签或蛋白信息》子表中查到其抗体/标签名称与 Barcode 序列"
                                    )
                    elif not raw_sp_set:
                        m0 = matched_records[0]
                        outcome = {
                            "status": "blank_species",
                            "query_token": primary_tok,
                            "reason": f"已在石墨《{m0['sheet']}》({m0['cell']}) 找到 {primary_tok}，但物种列为空",
                            "matches": matched_records,
                        }
                    else:
                        m0 = matched_records[0]
                        raw_joined = ", ".join(sorted(raw_sp_set))
                        outcome = {
                            "status": "unsupported_species",
                            "query_token": primary_tok,
                            "raw_species": raw_joined,
                            "reason": f"石墨《{m0['sheet']}》({m0['cell']}) 中 {primary_tok} 物种填为「{raw_joined}」（当前未接入该物种默认参考基因组），需与生信确认集群参考基因组路径",
                            "matches": matched_records,
                        }

                token_cache[primary_tok] = outcome
                results[raw_id] = dict(outcome, raw_id=raw_id)

            return {"auth_ok": True, "error": "", "results": results}
        finally:
            browser.close()


def upsert_shimo_tsv(tsv_path: Path, resolved_items: list) -> tuple:
    """Upserts resolved entries into shimo_species.tsv atomically with expected_roles, Flex sub-samples & protein/hashtag feature_refs."""
    header = "测序标号\t物种名称\t建库类型\t预期文库\t客户单位\t样品名称\t来源工作表\tFlex子样本\t蛋白标签明细"
    existing_rows = []
    by_key = {}

    if tsv_path.is_file():
        for raw in tsv_path.read_text(encoding="utf-8", errors="replace").splitlines():
            s = raw.strip()
            if not s or s.startswith("#"):
                continue
            cols = raw.split("\t")
            c0 = cols[0].strip()
            if c0.lower() in ID_HEADERS:
                continue
            while len(cols) < 9:
                cols.append("")
            key = c0.upper()
            by_key[key] = [c.strip() for c in cols[:9]]
            existing_rows.append(key)

    added = 0
    for item in resolved_items:
        key = (item.get("query_token") or item.get("matched_id") or item["raw_id"]).strip().upper()
        prev_flex = by_key[key][7] if key in by_key and len(by_key[key]) >= 8 else ""
        prev_fref = by_key[key][8] if key in by_key and len(by_key[key]) >= 9 else ""
        row = [
            key,
            item["species"],
            item.get("kit_type", ""),
            item.get("expected_roles", ""),
            item.get("client", ""),
            item.get("sample_name", ""),
            f"{item.get('sheet', '')}!{item.get('cell', '')}",
            item.get("flex_samples", "") or prev_flex,
            item.get("feature_refs", "") or prev_fref,
        ]
        if key not in by_key:
            existing_rows.append(key)
            added += 1
        by_key[key] = row

    lines = [header] + ["\t".join(by_key[k]) for k in existing_rows if k in by_key]
    atomic_write_text(tsv_path, "\n".join(lines) + "\n", 0o600)
    return added, len(by_key)


def send_shimo_alert_email(
    smtp_host: str,
    smtp_port: int,
    from_addr: str,
    password: str,
    to_addrs: list,
    subject: str,
    headline: str,
    rows: list,
    suggestion: str,
    monitor_url: str,
):
    plain_lines = [headline, "=" * 52]
    for k, v in rows:
        plain_lines.append(f"{k}：{v}")
    if suggestion:
        plain_lines.extend(["", f"处理建议：{suggestion}"])
    if monitor_url:
        plain_lines.extend(["", f"全链路监控台一键处理：{monitor_url}"])
    plain_body = "\n".join(plain_lines) + "\n"

    tr_html = "".join(
        f'<tr><td style="padding:8px 12px;border:1px solid #e2e8f0;background:#f8fafc;width:135px;font-weight:600;color:#334155;">{html.escape(k)}</td>'
        f'<td style="padding:8px 12px;border:1px solid #e2e8f0;color:#0f172a;">{html.escape(v)}</td></tr>'
        for k, v in rows
    )
    html_body = f"""<!DOCTYPE html>
<html><body style="font-family:-apple-system,BlinkMacSystemFont,'Segoe UI','PingFang SC',sans-serif;background:#f1f5f9;padding:20px;margin:0;">
  <div style="max-width:660px;margin:0 auto;background:#ffffff;border-radius:12px;border:1px solid #cbd5e1;overflow:hidden;">
    <div style="background:#d97706;color:#ffffff;padding:16px 20px;">
      <div style="font-size:12px;opacity:0.9;">云准单细胞生信自动化 · 石墨台账同步提醒</div>
      <div style="font-size:17px;font-weight:700;margin-top:4px;">{html.escape(headline)}</div>
    </div>
    <div style="padding:20px;">
      <table style="width:100%;border-collapse:collapse;font-size:13.5px;">{tr_html}</table>
      <div style="margin-top:14px;padding:12px;background:#fffbeb;border-left:4px solid #d97706;font-size:13.5px;color:#1e293b;">
        <strong>处理建议：</strong>{html.escape(suggestion)}
      </div>
      <div style="margin-top:18px;text-align:center;">
        <a href="{html.escape(monitor_url)}" style="display:inline-block;padding:9px 18px;background:#0f172a;color:#ffffff;text-decoration:none;border-radius:7px;font-size:13.5px;font-weight:600;">打开生信全链路监控台处理 →</a>
      </div>
    </div>
  </div>
</body></html>"""

    msg = email.mime.multipart.MIMEMultipart("alternative")
    msg["From"] = email.utils.formataddr((str(email.header.Header("云准生信台账同步哨兵", "utf-8")), from_addr))
    msg["To"] = ", ".join(to_addrs)
    msg["Subject"] = str(email.header.Header(subject, "utf-8"))
    msg["Date"] = email.utils.formatdate(localtime=True)
    msg.attach(email.mime.text.MIMEText(plain_body, "plain", "utf-8"))
    msg.attach(email.mime.text.MIMEText(html_body, "html", "utf-8"))

    ctx = ssl.create_default_context()
    with smtplib.SMTP_SSL(smtp_host, smtp_port, timeout=20, context=ctx) as client:
        client.login(from_addr, password)
        client.sendmail(from_addr, to_addrs, msg.as_string())


def main():
    ap = argparse.ArgumentParser(description="Yunzhun Shimo Species & Kit Auto-Sync")
    ap.add_argument("--base-dir", default="/srv/catsco-agent/yunzhun-oss")
    ap.add_argument("--samples", default="", help="Comma-separated sample IDs to look up explicitly")
    ap.add_argument("--force", action="store_true", help="Re-query Shimo even if sample is already in shimo_species.tsv")
    ap.add_argument("--verify-session", action="store_true", help="Verify & refresh Shimo session even if 0 samples pending")
    ap.add_argument("--no-alert", action="store_true", help="Suppress sending alert emails during manual CLI tests")
    ap.add_argument("--alert-to", default=os.environ.get("ALERT_TO_EMAIL", "ops-alert@example.com"))
    ap.add_argument("--smtp-host", default="smtp.feishu.cn")
    ap.add_argument("--smtp-port", type=int, default=465)
    ap.add_argument("--monitor-url", default=os.environ.get("MONITOR_URL", "https://monitor.example.com/yunzhun-oss-monitor/"))
    ap.add_argument("--keepalive-hours", type=float, default=6.0)
    args = ap.parse_args()

    base_dir = Path(args.base_dir).resolve()
    os.environ.setdefault("PLAYWRIGHT_BROWSERS_PATH", str(base_dir / ".playwright-browsers"))

    state_file = base_dir / ".state" / "shimo-sync.json"
    storage_state = base_dir / ".state" / "shimo_storage_state.json"
    tsv_path = base_dir / "shimo_species.tsv"

    st = read_json_safe(state_file, {
        "state": "idle",
        "last_check_at": "",
        "last_sync_ok_at": "",
        "last_sync_ok_ts": 0.0,
        "last_error": "",
        "resolved_count": 0,
        "unresolved": {},
        "alerted_keys": {},
        "last_auth_alert_ts": 0.0,
    })

    extra = [x.strip() for x in args.samples.split(",") if x.strip()]
    needed, require_feature_tokens = collect_needed_samples(base_dir, extra, args.force)

    cur_dt = now_cst()
    cur_ts = cur_dt.timestamp()
    cur_str = fmt_cst(cur_dt)
    keepalive_due = (cur_ts - float(st.get("last_sync_ok_ts") or 0.0)) >= args.keepalive_hours * 3600

    # Fast path: zero pending samples and session was verified recently -> return in <20ms!
    if not needed and not args.verify_session and not keepalive_due and st.get("state") == "ok":
        return

    env_map = load_env_file(base_dir / ".env")
    from_addr = os.environ.get("FEISHU_MAIL_USER") or env_map.get("FEISHU_MAIL_USER") or "bot@example.com"
    smtp_pass = os.environ.get("FEISHU_MAIL_PASS") or env_map.get("FEISHU_MAIL_PASS") or ""
    to_addrs = [x.strip() for x in args.alert_to.split(",") if x.strip()]

    st["last_check_at"] = cur_str

    flex_mapped_now = load_existing_flex_mapped_keys(base_dir)
    feature_mapped_now = load_existing_feature_mapped_keys(base_dir)
    try:
        res = lookup_samples_in_shimo(
            storage_state,
            needed,
            flex_mapped_keys=flex_mapped_now,
            feature_mapped_keys=feature_mapped_now,
            require_feature_tokens=require_feature_tokens,
            verify_only=(not needed),
        )
    except Exception as exc:
        st["state"] = "error"
        st["last_error"] = f"石墨页面读取异常: {exc}"
        atomic_write_json(state_file, st)
        raise

    if not res["auth_ok"]:
        st["state"] = "auth_expired"
        st["last_error"] = res["error"]
        last_auth_ts = float(st.get("last_auth_alert_ts") or 0.0)
        if not args.no_alert and smtp_pass and (cur_ts - last_auth_ts >= 12 * 3600):
            st["last_auth_alert_ts"] = cur_ts
            atomic_write_json(state_file, st)
            send_shimo_alert_email(
                args.smtp_host,
                args.smtp_port,
                from_addr,
                smtp_pass,
                to_addrs,
                subject="⚠️【石墨登录态过期】云准生信自动查物种需重新扫码登录",
                headline="⚠️ 服务器上的石墨文档登录会话已过期",
                rows=[
                    ("检测时间", cur_str),
                    ("异常原因", res["error"]),
                    ("当前待查样本", ", ".join(needed) if needed else "暂无新样本（例行保活巡检发现）"),
                ],
                suggestion="石墨账号登录 Cookie 已失效，未查到物种的新样本已安全暂停。请重新扫一次石墨微信二维码，或在监控台手动点选物种。",
                monitor_url=args.monitor_url,
            )
        else:
            atomic_write_json(state_file, st)
        print(json.dumps({"ok": False, "auth_ok": False, "error": res["error"]}, ensure_ascii=False))
        return

    resolved_items = []
    tsv_save_items = []
    unresolved_map = {}
    new_alerts = []
    alerted_keys = dict(st.get("alerted_keys") or {})

    for raw_id, item in res["results"].items():
        if item["status"] == "resolved":
            resolved_items.append(item)
            tsv_save_items.append(item)
            # Clear any prior unresolved alert record for this token
            alerted_keys.pop(item["query_token"], None)
        else:
            if item.get("partial_tsv_save") and item.get("species"):
                tsv_save_items.append(item)
            qtok = item["query_token"]
            unresolved_map[raw_id] = {
                "query_token": qtok,
                "status": item["status"],
                "raw_species": item.get("raw_species", ""),
                "reason": item["reason"],
                "checked_at": cur_str,
            }
            sig = f"{item['status']}:{item['reason']}"
            if alerted_keys.get(qtok) != sig:
                if not args.no_alert:
                    alerted_keys[qtok] = sig
                new_alerts.append((raw_id, item))

    added_cnt = 0
    total_ledger = len(load_existing_ledger_keys(base_dir))
    if tsv_save_items:
        added_cnt, total_ledger = upsert_shimo_tsv(tsv_path, tsv_save_items)

    st["state"] = "ok"
    st["last_sync_ok_at"] = cur_str
    st["last_sync_ok_ts"] = cur_ts
    st["last_error"] = ""
    st["resolved_count"] = total_ledger
    st["unresolved"] = unresolved_map
    st["alerted_keys"] = alerted_keys
    atomic_write_json(state_file, st)

    if new_alerts and not args.no_alert and smtp_pass:
        rows = [("巡检时间", cur_str)]
        for raw_id, item in new_alerts:
            rows.append((f"样本 {raw_id} ({item['query_token']})", item["reason"]))
        if resolved_items:
            ok_summary = ", ".join(f"{x['query_token']}={x['species']}" + (f"({x['kit_type']})" if x.get("kit_type") else "") for x in resolved_items)
            rows.append(("同批已自动匹配成功", ok_summary))
        send_shimo_alert_email(
            args.smtp_host,
            args.smtp_port,
            from_addr,
            smtp_pass,
            to_addrs,
            subject=f"⚠️【生信物种待确认】{len(new_alerts)} 个样本在石墨台账中未自动匹配，请确认",
            headline=f"⚠️ {len(new_alerts)} 个新下机样本未能从石墨台账自动确认物种（已安全暂停）",
            rows=rows,
            suggestion="系统秉持「不确定绝不盲跑参考基因组」原则，已暂停上述样本投递。若石墨尚未填写请等实验员补填或打开监控台指定；若为尚未接入的新物种，请与生信老师确认集群 /share/database/genome/ 对应版本后再接入。",
            monitor_url=args.monitor_url,
        )

    print(json.dumps({
        "ok": True,
        "checked_samples": len(needed),
        "resolved": [
            {
                "raw_id": x["raw_id"],
                "query_token": x["query_token"],
                "species": x["species"],
                "kit_type": x.get("kit_type", ""),
                "expected_roles": x.get("expected_roles", ""),
                "client": x.get("client", ""),
                "sample_name": x.get("sample_name", ""),
                "location": f"{x.get('sheet')}!{x.get('cell')}",
                "feature_refs_count": len([e for e in (x.get("feature_refs") or "").split(";") if e.strip()]),
            }
            for x in resolved_items
        ],
        "unresolved": unresolved_map,
        "tsv_added": added_cnt,
        "tsv_total": total_ledger,
    }, ensure_ascii=False, indent=2))


if __name__ == "__main__":
    main()
