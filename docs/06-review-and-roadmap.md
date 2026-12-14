# Cairn · 问题评审与 MVP 路线图

> 《Cairn(寻迹)需求与技术方案》的一部分,章节编号沿用全文编号,目录见 [README](README.md)。

## 8. 问题评审

方案方向成立,但有 11 处需要修正或补充设计;前 5 项会改变架构,应在 MVP 开工前定下来。修正结论已写入第 2、4、5、6 节。

| # | 问题 | 影响 | 建议修正 |
| --- | --- | --- | --- |
| 1 | Parquet Bloom Filter 只支持整值等值判断,对 `LIKE '%timeout%'` 这类子串匹配无效 | 全文模糊检索无法剪枝,跨天查询要下载整列 `message` | 自建旁路索引:每个 Row Group 存 token 或 n-gram 的 Bloom,放进元数据目录,查询前先剪枝;Bloom Filter 本身只用于 `trace_id` 等整值列 |
| 2 | AI 网关只限制 SQL 形态,没有限制 DuckDB 的文件与网络函数 | Agent 或注入的 SQL 可调用 `read_csv`、`COPY`、`httpfs` 读写任意路径 | 查询连接只读;禁用外部访问(`enable_external_access=false`,自带 S3 凭证走内部注册);只暴露受控视图,不暴露原始表函数 |
| 3 | Compaction 与进行中的查询没有一致性设计 | 合并后删除旧文件,正在执行的查询会遇到文件消失 | 目录用事务做原子切换(新文件登记、旧文件标记),旧文件延迟删除;或直接采用 DuckLake / Iceberg 元数据 |
| 4 | 热数据可见性与 DuckDB 的进程模型冲突 | DuckDB 数据库文件同一时刻只允许一个进程读写,查询与写入分进程时热数据读不到 | 热数据以每 N 秒一个小 Parquet 文件落本地,查询读这些文件;写入与查询同进程时可共享内存表,但要确认并发行为 |
| 5 | `fetch_full_payload` 写成按字节偏移拉取大字段,Parquet 不支持读单个值而不读所在页 | 大字段按需读取在 Parquet 里要读整页,收益有限 | 大字段另存为压缩 blob 文件(NDJSON + Zstd,带偏移),主表只存引用与 `msg_preview` |
| 6 | 排序键 `(service, level, timestamp)` 与时间范围查询的取舍未评估 | `level` 排在 `timestamp` 之前会让文件内时间连续性变差,时间窗剪枝效果下降 | 分区已按小时,文件内改为 `(service, timestamp)` 排序,`level` 靠字典编码;用真实日志对比压缩率和查询时间后再定 |
| 7 | WAL 重放会重复上传 | 崩溃发生在上传成功与删除 WAL 之间时,重启后重复产生文件,日志被重复计数 | 文件名由 WAL 分段 ID 确定,上传幂等;目录登记在上传成功之后;日志 ID 的生成方案要先定 |
| 8 | 1GB 内存预算没有算账 | DuckDB 默认占用大部分内存;64MB 的写入批在编码时占用数倍内存 | 缓冲按未压缩大小计,首版从 16MB 到 32MB 起步;DuckDB 设置 `memory_limit`;实测峰值内存后再定数值 |
| 9 | `attributes` 的 JSON / Variant 类型生态不稳定 | 各引擎读取 Variant 的支持不一,过滤动态字段会很慢 | 首版存 JSON 字符串;把高频出现的键提升为独立列(shredding),过滤走独立列 |
| 10 | 单写入节点的本地磁盘损坏会丢 WAL 内的日志 | 持久性只到本地盘,不是对象存储 | 限制最大刷盘间隔(例如 60 秒);可选把 WAL 同步到第二块盘或另一节点;文档中写明这个边界 |
| 11 | 同类产品已存在(OpenObserve、Parseable、Quickwit、VictoriaLogs 等) | 只写"S3 + Parquet + DuckDB"没有差异化 | 差异点放在 AI 护栏层与 1 核 1GB 的部署体验上;立项前核实这些产品当前的 MCP 与 AI 支持程度 |

## 9. MVP 路线图与待决策项

```mermaid
flowchart TD
  P0["0 设计定案<br/>定下目录事务、热数据可见性、AI 查询沙箱方案"] -->|"关口:评审前 5 项都有书面结论"| P1
  P1["1 单机原型<br/>NDJSON / OTLP 写入 + WAL<br/>本地 Parquet,DuckDB 查询<br/>MCP 工具 + 截断、LIMIT、审计"] -->|"关口:Agent 凭 MCP 自主定位一次真实故障"| P2
  P2["2 对象存储<br/>S3 上传、SQLite 目录<br/>原子 Compaction、崩溃恢复"] -->|"关口:1 核 1GB 压测不 OOM,崩溃恢复不丢不重"| P3
  P3["3 接入工具<br/>采集 Agent 配置、解析器库<br/>ES / Loki 兼容、Syslog、SDK<br/>接入向导、历史导入"] -->|"关口:新用户 5 分钟内收到第一条日志"| P4
  P4["4 检索加速<br/>token / n-gram 旁路索引<br/>聚类、脱敏、两级缓存"] -->|"关口:跨天关键词检索达到实测定的延迟目标"| P5
  P5["5 人类控制台<br/>Web UI:直方图、JSON 树<br/>NL2SQL、Trace 联动"] -->|"关口:试用用户能用它完成日常排障"| DONE["首版完成"]
  style P1 fill:#e8f0fe,stroke:#1a73e8,stroke-width:2px
```

*MVP 路线图 · 6 个阶段,每阶段一个关口*

每个阶段用一个关口验收,过不了关口不进下一阶段。高亮的第 1 阶段最关键:它最先验证"AI 原生"这个卖点,不需要 S3 和 Web UI 就能做。

**待决策项**

- [ ] 实现语言:Rust 还是 Go(DuckDB 绑定、二进制体积、团队熟悉度)
- [ ] 元数据目录:自研 SQLite 方案,还是采用 DuckLake / Iceberg
- [ ] 日志 ID 的生成方案(用于 WAL 重放去重和 `fetch_full_payload`)
- [ ] 全文旁路索引采用 token 还是 n-gram
- [ ] 查询延迟与内存的首版目标数值(需在阶段 1 和 2 实测)
- [ ] 首版是否支持 Elasticsearch Bulk 协议
