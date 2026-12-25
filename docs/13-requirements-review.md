# 0.2.3 需求与设计复核

2026 年 12 月 15 至 16 日，复核范围为原始需求 01 至 08 中的单项目、单写入节点首版。下面列出实现位置、复现方法和仍需外部验收的项目。代码与测试文件名相对源码仓库根目录。压缩包用户可在[运行与恢复](09-operations.md)、[接入手册](10-collectors.md)、[API 与 MCP](12-api.md)查看操作步骤。环境、样本、实测值与限制见[验收记录](11-evaluation.md)。多租户、SSO、计费、告警和多节点扩展的设计与验收门槛见[扩展平台路线](14-scale-and-platform-roadmap.md)。

## 本次修正

- 相同时区缺省值在不同协议下曾得到不同时间。现在按显式时区、解析规则、来源、UTC 的顺序解释事件时间。来源设置也可在令牌失效后重新接入。
- 短时间内到达的同来源、同分区小请求可以合写，保留各自的幂等键与回执。管理员可启用写入前脱敏及第二块磁盘上的 WAL 副本。
- 远端合并先上传再切换，失败后可重试。多行组归档支持逐组压实、按组读取和重建。删除确认会复查预估期间插入的匹配记录。
- 查询可组合服务和级别，提取并比较嵌套字段，也可以按时间聚合。即使客户端重复使用 ID 和时间戳，翻页、详情与原文仍能定位同一条记录。
- 分开人员与 AI 只读密钥。AI 查询及其审计中的敏感值按规则隐藏。解析器列表使用真实写入的失败率，支持查看失败样例和按历史版本重新解析导出。
- `scripts/investigate.py` 支持在已有服务中通过 AI 只读密钥排查一条指定 Trace。脚本只执行模型提交且与可见记录一致的读取。核对异常时区分查询预览和写入截短，按时间选择阶段时检查权限、事件完整性、时间并列与可见尝试序号。运行 `python3 scripts/test_investigate.py --retry-grid` 可用真实网关复核 36 种重试记录布局。运行 `python3 scripts/test_investigate.py` 验证离线规则，加 `--native` 可在临时服务中验证六次模型调用流程，加 `--native-all` 可在两种回复上限下分别验证 81 次排查，覆盖行内属性、属性预览、独立原文、长消息、写入截短与阶段无法判断等情况。
- 增加 19 种本地故障演练。长 Trace 保留首尾和最近的故障事件，字段提示可提供嵌套属性路径，受限密钥的查询会说明可见范围。新增演练同时检查原生函数提交的答案和可见证据。Python 和 Java 日志适配器支持单独读取异常类型与消息。用 `make incident-integrations` 与 `make native-integrations` 还可复测权限隔离、错误排序、Java 日志、结算文件导入、延迟重试中的重复 ID、含伪造工具调用的代理错误页、不同字节位置的 OTLP 解码异常、通过 OTLP、Loki 与 Bulk 接入的损坏文件导入故障及 MinIO 冷恢复。
- 读取日志属性时，模型可区分状态码、布尔标记、空值和真正的异常文本。字面点分键优先于同名嵌套路径。运行 `make native-fields` 可在两种回复上限下检查 11 种字段组合，每种分别验证短记录、行内属性只显示预览，以及属性单独存储的情况。另有 8 种采集器字段组合，涵盖损坏的 XML、gzip、ZIP、字段冲突和只有状态码的记录。见 `gateway.go`、`scripts/test_diagnostic_fields.py`。
- Pino、Winston 和 Go slog 写入的 `attributes.err.message` 与 `attributes.err` 可用于核对诊断。Winston 适配器会提取原生错误对象的消息、类型和堆栈。运行 `make native-sdks` 可复现投递日期无效、回调解码失败、URL 错误、解压失败、附件损坏，以及 Go 同时报告文件头和校验值无效的多行错误。见 `sdk/node/index.js`、`scripts/test_sdk_incidents.py` 和 `scripts/test_sdks.py`。
- `make incident-chains` 逐条核对同一请求中原始故障和恢复失败的证据。`make native-chains` 用独立对话分别定位两个阶段，覆盖队列写入与回滚、上游与缓存、延迟重试、跨服务导入与隔离，批次标识与时间均相同时受限密钥的读取，两个请求复用相同服务、时间和日志标识时的原文定位，以及发票 CSV 受损后重新下载超时。前后两次异常分别出现在行内和单独原文时，客户端核对记录身份后标注事件次序。两个阶段均有独立原文时，若查对事件但字段不存在，客户端核对指定的 Trace、事件顺序、日志标识和附加条件，再提示模型根据工具返回的候选项更换字段。失败的读取不计作异常证据。MCP 原文读取返回该条事件的服务及记录引用。评分时检查模型实际看到的字段，服务名、日志标识等元数据碰巧与异常同名不算证据。
- 按七页设计复核控制台，补充手机端布局、失败重试、空状态、一次性密钥提示及离线帮助。保留静态演示站，实际服务使用真实数据。

