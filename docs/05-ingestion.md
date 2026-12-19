# Cairn · 接入与采集

> 《Cairn(寻迹)需求与技术方案》的一部分,章节编号沿用全文编号,目录见 [README](README.md)。

## 7. 接入与采集方案

用户把日志送进平台有三条路:装一个采集 Agent、用标准协议或 SDK 直连、零代码转发(平台日志转发或文件上传)。所有路径最终进入同一个写入入口,不自造私有协议。

### 7.1 接入原则

- **开放协议优先**:支持 OTLP、HTTP NDJSON、Elasticsearch Bulk、Loki push 和 Syslog,用户已有的采集工具只改输出地址就能接入。
- **复用而不自研 Agent**:采集端使用 Vector、OTel Collector 或 Fluent Bit,我们提供预置配置和安装脚本,不维护自己的采集器。
- **5 分钟跑通**:每种场景都有"发一条测试日志"的验证步骤,控制台实时显示"已收到第一条日志"。
- **采集端不丢数据**:采集端本地缓冲加重试,服务端确认后才算送达,写入带幂等 ID。
- **统一鉴权**:项目级只写 token,可轮换,按服务或项目发放。

### 7.2 场景与接入方式

| 场景 | 用户 | 接入方式 | 我们提供 |
| --- | --- | --- | --- |
| 单机或 VPS,应用写日志文件 | 非技术、初级 | 一行脚本安装采集 Agent,监听日志目录 | 安装脚本、配置模板、systemd 服务 |
| Docker / Docker Compose | 初级、中级 | 采集容器读取容器 stdout,或使用 Docker logging driver | Compose 片段、配置示例 |
| Kubernetes | 技术 | DaemonSet 采集 Agent,自动附加 namespace 和 pod 元数据 | Helm chart |
| 应用代码内直接上报 | 开发者 | OTel SDK 导出 OTLP;或我们的轻量 SDK,一行初始化,异步批量发送 | OTel 配置示例、Python / Node.js / Go / Java 轻量 SDK |
| 已有日志栈迁移 | 技术 | 兼容 Elasticsearch Bulk 和 Loki push,Filebeat、Logstash、Fluent Bit、Promtail 只换 output | 迁移指南 |
| 云平台与托管平台 | 非技术、中级 | 使用平台自带的日志转发(log drain、订阅),指向我们的 HTTP 端点 | 各平台配置指南、转发函数模板 |
| 无服务器与边缘函数 | 开发者 | 直接 HTTP POST NDJSON,无 SDK 依赖 | curl 与各语言示例 |
| 网络设备、老系统 | 运维 | Syslog(UDP / TCP / TLS) | Syslog 监听端口与解析规则 |
| 历史日志一次性导入 | 非技术 | 控制台上传文件,或 CLI `upload`;已是 Parquet / NDJSON 的放入桶后由我们扫描登记 | 导入工具 |
| 浏览器与移动端 | 前端 | Web SDK 经 OTLP/HTTP 上报 | 受限的写入 key(限来源域名和速率) |

### 7.3 面向非技术用户的引导

- **添加数据源向导**:控制台选择场景(服务器、Docker、Kubernetes、云平台、文件上传),自动生成含 token 和地址的命令或配置,一键复制,页面实时显示是否收到数据。
- **交给 AI 助手完成**:提供一段接入说明,用户把它发给 Claude Code 等 AI 助手,助手按场景自动完成安装和配置,并用测试日志验证。这与产品的 AI 原生定位一致。
- **每个场景一页文档**:包含前置条件、步骤、验证方法和常见错误。

### 7.4 Driver 与 SDK 清单

| 类型 | 内容 | 优先级 |
| --- | --- | --- |
| 写入协议 | HTTP NDJSON、OTLP/HTTP | P0 |
| 采集 Agent 预置配置 | Vector 配置模板与安装脚本 | P0 |
| 兼容接口 | Elasticsearch Bulk、Loki push | P1 |
| Syslog 接收 | UDP、TCP、TLS | P1 |
| Kubernetes | Helm chart | P1 |
| 语言 SDK 与日志框架适配 | Python logging、Node.js(Pino / Winston)、Go slog、Java Logback | P1 |
| 历史导入工具 | 控制台上传与 CLI | P1 |
| 云平台转发模板 | 各平台日志转发配置与转发函数 | P2 |
| 浏览器 SDK | 受限写入 key | P2 |
| 读取侧 driver | Grafana 数据源插件;其余工具直接读 Parquet | P2 |

