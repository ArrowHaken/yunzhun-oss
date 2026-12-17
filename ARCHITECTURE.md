# 架构说明

本文描述代码结构与运行逻辑，面向维护者。部署与配置见 [README.md](README.md)。

## 1. 总体流程

单次运行（通常由 cron 触发）是一个五阶段的批处理，所有持久状态都在本地 `runtime.state_file` 中：

```text
cron ─► main.go runCLI
         │  config.go  加载 YAML（KnownFields 严格模式）+ .env，校验，决定 dry-run / execute
         ▼
 ┌─ 1. 收信   mail.go       每个邮箱：IMAP TLS → UID SEARCH SINCE N 天 → BODY.PEEK 读取（不标已读）
 │                          状态中已有记录的邮件直接跳过，不计入 max_messages
 ├─ 2. 提取   classify.go   正则提取 oss:// obs:// → normalizeAddress 校验 → 必须出现在原文 → 按厂商分组
 ├─ 3. 入库   main.go recordDelivery + state.go
 │            任务 ID = sha256(执行配置, 厂商, 地址)：同一地址的多封邮件共用一个任务
 │            MessageState{邮箱 scope, UID, 任务 ID 列表}；每封邮件处理后立即落盘
 │            提取失败 → MessageState.Error（blocked 邮件），不再重复解析
 ├─ 4. 执行   vendors.go + ssh.go   任务 ID 排序后逐个执行，共用一条 SSH 连接
 │            服务器端：flock -E 75 + timeout → sh -c <生成的 job 脚本>
 │              下载 → 校验 MD5 清单格式 → md5sum -c → 仅已验证文件发布到 deliveries/<task>/<attempt>/
 │              校验失败：损坏文件移入 quarantine/，退出码映射为任务状态
 └─ 5. 确认   main.go       对收信成功且 mark_seen 的邮箱：邮件关联任务全部 done → 标记已读
```

dry-run 只执行 1–3 并打印计划，不取本地锁、不写状态、不连 SSH、不标已读。

## 2. 模块

| 文件 | 职责 |
|---|---|
| `main.go` | CLI 参数、阶段编排、任务状态转换、blocked 邮件处理、邮件确认 |
| `config.go` | 配置结构、默认值、校验；本地相对路径以配置文件所在目录为基准 |
| `mail.go` | IMAP 客户端、MIME / HTML 解析、大小限制、邮箱 scope 与邮件键 |
| `classify.go` | 正则提取、地址规范化与安全校验、原文溯源、发件域过滤 |
| `state.go` | 状态文件 v2：原子写、本地 flock、`executionScope`、digest |
| `vendors.go` | 生成远程 job 脚本，远程退出码 → `StepResult` |
| `ssh.go` | known_hosts 强校验的 SSH、输出尾部缓冲（64 KB）、连接不确定性上报 |
| `scripts/download-oss.sh` | `ossutil cp -r` 的薄封装，编译时嵌入二进制 |

接口边界：`MailSource`（main.go）和 `Remote`（ssh.go）是仅有的两个外部依赖抽象，测试用 fake 实现替换。

## 3. 数据模型（state.go）

```text
State
├─ version: 2
├─ execution_scope   = digest(SSH host/port/user, 所有厂商 server 配置)
├─ tasks[id]         Task{vendor, address, status, attempts, error, output_dir}
└─ messages[key]     MessageState{scope, uid, tasks[], ignored, acknowledged, error}
                     key   = digest(邮箱 scope, UID)
                     scope = digest(host, port, user, folder, UIDVALIDITY)
```

- **任务与邮件是多对多关系**：A、B 两封邮件都提到同一 URI 时只下载一次，两封邮件都等它完成后再确认。
- **执行配置变化需换状态文件**：`execution_scope` 不一致时直接拒绝运行，避免把旧配置下的 done 记录用到新服务器 / 新目录。
- 消息记录的三种终态：有任务（等待任务完成后确认）、`ignored`（无交付地址，永不确认）、`error`（blocked）。

## 4. 状态机

### 任务

```text
pending ──► running ──► done
   ▲           │
   │           ├─► failed  （可重试，attempts < max_attempts 时本轮继续重试）
   │           └─► blocked （需人工处理）
   └──── -retry-failed 将 failed / blocked 重置为 pending、attempts=0
```

远程退出码映射（vendors.go `executeTask`）：

