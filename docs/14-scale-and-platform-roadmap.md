# 扩展平台设计与实施路线

本文把单项目版扩展为多租户、企业登录、用量计费、告警和多节点部署所需的工程边界。它补充 0.2.3 的需求复核，不宣称这些能力已经在当前版本中完成。

## 当前边界

当前版本已经完成默认租户迁移、租户创建和列表 API、租户暂停与恢复、平台管理员在暂停状态下的恢复入口、新租户配额与 owner 成员初始化、平台管理员与租户管理员的管理范围隔离、租户成员和 owner/admin/operator/viewer 角色数据、owner/admin 成员变更权限、请求身份租户字段、OIDC tenant claim 到 session 的租户映射、主要控制面查询隔离、非默认租户 ingest 到 segments/files/traffic/parser traffic/usage 的端到端归属、v13 traffic/parser traffic 复合键迁移、v14 key usage 复合键迁移、v15 billing price 版本迁移、v16 source/parser 租户内名称唯一性迁移、v17 查询配额迁移、v18 软限额迁移、rewrite/archive/rebuild/retention 的租户归属保持、不可变用量事件、按月用量聚合、JSON 和 CSV 账单导出、租户范围的告警规则触发/恢复基础、进程内定时告警评估、告警事件查询和签名 Webhook 投递重试、租户月度事件和字节配额、按月价格版本账单重放、OIDC discovery、授权 URL、authorization code 回调、RS256 issuer/audience/nonce/时间验证、JWKS 加载、HMAC state 校验和 SSO subject 到成员角色映射、目录内持久 writer epoch、TTL 条件接管、共享文件租约、主动释放、写入发布前二次 epoch 校验、陈旧 epoch 拒绝、维护线程 fencing、Prometheus lease 指标和 readiness 摘除。共享文件租约已做本地语义测试，真实 NFS 或云文件系统的自动故障切换演练仍未完成。WAL 镜像和归档恢复提供单节点故障后的恢复路径。`scripts/cost_baseline.py` 只把本地 benchmark 的实测字节和吞吐整理成可复现记录，不填写云厂商价格，也不替代生产计价。

Compose 使用镜像内的 `cairn version` 健康检查，并依赖多架构基础镜像。Helm agent 默认允许 amd64 和 arm64 的 Vector 多架构镜像，可通过 `nodeSelector.kubernetes.io/arch` 固定单一架构。真实 ARM64 节点仍需要实体设备上的启动、写入、查询、升级和恢复演练。

成本基线工具支持单次样本和 `--aggregate` 多次样本聚合，输出事件量、输入字节、存储字节、总时长和吞吐。样本可额外提供 `workload_bytes`，按 `write_bytes`、`query_bytes`、`archive_bytes`、`network_bytes`、`backup_bytes` 和 `replica_bytes` 分开记录，聚合时逐项相加。聚合结果仍标记为本地 benchmark，不能替代生产云账单。

`make platform-matrix` 汇总本地可执行的三架构归档、Helm chart、Compose 配置、本地 MinIO 对象存储读写和云转发脚本语法检查。缺少 Docker、Helm、MinIO 或 Node.js 时会明确输出跳过原因。该矩阵不伪造实体 ARM64、真实云对象存储或 Kubernetes 集群证据。

Kubernetes live smoke 可在有权限的测试集群中执行 `make k8s-live K8S_ENDPOINT=https://cairn.example.test K8S_SECRET=cairn-write-token K8S_NAMESPACE=cairn-live`。脚本要求 `kubectl` 当前 context 可达、Helm 可用、目标 namespace 中已有只读引用的 token Secret。它会安装 `deploy/cairn-agent`、等待 DaemonSet Ready、记录节点架构、删除一个 agent Pod 并等待替换 Pod。默认清理 Helm release 和脚本创建的 namespace，使用 `KUBE_CONTEXT=...` 选择 context，使用 `--keep` 运行脚本时保留资源以便检查。该 smoke 不创建或输出令牌，也不宣称接收端写入、磁盘队列恢复或实体 ARM64 证据已经完成。

本轮平台矩阵已通过三架构归档、Helm chart、Compose、MinIO 对象存储和三个云转发脚本语法检查。Linux ARM64 与 Linux AMD64 发布包还分别完成了容器内备份、`verify`、恢复目录启动和 MCP 事件总数查询。容器结果不能替代实体 ARM64 主机验收。

本地高可用回归还以 race detector 重复运行共享文件租约、SQLite writer lease、TTL 接管、主动释放和陈旧 epoch fencing 测试 50 次。每轮均通过，未发现数据竞争、多个租约胜者或陈旧写入。该结果验证本地文件语义，不能替代真实 NFS 或云文件系统故障切换演练。

