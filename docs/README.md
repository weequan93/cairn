# Cairn(寻迹)

Cairn 是一个 AI 原生的开放可观测性平台:单二进制、低资源占用,日志以 Parquet + Zstd 存放在用户自己的 S3 兼容对象存储里,同时为人类(Web 控制台)和 AI Agent(MCP Server、SQL / HTTP API)提供一致的检索入口。

## 开始使用

当前版本为 0.2.3。按[运行与恢复指南](09-operations.md)启动 `./cairn`，在 `http://127.0.0.1:4318/console/` 使用真实日志。默认本机账号为 `admin`，首次启动会在 `data/admin.password` 生成密码。官网的 `site/app/` 仍是独立静态演示。

| 手册 | 内容 |
| --- | --- |
| [运行与恢复](09-operations.md) | 本地启动、Docker、配置、TLS、对象存储、监控、备份、恢复和升级 |
| [日志接入](10-collectors.md) | 数据源、采集器、应用 SDK、导入、协议、云转发和 Grafana |
| [验收记录](11-evaluation.md) | 资源限制、故障恢复、浏览器、存储大小与 MCP 测试复现 |
| [API 与 MCP](12-api.md) | 身份验证、SQL 语法、工具调用、过滤、控制接口与错误处理 |
| [需求与设计复核](13-requirements-review.md) | 01 至 08 与代码、七个控制台页面、测试及外部验收项的对应关系 |
| [外部验收清单](16-external-validation-checklist.md) | 实体设备、集群、对象存储、故障切换、成本、SSO、告警和浏览器验收模板 |
| [SaaS 版需求](17-saas-requirements.md) | 多租户 SaaS 的角色、功能、验收与待决定事项(草案) |
| [SaaS 版技术设计](18-saas-technical-design.md) | 分阶段设计,以及阶段 1 租户隔离的问题与处理 |

单写入节点支持本地与 S3 兼容存储。上线前需要在目标环境验证容量、留存、删除、备份及恢复。成本比例与人工接入时间尚待独立验收。名称、域名、商标及包名可用性仍未核查。

## 需求和设计

01 至 08 保存最初方案与验收条件，其中的规划值和接口草案请对照以上手册与实测结果。

| 文件 | 章节 | 内容 |
| --- | --- | --- |
| [01-background-and-requirements.md](01-background-and-requirements.md) | 1、2 | 背景与目标、用户与场景、功能与非功能需求、优先级与阶段、验收指标 |
| [02-architecture-and-storage.md](02-architecture-and-storage.md) | 3、4 | 总体架构图、文件布局、Schema、元数据目录、Compaction、全文旁路索引、一致性、迟到数据、保留与删除、日志 ID |
| [03-query-and-ai-gateway.md](03-query-and-ai-gateway.md) | 5 | 混合查询引擎、MCP 工具、AI 护栏与检索增强、查询沙箱、接口规范 |
| [04-reliability-security-ops.md](04-reliability-security-ops.md) | 6 | 持久性、资源预算、边界、安全与鉴权、自身运维、容量与成本模型、测试与基准 |
| [05-ingestion.md](05-ingestion.md) | 7 | 接入原则、场景与方式、非技术用户引导、Driver 与 SDK、写入服务要求、用户自有格式处理 |
| [06-review-and-roadmap.md](06-review-and-roadmap.md) | 8、9 | 11 项问题评审、MVP 路线图与待决策项 |
| [07-console-requirements.md](07-console-requirements.md) | 10 | 自助控制台需求:接入向导、日志检索、密钥、解析规则、存储留存、合规与审计 |
| [08-console-technical-design.md](08-console-technical-design.md) | 11 | 控制面 API、数据模型、安全设计,以及 `site/app/` 静态原型的实现方案 |

## 生成网页版

在根目录运行 `make docs`，生成 `site/docs/` 完整文档和 `console/guide/` 离线手册并校验链接。重新构建二进制后，控制台“使用帮助”中会提供新版本。