### 7.5 对写入服务的要求

- **统一入口**:NDJSON、OTLP、Elasticsearch Bulk、Loki push、Syslog 各自一个入口,内部归一为同一套 Schema。
- **字段规范化**:不同来源映射到 `timestamp`、`level`、`service`、`trace_id`、`message` 和 `attributes`;缺少时间戳时用接收时间;`level` 做统一映射;来源类型记入 `attributes`。
- **背压**:超过限速时返回 429 和 `Retry-After`,采集端据此重试。
- **多行日志**:堆栈等多行日志由采集端合并为一条,预置配置内包含常见语言的合并规则。
- **幂等 ID**:SDK 生成日志 ID;Agent 路径由服务端按批次 ID 和序号生成,支持 WAL 重放去重。
- **接入验证**:提供测试端点,控制台显示每个数据源的最近一次收到时间。
- **资源**:多协议监听在 1 核 1GB 下的内存开销要在阶段 2 一并压测。

### 7.6 用户自有格式的处理

原则是**先无损保存原文,再尽力解析**:原始日志永远保留在 `message`,解析出的字段是附加信息,解析失败也不丢数据。

| 格式类型 | 例子 | 处理方式 |
| --- | --- | --- |
| 已结构化 | JSON、NDJSON、OTLP、ES Bulk、Loki | 字段别名自动映射:`ts` / `time` / `@timestamp` 归为 `timestamp`;`severity` / `lvl` 归为 `level`;`msg` / `log` 归为 `message`;`app` / `service.name` 归为 `service`;`traceId` 归为 `trace_id`;其余进 `attributes` |
| 半结构化文本 | nginx 访问日志、Syslog、logfmt、log4j 模式 | 内置解析器库(预置 grok / 正则模板)+ 自动探测:采样前若干行识别格式,推荐解析器,用户确认后生效 |
| 自由文本 | 自写的 print 输出 | 只存 `message`,时间戳提取失败则用接收时间;靠日志模板聚类(5.4)帮助检索 |
| 用户自定义格式 | 公司内部的日志规范 | 控制台自定义解析规则:grok、正则、JSON path、字段映射,按数据源或 service 绑定 |

**AI 辅助生成解析规则**:用户选几行样本,AI 生成 grok 或正则,在样本上回测并展示解析结果,用户确认后才启用。这也是最轻的非技术用户上手方式。

**统一归一规则**

- **时间戳与时区**:识别常见时间格式;没有时区时按数据源配置的时区,默认 UTC;缺失时用接收时间并标记。
- **`level`**** 归一**:`warn` / `WARNING` / `W` 等映射到统一枚举;无法识别归为 UNKNOWN,原值保留在 `attributes.level_raw`。
- **解析失败**:不丢弃,原文照常入库,标记 `parse_error`;控制台按数据源显示解析失败比例。
- **解析位置**:默认在服务端解析,规则集中管理、采集端保持简单;采集端预解析为可选。服务端解析要限制规则复杂度,避免正则拖垮 1 核 1GB 的机器。
- **规则变更**:规则有版本,可在样本上预览;只影响之后写入的数据,历史数据因为保留了原文,可以在需要时重新解析(P2)。

### 7.7 当前范围与后续验收

- [x] 首版支持 HTTP NDJSON、OTLP/HTTP、OTLP/gRPC、Elasticsearch Bulk、Loki push、Syslog、Vector 配置和 CLI 文件导入。
- [x] 首版提供 Go、Python、Node.js、Java 和浏览器 SDK 示例,并保留原生 OTel 接入路径。
- [x] 首版提供 CloudWatch 与 Cloudflare 转发模板,实际云平台权限和出口行为需在目标账户验证。
- [ ] 浏览器端写入 key 的来源限制和防滥用策略仍需按实际部署流量确定。