## 产品与技术方案

| 对应章节 | 实现与边界 | 复查入口 |
| --- | --- | --- |
| 01 §2.2 接入与格式 | HTTP NDJSON、文本、OTLP HTTP 与 gRPC、Bulk、Loki 和 Syslog 进入统一模型。动态属性以 JSON 字符串保存 | `ingest.go`、`compat.go`、`listeners.go`，`TestCompatibleIngest`、`TestNetworkProtocols` |
| 01 §2.3 单进程与资源 | Go 内嵌 DuckDB、SQLite、控制台和使用手册。查询、写入、回填及缓存分别设限 | `make check race`、`make mixed-load`、`make archive-load`、`make native-load`，`scripts/benchmark.py`、`scripts/test_benchmark.py` |
| 02 §4.1 至 4.3 数据布局 | 按服务和 UTC 事件小时分区，文件内按时间及日志 ID 排序。Zstd、可空新增列、目录统计与行组摘要支持新旧版本并读 | `store.go`、`catalog.go`、`schema.sql`，`TestMixedLegacyAndPromotedUserID` |
| 02 §4.4 至 4.6 归档一致性 | 后台合并小文件。时间重叠时以临时数据库排序。旧快照的读者退出且新目录已备份后才清理旧对象 | `rewrite_archive.go`、`merge_stream.go`、`parquet_groups.go`，`TestMergeBeforeUpload`、`TestCompactionSnapshotAndLookup` |
| 02 §4.5 及 03 §5.1 检索 | 对完整消息创建三字节片段 Bloom 摘要，另有日志、用户、Trace 的等值摘要。按列及行组选择范围，校验并缓存字节块 | `index.go`、`ranges.go`，`FuzzFoldIndex`、`TestVerifiedRangeCache`、`TestGroupedArchiveRoundTrip` |
| 02 §4.6 大字段 | 消息或属性超过 4 KiB 时，主表保留预览和引用。按偏移读取独立 Zstd 帧并验证摘要 | `payload.go`，`TestPackedPayloads`、`TestLegacyPayloadUpgrade`、`TestMinIO` |
| 02 §4.7 迟到和历史导入 | 服务留存和未来时间校验、原值标记、单独的迟到与回填名额。支持本地文件、标准输入及对象前缀导入 | `control.go`、`import.go`、`upload.go`，`TestInheritedTimezoneAndLevel`、`TestReadParquetImport` |
| 02 §4.8 留存和合规 | 完整 UTC 小时过期。按内容删除使用预估、确认、遮罩、后台重写、缓存和旧对象清理 | `retention.go`、`deletions.go`，`TestDeleteConfirmRacingArrival`、`TestDeleteWhileMergedUploadPending` |
| 02 §4.9 ID 和重放 | 生成 ID 由接收毫秒、96 位随机分段标识和批内序号组成。保留客户端 ID，每个组织最近 50,000 个客户端日志 ID 与请求指纹用于去重。MCP 在合并前取得的记录引用，在文件合并和重启后仍能定位原文 | `recent.go`、`batch.go`，`TestRecentMigrationAndExactBoundary`、`TestIdenticalTimeAndIDPagination` |
| 03 §5.2 至 5.4 AI 工具 | 四个只读 MCP 工具。真实字段、空结果提示、预估、样本聚类、原文按需读取、脱敏与审计 | `gateway.go`、`query.go`，`TestMCP`、`TestAuditAndNestedRedaction`、`TestSearchAuditAndPayloadMask`、`TestMCPPreviewedAttributeRows`、`TestMCPFieldSuggestions`、`TestMCPStructuredExceptionPayload`、`TestMCPReusedPayloadReferences`、`TestMCPReusedIDWithOneSidecar`、`TestMCPMixedFailureDetails`、`TestMCPSparseAttributeHint`、`TestMCPTruncatedTraceAndAggregateHints`、`TestMCPNestedAttributeSuggestions`、`TestMCPTracePreviewScopeAndBounds`、`TestMCPTracePreviewBuriedFailures`、`TestMCPTracePreviewLargeMessages`、`TestMCPMessagePayloadHint`、`TestMCPMissingGroupHint`、`scripts/agent_eval.py`、`scripts/local_ollama.py`、`scripts/test_agent_eval.py`、`scripts/incident_drills.py`、`scripts/test_incident_drills.py`、`scripts/test_native_integrations.py`、`scripts/test_incident_chains.py` |
| 03 §5.5 查询限制 | SQL 仅接受单条受限 SELECT，参数化查询。读取连接禁用外部访问并锁定配置。服务和时间范围在读取时生效 | `sql.go`、`sql_filter.go`、`sql_attributes.go`、`scope.go`，`TestGuardrails`、`TestScopeEveryReader`、`TestConsoleSQLRoundTrip`、`TestAttributeProjection`、`TestAttributeProjectionGuardrails`、`TestAttributeProjectionColdScope` |
| 01 §2.4 查询结果缓存 | 先校验读取范围和预算，再按调用方、可见范围、请求与目录版本隔离。仅缓存策略处理后不超过 128 KiB 的结果，最多 64 项、每项 10 秒。数据更新或删除后失效 | `gateway.go`、`query.go`、`search.go`，`TestAIGuardAndCache`、`TestContentDeletionRecovery` |
| 03 §5.6 与 04 §6.1 回执 | 成功回执前完成本地落盘和目录提交。网络中断后按原键重试。控制面与数据面凭证隔离 | `server.go`、`access.go`，`TestConcurrentSmallWrites`、`TestGroupCommitMirroredKeys`、`TestCrashBoundary` |
| 04 §6.2 至 6.4 可靠性和授权 | 第二块磁盘可选同步副本。读取范围、浏览器域名、限速、TLS、令牌轮换、字段限长与可选写入脱敏 | `mirror.go`、`keys.go`、`limits.go`，`TestMirrorRepairExactPendingObjects`、`TestScopedHumanAPIAndGateway`、`TestOversizeReceiptAndIngestMask` |
| 04 §6.5 运维 | 健康、就绪、Prometheus、结构化日志、优雅停机、快照、恢复、清单重建及校验 | `operations.go`、`backup.go`、`verify.go`、`rebuild.go`，`TestCollectorRetryMetrics`、`TestBackupRestore`、`TestRestartScratchCleanup`、`scripts/test_upgrade.py` |
| 04 §6.6 至 6.7 负载与成本 | 按用户配置的容量单价估算。真实回环访问日志与混合样本分开比较 | `scripts/compare_elasticsearch.py`、`scripts/compare_storage.py`，详见验收记录 |
| 05 §7.1 至 7.5 接入 | 12 个向导场景和独立指南，Vector、Compose、Helm、OTel、四种语言 SDK、浏览器端、云转发及 Grafana | `deploy/`、`sdk/`，`make quickstart sdks cloud vector grafana` |
| 05 §7.6 格式适配 | 别名、等级、时区、格式检测、内置规则、grok、正则、JSON 路径与映射。草稿、回测、启停、回退、重解析与本地模型建议 | `formats.go`、`parsers.go`、`reparse.go`，`TestParserLifecycle`、`TestLatestBacktestAndMaskedExamples`、`TestReparseHistoricalVersion`、`FuzzNormalizeAliases`、`FuzzTextParserPreservesMessage` |