可用 `make ha-regression` 重复运行同一组租约、WAL 重放、镜像恢复、备份恢复和崩溃边界测试。默认运行 5 轮，增加 `HA_COUNT=100` 可复现本地 100 轮证据。命令使用 race detector，失败会返回非零退出码并保留 Go 的失败输出。

发布站点的三平台资产可用 `CAIRN_RELEASE_BASE_URL=https://.../ make release-download-test` 验证。若 GitHub 的公开下载路由返回 404，可使用 `CAIRN_GITHUB_REPO=weequan93/cairn make release-download-test`，通过 GitHub CLI 下载 Release API 资产。脚本下载每个归档及其 `.sha256` 文件，检查校验和、归档路径穿越、文件权限和必需文件。它不会执行目标架构二进制，下载后仍需运行包内烟测。

Linux 包级烟测还会在容器内停止服务后执行 `backup` 和 `verify`，把备份恢复到独立目录，重新启动包并通过 MCP 查询恢复后的事件总数。该检查已在本地 Linux ARM64 和 Linux AMD64 容器中通过，验证的是发布包和本地容器运行时，不能替代实体 ARM64 主机的升级验收。

成本工具可通过 `--prices prices.json` 接收按类别填写的每十进制 GB 单价文件，输出 `estimated_cost.by_category` 和总额。结果会保留币种、单位和输入单价，适合与云厂商账单逐项核对。没有单价文件时不会猜测价格。

## 外部环境验收清单

以下项目不能由本地模拟替代。每次验收都应保存命令输出、版本信息、配置摘要和结果文件，禁止保存令牌、密码或完整生产日志。

### 实体 Linux ARM64

在干净的 ARM64 主机上下载 `linux-arm64` 归档，先执行 `sha256sum -c` 和 `./cairn version`。使用独立数据目录依次完成启动、NDJSON 写入、带时间窗查询、重启、`verify`、`backup` 和恢复目录查询。升级测试要从 0.2.2 或 0.2.3 的旧目录开始，保留升级前备份。通过条件是写入总数、已知 Trace、原文和 `verify` 结果在重启、升级和恢复后保持一致，记录启动架构、内核、glibc、磁盘类型、耗时和峰值内存。

### Kubernetes 与 Vector

在 amd64 和 arm64 节点各执行一次 `helm lint deploy/cairn-agent` 与带 `nodeSelector.kubernetes.io/arch` 的 `helm template`。部署临时命名空间和专用 Secret，验证 DaemonSet 为 Ready、Vector 能写入测试服务、删除 Pod 后检查点可重放。暂停 Cairn 接收端，确认磁盘队列增长，恢复接收端后核对唯一日志 ID 和总数。通过条件是两个架构的 Pod 均无权限错误、无重复事件、无丢失事件，且队列在恢复后清空。

### 真实对象存储

为 S3、R2 或 MinIO 兼容服务创建临时 bucket 和专用前缀，使用 HTTPS、最小权限凭据和独立测试租户。执行写入、冷读、Range 读取、压实、删除、备份、恢复和 `verify`。撤销或阻断一次上传和一次读取，确认服务返回可诊断错误且不会确认未持久化数据。通过条件是对象前缀没有越界、恢复后 Trace 和原文一致、删除回执可重试，记录请求次数、传输字节、对象字节和云端计价周期。

### 共享文件系统故障切换

在真实 NFS 或云文件系统上让两个节点使用同一 `-lease-file`，同时启动写入竞争。停止持有租约的节点，等待超过租约 TTL 后让候选节点接管，随后恢复旧节点并尝试写入。模拟短暂网络分区、重复批次和陈旧 epoch。通过条件是每个 epoch 只有一个写入者，旧 epoch 的提交被拒绝，接管后的 WAL 通过 `verify`，已知 Trace 只出现一次，并记录接管耗时、RPO、RTO 和文件系统挂载参数。

### 生产等价成本基线

按实际事件大小、服务比例、查询比例、归档读取、备份和副本因子配置至少 30 天等价负载。每天保存 `scripts/local_soak.py` 或生产采集器输出的 `workload_bytes`，按 `scripts/cost_baseline.py --aggregate` 汇总。将写入、查询、归档、网络、备份和副本字节分别对照云厂商账单和对象存储指标。通过条件是事件总数、错误率、查询延迟、重启恢复和账单记录可相互勾稽，任何费用估算都注明计价区域、折扣和税费假设。

本地重复样本可用 `scripts/local_cost_baseline.py` 自动执行和聚合。它适合放入目标主机的定时任务，输出文件应按日期保存并与账单周期对应。它不会模拟副本、备份或云端请求，缺少这些字段时会明确输出零值。

