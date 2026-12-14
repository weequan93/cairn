# Cairn(寻迹)

Cairn 是一个 AI 原生的开放可观测性平台:单二进制、低资源占用,日志以 Parquet + Zstd 存放在用户自己的 S3 兼容对象存储里,同时为人类(Web 控制台)和 AI Agent(MCP Server、SQL / HTTP API)提供一致的检索入口。

## 当前状态

- 处于**设计阶段**,还没有任何原型验证。
- 文档中的性能、内存、压缩比、成本、限速、刷盘间隔等数值都是**占位假设**,要在路线图的阶段 1 和 2 用真实日志实测后确定。
- 名字尚未核查商标、域名、GitHub 组织名与包名。

## 文档目录

章节编号为全文统一编号(1 到 11),拆成多个文件只为便于维护。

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

`python3 scripts/build_docs.py` 会把这些文档生成到 `site/docs/`,供官网和控制台演示里的链接使用。

## 阅读顺序

先读 01 了解要做什么,再读 02 和 03 了解核心设计;04 和 05 是落地所需的补充;06 里的问题评审和路线图决定从哪里开工。