## 控制台与设计

原型位于 `site/app/`，仅使用示例数据。真实控制台通过 `/console/` 提供，复用设计令牌、布局样式与七个导航入口。真实入口增加登录、权限、动态数据与写操作确认。七个页面路由共用内嵌 HTML 外壳和独立页面模块，字体、图标、CSS、脚本与手册均随程序提供。

静态演示、官网、公开文档和程序共用 `site/assets/fonts/` 下的本地字体。`scripts/check_docs.py` 检查页面、导航、资源和字体授权文件。静态原型的 11.8.7 验收清单由 `tests/browser/prototype.cjs` 独立验证。真实控制台也会在留存预估期间检查表单变化，修改后需重新预估，确认框会列明服务名称和保留期。

| 07 功能区 | 真实交互 | 08 对应实现 |
| --- | --- | --- |
| F1 概览 | 无来源时一键进入向导。接入后展示最近接收、24 小时曲线、错误、空间和成本 | `console/index.js`、`overview.go` |
| F2 数据源 | 分场景命令和帮助、来源时区、令牌只展示一次、每两秒检查首条日志、两分钟超时提示、来源状态和失败样例 | `console/sources.js`、`console/upload.js`、`sources.go` |
| F3 日志 | 时间段、关键词高亮、字段、级别和服务筛选、可点击直方图、分页、JSON 树、原文、Trace、本机 AI 排查命令、等价 SQL、保存视图和自然语言建议 | `console/logs.js`、`console/log-detail.js`、`console/views.js`、`search.go`，`TestSearchConsole`、`TestAssistantAccess` |
| F4 密钥 | 写入、人员只读与 AI 只读分组，范围、期限、限额、一次性复制、轮换宽限、吊销和使用记录。更新限额时核对原值与密钥状态 | `console/keys.js`、`keys.go`、`TestSessionAndKeys`、`TestKeyRateEdit` |
| F5 解析 | 1 至 20 行样本，识别、实时预览、最新 200 条可见记录回测、版本历史、重解析导出与失败样例 | `console/parsers.js`、`console/reparse.js`、`console/failure-samples.js` |
| F6 存储与留存 | 区分本地写入和远端测试失败，显示压缩比、30 天趋势、容量单价、磁盘与 WAL、默认及按服务留存。缩短政策前复核影响 | `console/storage.js`、`storage_api.go`、`TestStorageProbeErrors`、`TestLocalStorageProbe`、`TestRetentionPreview` |
| F7 合规与审计 | 预估、二次确认、即时隐藏、重写进度、完成凭证、审计筛选和 CSV。登记与隐藏在一次目录事务中完成 | `console/compliance.js`、`deletions.go`、`audit.go` |
| 10.5 至 10.6、11.2 和 11.5 至 11.7 | 管理员与只读账号、会话过期、CSRF、同源 CSP、危险操作确认、错误恢复、移动导航、亮暗主题与键盘操作 | `console.go`、`access.go`、`console/ui.js`、`tests/browser/console.cjs` |

