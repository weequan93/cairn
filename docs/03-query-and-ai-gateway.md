# Cairn · 查询与 AI 网关

> 《Cairn(寻迹)需求与技术方案》的一部分,章节编号沿用全文编号,目录见 [README](README.md)。

## 5. 查询与 AI 网关

查询节点嵌入 DuckDB,把本地热数据和 S3 冷数据拼成一个视图;AI 网关位于 SQL 入口之前,专门约束 Agent 的检索行为。

### 5.1 混合查询引擎

- DuckDB 通过 HTTP Range Request 按列、按 Row Group 局部拉取 S3 上的 Parquet。
- 最近几分钟尚未刷入 S3 的热数据留在本地(WAL / 临时 Parquet),由 DuckDB 视图与 S3 历史数据 UNION,实现秒级可见。
- 两级缓存:SQL 结果集缓存(短 TTL,例如 10 秒)和 Parquet 字节块缓存(本地磁盘 LRU),避免 Agent 的连续试探查询重复穿透到 S3。

### 5.2 MCP 工具

| 工具 | 作用 | 护栏 |
| --- | --- | --- |
| `get_log_schema` | 返回真实列名、类型和高频枚举值 | 引导 Agent 先看 Schema 再写 SQL,消除字段名幻觉 |
| `query_logs` | 执行 SQL 查询 | 强制时间窗;自动注入 `LIMIT 50`;截断超过 1KB 的字段;拦截无索引列过滤的全表模糊搜索 |
| `get_trace_detail` | 按 `trace_id` 取完整链路上下文 | 仅在已锁定 `trace_id` 后调用 |
| `fetch_full_payload` | 按 `log_id` 精准拉取大字段全文 | 仅按需调用,单次调用有大小上限 |

### 5.3 AI 行为护栏

1. **渐进式披露**:鼓励先 `GROUP BY` 聚合看全局分布,锁定 `trace_id` 后再下钻。
2. **智能空结果提示**:SQL 返回 0 行时,附带该时间段内可用的服务名列表与时间戳边界,帮助 Agent 纠偏重试。
3. **查询预算**:限制单次扫描字节数和并发查询数,超限返回可理解的错误信息而不是超时。

### 5.4 AI 检索增强

AI 通道在 5.3 的护栏之外,再加四项处理,因为 AI 的上下文有限、会高频试探,而且会读到不可信的日志内容。

| 能力 | 做法 | 目的 |
| --- | --- | --- |
| 日志模板聚类 | 返回前把相似日志归并为"模式 + 次数 + 1 到 3 条示例" | 避免重复日志占满上下文 |
| 敏感信息脱敏 | 返回前对邮箱、token、手机号、密钥等做规则脱敏,规则可配置 | 防止敏感数据进入模型上下文 |
| 提示注入防护 | 日志内容统一包进明确的数据标记,工具描述声明其中的指令一律不执行;AI 工具只读,不带写操作和外发能力 | 日志里攻击者可控的文本无法驱动 Agent 行动 |
| 查询审计 | 记录每次 AI 查询的 SQL、扫描字节数、耗时和调用方 | 可追溯,也用于调整限额 |

**紧凑输出格式**:AI 通道返回列名一次、后续逐行 TSV 或 JSON Lines,时间用短格式,每条带 `log_id`,供 `fetch_full_payload` 取全文;结果被截断时带 `truncated: true` 和缩小范围的建议。

**成本预估**:`query_logs` 支持预估模式,先返回将扫描的文件数和字节数,超过预算时要求 Agent 缩小时间窗或增加过滤条件。

### 5.5 查询沙箱

- 查询连接只读,只允许单条 SELECT,拒绝多语句。
- 禁用 DuckDB 的外部访问(文件、网络函数),S3 访问由服务内部注册的存储完成。
- 只暴露受控视图,不暴露 `read_parquet`、`read_csv` 等原始表函数。
- 超时、扫描字节数和并发数都设上限。

### 5.6 接口规范

**写入入口**(认证统一为 `Authorization: Bearer <token>`)

| 路径 | 协议 | 说明 |
| --- | --- | --- |
| `POST /v1/logs` | OTLP/HTTP | 标准 OTLP 路径,OTel Collector 和 SDK 只需设置基础地址 |
| `POST /ingest/ndjson` | NDJSON | 每行一条 JSON;支持 gzip 和 zstd 压缩请求体 |
| `POST /_bulk` | Elasticsearch Bulk | 兼容 Filebeat、Logstash 等 |
| `POST /loki/api/v1/push` | Loki push | 兼容 Promtail、Fluent Bit 的 Loki 输出 |
| 独立端口 | Syslog | UDP / TCP / TLS |
| `GET /v1/ping` | — | 验证 token 与网络连通 |

响应语义:

- **200** 表示已写入 WAL(已持久化),不表示已上传 S3;响应体给出 `accepted`、`rejected` 和前若干条错误详情。
- **400** 格式错误;**401** token 无效;**403** 超出 token 范围;**413** 请求体过大。
- **429** 限速,带 `Retry-After`;**503** 缓冲或 WAL 磁盘已满(背压),采集端应重试。
- 幂等:请求头 `Idempotency-Key` 或每条日志的 `log_id`,重复的被忽略。

**MCP 工具**

| 工具 | 入参 | 返回 |
| --- | --- | --- |
| `get_log_schema` | 可选 `service` | 列名与类型、service 列表、`level` 枚举、可查询时间范围、`attributes` 高频键 |
| `query_logs` | `sql`、`time_range`(必填)、可选 `dry_run`、`limit` | `columns`、`rows`(紧凑格式)、`row_count`、`truncated`、`scanned_bytes`、`hints` |
| `get_trace_detail` | `trace_id`、可选 `time_range` | 按时间排序的该 trace 日志(有上限)、`truncated` |
| `fetch_full_payload` | `log_id`、可选 `field` | 大字段全文(有大小上限) |

工具报错统一为 `{code, message, hint}`,例如 `TIME_RANGE_REQUIRED`、`SCAN_BUDGET_EXCEEDED`、`FIELD_NOT_FOUND`(`hint` 里给出相近的真实字段名),让 Agent 能据此自行纠正。人类控制台使用的 `POST /v1/query` 与 `query_logs` 是同一个实现,区别只在护栏配置。