目标主机验收前可运行 `make platform-preflight ARCHIVE=/path/to/cairn-0.2.3-linux-arm64.tar.gz DATA_DIR=/var/lib/cairn REQUIRE_PLATFORM=linux-arm64`，或直接执行 `python3 scripts/platform_preflight.py ARCHIVE --data-dir DATA_DIR --require-platform linux-arm64`。预检只读采集操作系统、内核、机器架构、glibc、磁盘可用空间、归档路径、SHA-256、文件数量和可执行权限，可选地拒绝与当前主机不匹配的归档，不会启动服务、修改数据目录或发送网络请求。它不能替代后续写入、升级、恢复和故障切换验收。

## 目标架构

### 租户隔离

增加 `tenants`、`tenant_memberships` 和 `tenant_quotas` 表。每个租户拥有独立的项目设置、数据源、密钥、审计记录、告警规则和归档前缀。所有业务表增加不可为空的 `tenant_id`，并建立 `(tenant_id, id)` 与 `(tenant_id, name)` 索引。请求身份必须包含 `tenant_id`，查询、MCP、控制台和维护命令在进入业务层前固定租户条件。跨租户 ID、日志、Trace、原文和审计读取统一返回 404 或空结果，避免泄露存在性。

第一阶段迁移把现有单项目数据放入一个稳定的默认租户。迁移脚本必须在事务中写入租户、回填所有外键、重建唯一索引，然后用 `verify` 检查每一行都属于一个租户。旧二进制不能打开完成该迁移的目录。

### SSO

增加 OIDC 配置和受信任 issuer 列表。登录回调验证 issuer、audience、nonce、state、签名、过期时间和 email 或 subject 的唯一映射，再创建短期会话。角色来自租户成员关系，提供 owner、admin、operator、viewer 四种最小权限。保留本地管理员作为离线恢复入口，但要求显式启用并记录审计事件。所有 SSO 密钥、回调地址和 cookie 策略必须由配置文件或密钥管理系统提供，禁止写入目录或日志。

### 计费和配额

按租户和 UTC 月份记录接收字节、压缩后字节、活动存储字节、归档读取字节、查询次数、MCP 调用次数和保留天数。计量事件使用不可变的序号、时间、租户、指标名、数量和来源，重复事件通过唯一键去重。账单导出采用 CSV 和 JSON 两种格式，价格表版本随账单保存。限额在写入和查询前检查，达到软限额产生告警，达到硬限额返回明确的 429 或 403。

### 告警

第一阶段只做基于指标的规则，不在写入事务中执行网络请求。规则包含租户、指标、窗口、阈值、恢复阈值、冷却时间、严重级别和目的地。后台 evaluator 读取 Prometheus 指标快照，使用租户级去重键生成 firing、resolved 和 suppressed 事件。Webhook 使用签名、超时、指数退避和死信记录。规则变更、投递、失败和恢复都写入审计。

### 高可用和故障切换

将写入目录抽象成带租约的 writer。租约存储需要支持条件写入和过期时间，候选节点只有在取得租约后才能写 WAL。读取节点可以使用最近一次目录快照和归档前缀，写入切换必须先确认旧租约过期，再执行 WAL 镜像恢复和目录校验。每次提交包含节点 ID、epoch、批次序号和内容摘要，旧 epoch 的提交被拒绝。切换演练必须覆盖节点中止、网络分区、重复提交、陈旧租约和恢复后读写一致性。

## 实施顺序

1. 租户 schema、默认租户迁移、请求身份和全表隔离测试。
2. OIDC 登录、成员角色、离线恢复账号和审计。
3. 租户配额、不可变用量事件、账单导出和价格版本。
4. 指标规则、Webhook 投递、冷却和恢复事件。
5. writer 租约、epoch、WAL 恢复和自动切换演练。
6. 成本与兼容性矩阵，包括真实对象存储、浏览器、Kubernetes 和实体 ARM64。

## 验收门槛

- 100 个租户的并发读写测试中，任何跨租户查询、MCP、原文、审计和账单读取均为零。
- OIDC issuer、audience、nonce、state、过期和密钥轮换均有负面测试。恢复账号必须能在 SSO 不可用时完成审计登录。
- 用量账单可由原始不可变事件重放，并在重复投递、跨月和价格版本切换时保持同一结果。
- 告警在重复指标、服务恢复、Webhook 超时和租户冷却窗口下保持幂等，并能导出完整审计链。
- 故障切换在定义的 RPO、RTO 内完成。旧 epoch 不得写入，恢复后的目录通过完整 `verify` 和已知 Trace 查询。
- 成本基准至少运行 30 天等价负载，分别记录写入、查询、归档、网络、备份和副本费用。短期容器结果不能替代生产计价。
- Linux ARM64 必须在实体 ARM64 设备上完成启动、写入、查询、升级和恢复。Docker 模拟只能作为补充证据。