## 原设计中的待决事项

| 原文位置 | 0.2.3 采用的方案 |
| --- | --- |
| 05 §7.7 协议与客户端 | 采用 Vector 模板与安装脚本。支持 NDJSON、OTLP 等写入协议，提供 Python、Node.js、Go、Java 框架适配，可按现有采集方式选择。[接入手册](10-collectors.md)列出各方式的限制 |
| 05 §7.7 云端与浏览器 | 提供 CloudWatch 和 Cloudflare 转发模板，已用事件样例验证。浏览器令牌限单个服务、1 至 10 个明确来源、每分钟最多 120 次请求。见 `TestOriginBoundKeys` 和 `TestKeyRateEdit` |
| 07 §10.8 部署与登录 | 单项目。控制台嵌入程序，使用本地管理员和可选只读账号，浏览器会话与数据令牌分离。见[运行与恢复](09-operations.md) |
| 07 §10.8 成本与删除 | 管理员填写每 GB 每月单价。仅估算存储费。登记删除后新查询立即隐藏相关记录，留存版本、备份和对象锁由部署方管理，物理清除时限需另行约定 |

## 实现取舍与验收边界

1. **持久性**。原方案的 16 至 32 MiB 为初始建议。实际采用较小的有界批次，确认前同步提交本地 WAL、Parquet 和目录。远端上传与元数据快照异步进行。第二块盘上的 WAL 副本只覆盖未释放的批次。请在目标环境另测整盘故障、恢复点与恢复时间。
2. **查询**。受限 SQL、预估和并发限额适用于在线排障。结果中的原文要按 ID 单独取回。长期离线分析可以使用授权的数据副本，需自行应用删除范围。日志内的指令始终作为数据处理，调用模型仍需遵守自身的工具权限约束。
3. **成本与资源**。一核与 1 GiB 的数值来自隔离容器。对象存储、采集器和本机模型单独运行。短期文件大小比例无法证明长期总成本为 ELK 的 1/10 至 1/20。还需要真实留存、请求、流量和副本费用。
4. **上线验收**。本机 MinIO、临时协议监听器、容器、转发事件样本与浏览器自动化覆盖了可重复执行的路径。AWS S3、R2、实际 Kubernetes 集群、各浏览器发行版本、人工五分钟接入与日常排障试用仍需在目标环境确认。物理删除时间受对象锁、旧版本和备份政策影响。
5. **历史首版范围**。本条记录原始需求复核时的单项目和本地账号边界。当前 0.2.3 已在扩展控制面中提供多租户、OIDC SSO、计费、配额、告警和共享 writer lease。真实多节点故障切换仍需按 `14-scale-and-platform-roadmap.md` 的外部清单验收。接入助手和规则建议可以离线使用，模型推理仅在显式配置本机服务时启用。