| 退出码 | 含义 | 结果 | 本轮后续 |
|---|---|---|---|
| 0 | 成功 | done，记录 output_dir | 继续 |
| 75 | 服务器锁被占用 | pending，不消耗次数 | **停止本轮** |
| 70 | 下载命令失败 | failed，可重试 | 继续 |
| 67 | MD5 不匹配（已隔离） | failed，可重试 | 继续 |
| 124 / 137、SSH 中断、本地超时 | 无法确认远程是否结束 | failed | **停止本轮** |
| 65 | 路径越界 / 清单非法 / 目标已存在 | blocked | 继续 |
| 66 | 未下载到新的 MD5 清单 | blocked | 继续 |
| 68 | process_md5.sh 失败 | blocked | 继续 |
| 69 | 服务器缺少必需工具 | blocked | 继续 |

两个“停止本轮”的原因相同：不能在远程状态不明时提交下一个任务。下一轮必须重新取得同一把远程锁。

### 邮件

```text
新邮件 ─► 提取成功、有地址 ─► tasks=[...] ─► 全部 done ─► 标已读（acknowledged）
       ├► 提取成功、无地址 ─► ignored（不再处理）
       └► 提取失败 ──────────► error（blocked）：不再解析、不占 max_messages，每轮报错
                                -retry-failed 删除该记录 → 下轮在回看窗口内重新解析
```

## 5. 核心不变量

1. **只有落盘后才确认**：邮件标已读发生在任务 done 且状态成功写入之后。确认失败不回退任务，下轮只重试确认。
2. **发现与扫描窗口解耦**：任务一旦入库就独立存在，邮件移出 `since_days` 窗口、被人工读过都不影响。
3. **地址只来自原文**：所有地址必须能在邮件证据（主题 + 正文 + HTML href）中找到并通过格式校验；程序不推断、不修正地址。
4. **远程只执行程序生成的脚本**：地址、路径全部经 `shellQuote`；配置值是数据而非 shell 表达式。
5. **单写者**：本地 `state_file.lock`（flock）保证同一状态文件只有一个执行进程；服务器端 `<root>/.yunzhun/download.lock` 保证同一下载根目录只有一个任务。远程锁描述符会被子进程继承，控制端断开后孤儿进程仍持锁。
6. **尝试隔离**：每次尝试有随机 attempt ID，日志、暂存、隔离文件都在 `.yunzhun/<task>/<attempt>/` 下；结果只发布到 `deliveries/<task>/<attempt>/`，不同任务不共用最终文件。

## 6. 三种下载模式

| 模式 | 触发条件 | 下载位置 | MD5 |
|---|---|---|---|
| 诺禾 + ossutil（推荐） | `server.ossutil` 非空 | `.yunzhun/<task>/<attempt>/incoming/`，每次尝试全新目录 | 必须（默认 `MD5.txt`） |
| 诺禾 + 原 run.sh | `workdir` + `template_config` + `run_script` | 共享 `download_root`；损坏文件隔离后重新下载 | 必须 |
| 星源 obsutil | 厂商 `xingyuan` | 直接下载到 `deliveries/<task>/<attempt>/` | 仅配置 `md5_file` 时校验 |

服务器目录布局：

```text
<download_root 或 workdir>/
├─ .yunzhun/
│  ├─ download.lock
│  └─ <task-id>/<attempt-id>/
│     ├─ incoming/            # 仅 ossutil 模式
│     ├─ download.log
│     ├─ previous-MD5.txt     # 原有清单（若存在）
│     ├─ md5.log
│     ├─ process-md5.log      # 若配置后处理
│     └─ quarantine/          # 损坏文件
└─ deliveries/<task-id>/<attempt-id>/   # 已验证结果 + 清单副本
```

以上目录均不会自动清理。

## 7. 已知限制

- **MIME 解析失败的邮件仍会重复抓取**：`Mailbox.Fetch` 内的解析错误（超大、MIME 损坏）不经过 `recordDelivery`，不会记为 blocked，每轮重新抓取并计入 `max_messages`。
- **锁占用 / 结果不确定会停止整轮**，包括后续任务和邮件确认。积压较多时吞吐受影响，但能保证安全。
- **同一路径内容更新不会重新下载**：任务 ID 只由地址决定，同一 URI 的二次交付会复用 done 任务，需要换状态文件。
- **控制端必须稳定在线**：远程任务是持锁的 SSH 前台任务，并非独立的远程队列。
- **服务器端脚本未在真实 Linux 下载服务器上验证**：shell 测试在 macOS 上使用 coreutils 测试替身。

## 8. 范围之外：重命名

下载之后按内部文库编号重命名的环节尚未实现。`questions-doc/` 中的待确认清单列出了它的前置条件，其中两项是硬阻塞：

1. 送测样本名 → 内部文库编号的映射来源（邮件中没有这份信息）；
2. 下载服务器 `/backup` 分区已满。

重命名应在 `deliveries/<task>/<attempt>/` 之后作为独立步骤，先校验再改名，并保留厂商原始文件名。
