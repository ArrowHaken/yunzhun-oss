# 云准 · 单细胞生信交付全链路自动化系统与监控台 (`yunzhun-oss`)

面向单细胞测序业务交付场景的 **7×24h 邮件驱动数据拉取、MD5 完整性校验、多平台 FASTQ 规范化重命名、在线台账物种/Flex 探针自动同步、SGE 计算集群读写分离调度及全链路可视化监控系统**。

---

## 核心能力总览

```text
[测序厂商交付邮件 (IMAP PEEK 只读轮询)]
   │  自动识别诺禾(OSS) / 星源(OBS) / 海普洛斯(Rayfile) / 解码(OSS)，陌生编号前缀安全拦截
   ▼
[阶段 ①~④ 原始数据拉取、MD5 强校验 & 零拷贝软链重命名]
   │  隔离目录下载 → 逐文件 md5sum 校验与坏包隔离 → 生成 10x / 华大 C4 标准软链接与 rename-manifest.json
   ▼
[阶段 ⑤ 石墨项目台账无头只读同步 (scripts/shimo_sync.py)]
   │  自动解析样本物种(人/小鼠)、5' 多组学配对预期(GEX+TCR+BCR) 及 10x Flex 混样子样品→BC00X 探针映射
   ▼
[阶段 ⑥ SGE 集群节点读写分离调度 & 质控归档通知]
   │  node01/node02 本地 NVMe SSD 高速计算 → Cell Ranger 7.1.0/9.0.1/multi/Flex/ATAC/ARC & 华大 C4
   │  → 成果归档至共享盘并自动清理节点 SSD → SMTP 发送质控指标汇总邮件
   ▼
[全链路实时 Web 监控台 (dashboard/)] + [反向隧道健康巡检告警 (scripts/tunnel_watchdog.py)]
```

### 1. 多厂商邮件解析与安全下载（Phase A）
- **只读无侵入收信**：通过 IMAP `BODY.PEEK[]` 轮询交付收件箱（支持 `mark_seen: false` 不改动原邮箱未读状态），自动过滤非交付通知邮件并在监控台展示审计原因。
- **多云端协议支持**：内置支持阿里云 `ossutil`（诺禾、解码）、华为云 `obsutil`（星源，支持自动提取邮件内临时 AK/SK）及 `rayfile-c`（海普洛斯，带服务端白名单与参数防注入校验）。
- **前置安全护栏**：磁盘余量阈值保护；遇到不在已确认编码规则内的陌生样本编号前缀自动暂停下载并标记待人工确认，杜绝误占共享存储或错跑生信流程。
- **零拷贝规范化命名**：MD5 全量校验通过后，自动以软链接（symlink）构建符合 10x Cell Ranger / 华大 DNBelab C4 命名规范的 `standardized/` 目录，零额外磁盘占用。

### 2. 石墨台账自动同步与多产品线生信路由（Phase B）
- **台账物种与配对推理**（`scripts/shimo_sync.py`）：基于持久化登录态以纯只读模式检索在线项目总表（含协作者开启表格筛选时的隐藏行回退读取），自动匹配物种、识别 `5' GEM-X + TCR + BCR` 跨批次分批下机齐套关系，以及提取 `10x Flex` 混样子样品与 `BC001~BC016` 探针编号（自动执行纯 ASCII `sample_id` 清洗与重复探针拦截）。
- **自动化管线路由**（`pipeline_router.go`）：
  - `10x 3' v3.1 / 5' v2` → `cellranger-7.1.0`
  - `10x 3' v4 (GEM-X) / 5' v3 (GEM-X)` → `cellranger-9.0.1`（单文库 `count` / 多文库 `multi`）
  - `10x Flex 混样拆分` → `cellranger-9.0.1 multi`（`2020-A v1.0.1` 探针集）
  - `10x ATAC / Multiome ATAC+RNA` → `cellranger-atac` / `cellranger-arc`
  - `华大 3' C4 (cDNA + Oligo) / 华大 ATAC` → `dnbc4tools`
- **HPC 集群节点读写分离**（`scheduler.go`）：根据 `qhost` / `qstat` 实时负载、可用内存与并发上限守卫自动择优投递至计算节点；中间高 IO 临时目录写入计算节点本地 NVMe SSD，校验完必交产物后归档回共享存储并清理节点 SSD。

### 3. 全链路实时 Web 监控台（`dashboard/`）
- **5 秒级实时态势感知**：按交付邮件批次归类展示「邮件识别 → 云端拉取进度 → MD5 校验 → 软链重命名 → SGE 节点 6 子阶段进度 → 归档发信」全周期状态。
- **集群资源雷达**：实时展示各计算节点 CPU 负载、内存余量、节点本地 NVMe 工作区占用及共享存储余量。
- **在线查看官方 QC 报告与交互管控**：支持在浏览器直接打开单样本及 Flex 各拆分后子样品的 `web_summary.html` 官方质控报告、查看 SGE 实时日志、人工一键放行/忽略待确认批次或手动指定物种。

---

## 目录结构

| 路径 | 说明 |
| :--- | :--- |
| `main.go` / `config.go` / `state.go` | CLI 入口、YAML + `.env` 严格配置校验、原子持久化状态机 |
| `mail.go` / `mail_parse_meta.go` / `classify.go` | IMAP 只读抓取、邮件正文质控表解析、厂商 URI 提取与安全校验 |
| `vendors.go` / `rename.go` / `ssh.go` | 远端隔离下载、MD5 校验与损坏文件隔离、10x/华大标准软链重命名 |
| `sample_rules.go` / `metadata.go` | 17+ 类单细胞与 Flex 文库编码规则解析、石墨 TSV/XLSX 与 YAML 元数据合并 |
| `analysis_state.go` / `pipeline_router.go` / `scheduler.go` | 多文库齐套状态机、生信命令与 `multi_config.csv` 生成器、SGE 限流调度器 |
| `notify.go` | 批次全部样本完成后的 SMTP HTML 质控指标汇总通知 |
| `dashboard/` | 全链路实时 Web 监控台后端（`server.py`）与单页前端（`static/`） |
| `scripts/shimo_sync.py` | 石墨在线表格无头只读物种与 Flex 子样品探针同步脚本（支持异常告警） |
| `scripts/tunnel_watchdog.py` | 内网跳板机 `frp` 反向隧道连通性巡检与断线/恢复邮件预警脚本 |

---

## 快速开始

### 1. 编译与配置后端引擎

环境要求：Go `1.26+`；远端集群登录节点具备 POSIX `sh`、`flock`、`timeout`、`md5sum`、对应厂商命令行客户端（`ossutil` / `obsutil` / `rayfile-c`）及 SGE（`qsub` / `qstat` / `qhost`）。

```bash
cp config.yaml.example config.yaml
cp .env.example .env
chmod 600 config.yaml .env
# 按实际环境填写 .env 与 config.yaml 中的邮箱、SSH known_hosts 与集群路径

# 本地构建（或交叉编译 Linux 二进制）
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o bin/yunzhun-oss .

# Dry-run 预览邮件解析计划（不落盘、不连 SSH）
./bin/yunzhun-oss -c config.yaml -dry-run

# 正式执行一轮下载校验与分析调度
./bin/yunzhun-oss -c config.yaml -execute
```

### 2. 启动全链路 Web 监控台

```bash
python3 dashboard/server.py \
  --base-dir . \
  --ssh-alias yunzhun-cluster-test \
  --host 127.0.0.1 \
  --port 18986
```

启动后访问 `http://127.0.0.1:18986/`（生产环境可置于反向代理或网关之后）。

### 3. 运行测试

```bash
go test ./...
python3 -m py_compile dashboard/server.py scripts/shimo_sync.py scripts/tunnel_watchdog.py
```
