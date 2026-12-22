# 11. 自助控制台技术设计

本章回答"第 10 章的需求怎么做"。分两部分:**11.1 到 11.7 是目标产品的设计**(控制台与控制面 API),**11.8 起是当前的静态原型**(`site/app/`)怎么实现,原型用示例数据,不连后端。

> 状态:控制台与控制面 API 已按本章首版范围实现。接口路径和字段以当前路由与测试为准,后续部署适配仍需评审。

## 11.1 总体方案

- **形态**:控制台是单二进制内嵌的静态前端,由同一个进程在 `/console` 下提供;后端控制面 API 在 `/api/v1`,与写入端点(`/v1/logs`、`/ingest/*`)分开。
- **前端技术**:无构建的原生 HTML、CSS、JS(与营销站一致),多页面加一个共享的应用外壳。理由:单二进制嵌入简单、没有前端构建链、体积小、首屏快。如果后续复杂度上升再评估引入框架,这个决定可逆。
- **数据流**:页面 → `fetch` → 控制面 API → 元数据目录(SQLite)/ 查询层(DuckDB)。日志检索走查询层,其余管理操作走元数据目录。
- **同一入口原则**:控制台的日志检索、AI 的 `query_logs` 共用同一个查询层和同一套护栏(强制时间窗、字段截断、只读),控制台只是多了"过滤器 → SQL"的生成。

```
浏览器 ── /console/*  静态页面
   │
   └── /api/v1/*  ──► 控制面 API ──► 元数据目录 (SQLite)
                           │
                           └──────► 查询层 (DuckDB, 只读沙箱) ──► 热数据 + S3
```

## 11.2 鉴权与会话

| 项目 | 设计 |
| --- | --- |
| 控制台登录 | API 层只认会话令牌,与登录方式解耦。当前提供本地恢复账号和 OIDC authorization-code 回调,会话中的租户与角色来自成员关系。反向代理鉴权仍需部署适配 |
| 会话 | `HttpOnly`、`SameSite=Lax`、`Secure` 的会话 cookie;空闲 30 分钟、绝对 12 小时过期 |
| CSRF | 所有写操作要求自定义请求头(如 `X-Cairn-CSRF`)与会话绑定的令牌;GET 不产生副作用 |
| 权限 | `owner`、`admin`、`operator`、`viewer` 四个角色按能力判断,控制台据此显示导航和按钮。能力表见 [SaaS 版需求](17-saas-requirements.md) |
| API key 与会话分离 | 写入 token、AI key 只用于数据面,**不能**调用控制面 API |
| 审计 | 所有控制面写操作记入审计:操作人、动作、对象、时间、来源 IP |

## 11.3 控制面 API(设计)

统一约定:JSON;时间用 RFC 3339 UTC;错误统一为 `{code, message, hint}`;列表用游标分页 `?cursor=&limit=`。

### 数据源与向导

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/sources` | 数据源列表,含最近收到时间、24h 写入量、解析失败比例、状态 |
| POST | `/sources` | 创建数据源(`name`、`scenario`、`service`、`env`),同时创建绑定的写入 token,响应里**仅此一次**返回 token 全文 |
| GET | `/sources/{id}/first-log` | 向导轮询:是否已收到第一条日志,返回 `received: bool`、`received_at`、样例一条 |
| DELETE | `/sources/{id}` | 删除数据源并吊销其 token(不删除已写入的日志) |

### 密钥

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/keys` | 列表:前缀、末 4 位、类型、范围、状态、最近使用 |
| POST | `/keys` | 创建;`type` 为 `write` 或 `ai_read`;`ai_read` 可带 `services[]`、`since`(最早可访问时间)、`rate_limit`、`expires_at` |
| POST | `/keys/{id}/rotate` | 轮换;返回新密钥全文一次,旧密钥进入 `grace_hours` 宽限期 |
| POST | `/keys/{id}/revoke` | 吊销,立即生效 |
| GET | `/keys/{id}/usage` | 最近 24h 调用量与来源 |

密钥格式:`cairn_w_<随机>` 与 `cairn_r_<随机>`,前缀区分类型便于泄露检测;服务端存哈希,不可找回。

### 日志检索

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| POST | `/logs/search` | 请求:`from`、`to`(必填)、`q`、`filters[]`、`limit`、`cursor`;响应:`rows[]`、`histogram[]`、`scanned_bytes`、`took_ms`、`sql`(等价 SQL)、`truncated` |
| GET | `/logs/{log_id}` | 单条详情(含原文) |
| GET | `/logs/{log_id}/payload` | 大字段全文 |
| GET | `/traces/{trace_id}` | 链路内日志,有上限 |

`filters[]` 为结构化条件(`{field, op, value}`),服务端把它们编译成参数化 SQL,**不接受前端拼好的 SQL**。返回的 `sql` 仅用于展示与复制。

### 解析规则

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| POST | `/parsers/detect` | 提交样本行,返回识别的格式与建议字段 |
| POST | `/parsers/preview` | 提交规则与样本,返回逐行解析结果与失败行 |
| POST | `/parsers/{id}/backtest` | 对最近一批日志试跑,返回成功率 |
| GET/POST/PUT | `/parsers`、`/parsers/{id}` | 规则 CRUD,带版本号;`POST /parsers/{id}/activate` 启用,`/rollback` 回退 |

### 存储、留存与用量

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/storage` | 连接信息(不含凭证)、WAL 积压、最近上传时间、磁盘占用 |
| POST | `/storage/test` | 测试连接,失败返回具体原因码(`ACCESS_DENIED`、`NO_SUCH_BUCKET`、`NETWORK`、`CLOCK_SKEW`) |
| GET | `/usage` | 原始大小、压缩大小、文件数、30 天趋势 |
| GET/PUT | `/retention` | 默认保留期与按 service 覆盖;`PUT` 带 `dry_run=true` 返回"将删除的分区数与大小" |

### 删除与审计

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| POST | `/deletions/estimate` | 提交谓词,返回命中文件数、大小、是否有索引可用 |
| POST | `/deletions` | 登记删除请求,立即在目录里生成"对查询隐藏"的谓词 |
| GET | `/deletions`、`/deletions/{id}` | 列表与进度:`registered → hidden → rewriting → completed` |
| GET | `/audit` | 过滤:`type`、`from`、`to`、`actor`;`format=csv` 导出 |

## 11.4 数据模型(元数据目录,SQLite)

```
sources(id, name, scenario, service, env, token_id, created_at, last_seen_at)
api_keys(id, type, name, prefix, last4, hash, scope_json, rate_limit,
         status, created_at, expires_at, rotated_from, grace_until, last_used_at)
parsers(id, name, kind, spec_json, bound_to, version, status, created_at)
retention(scope, days)                 -- scope 为 'default' 或 service 名
deletions(id, predicate_json, status, matched_files, matched_bytes,
          created_by, created_at, hidden_at, completed_at)
audit_log(id, ts, actor, action, object_type, object_id, detail_json, source_ip)
```

- `audit_log` 只追加;控制面不提供修改和删除接口。
- `deletions.predicate_json` 在查询层被编译成视图上的附加过滤条件,所以"登记即不可见"对人和 AI 同时生效。

## 11.5 关键流程

### 接入向导

1. 前端 `POST /sources`,拿到 `source` 与一次性 token。
2. 前端用模板把 token、地址、service 名填进命令,渲染到命令块。
3. 用户复制并运行,前端每 2 秒 `GET /sources/{id}/first-log`。
4. `received=true` → 展示样例日志与"成功"状态;120 秒无数据 → 展示排查清单(地址是否可达、token 是否正确、时钟是否偏差、防火墙)。
5. 离开页面时轮询必须停止,避免空转。

### 一次性密钥展示

创建或轮换成功后,前端把完整密钥只保存在**内存**里(不写 localStorage、不写 URL);弹窗关闭前要求勾选"我已保存"。刷新页面后无法再取回,只能轮换。

### 按内容删除

`estimate`(只读)→ 用户确认 → `POST /deletions`。登记即写入目录谓词,查询层立即过滤;后台任务重写文件;完成后清理缓存与残留 WAL,并写审计。控制台只展示状态,不参与重写。

## 11.6 安全设计要点

- 日志内容在控制台一律作为**文本**渲染(`textContent`),任何高亮都先转义再插入 `<mark>`;禁止把日志当 HTML。
- 严格的 CSP:`default-src 'self'`;上线前字体与脚本自托管,不依赖第三方 CDN。
- 复制到剪贴板的内容只来自受控模板,不拼接日志原文。
- 删除、吊销、缩短保留期这类操作在前端二次确认,**服务端仍独立校验**,不依赖前端确认。
- 速率限制:控制面 API 每会话限速,`/logs/search` 另有查询预算(沿用第 5 章的扫描量限额)。

## 11.7 错误与状态

| 场景 | 前端行为 |
| --- | --- |
| 401 | 跳转登录,保留当前路径 |
| 403 | 就地提示"没有权限",隐藏对应操作入口 |
| 422 / `FIELD_NOT_FOUND` | 在字段旁显示错误和 `hint` |
| 查询超预算 | 提示"扫描量过大",建议缩小时间范围,给出预估扫描量 |
| 网络失败 | toast 加"重试"按钮,保留用户已填内容 |
| 空数据 | 空状态说明加主操作按钮 |

---

# 11.8 静态原型(`site/app/`)

原型目的:在后端存在之前,验证信息架构、交互和文案;**不连任何后端,不产生真实副作用**。

## 11.8.1 范围与页面

| 页面 | 文件 | 对应需求 |
| --- | --- | --- |
| 概览 | `app/index.html` | F1 |
| 数据源与接入向导 | `app/sources.html` | F2 |
| 日志检索 | `app/logs.html` | F3 |
| 密钥管理 | `app/keys.html` | F4 |
| 解析规则 | `app/parsers.html` | F5 |
| 存储与留存 | `app/storage.html` | F6 |
| 合规与审计 | `app/compliance.html` | F7 |

## 11.8.2 文件结构

```
site/app/
├── index.html … compliance.html     7 个页面
└── (共享)
    site/assets/css/app.css          应用外壳与控制台专用组件,复用 tokens.css / styles.css
    site/assets/js/app-data.js       示例数据与"假后端"(内存状态 + localStorage 持久化)
    site/assets/js/app-shell.js      侧栏、顶栏、演示条、页面标记、快捷键
    site/assets/js/app-<page>.js     各页面逻辑
```

页面共用 `tokens.css`、`styles.css`、`main.js`(主题、toast、modal、复制),控制台专用样式放在 `app.css`,不改营销站样式。

## 11.8.3 应用外壳

- 桌面:左侧固定侧栏(7 个入口,当前页高亮)+ 顶栏(项目名、主题切换、帮助)+ 内容区。
- 手机:侧栏收成从左滑出的抽屉,由顶栏按钮打开;打开时锁定背景滚动,`Esc` 与点击遮罩关闭。
- 页面顶部固定细条:**"演示数据:这里的所有内容都是示例,操作不会产生真实影响"**,不可关闭。
- 快捷键:`/` 聚焦搜索(日志页),`Esc` 关闭弹窗与抽屉,`g` 后接 `l` 或 `k` 等导航快捷键为 P2,原型不做。

## 11.8.4 假后端 `app-data.js`

- 导出 `window.CairnDemo`,提供与 11.3 接口**同形状**的异步函数(返回 Promise,带 150 到 400ms 的人为延迟),这样以后换成真实 `fetch` 时页面代码几乎不用改。
- 数据使用固定种子生成,保证每次打开一致(与产品页的控制台演示同法)。
- 可变状态(新建的数据源、密钥、解析规则、删除请求、审计)存在 `localStorage` 的 `cairn-demo-state` 下,版本号变化时丢弃;提供"重置演示数据"按钮(在帮助菜单)。
- **完整密钥只在内存**:创建时生成随机的示例字符串(前缀 `cairn_demo_`,明显区别于真实格式),只在弹窗里显示一次,不写入 `localStorage`。示例密钥不具备任何真实效力,页面也明示这一点。
- 每个会修改状态的操作都自动向示例审计日志追加一条记录,使"合规与审计"页是活的。

## 11.8.5 各页面设计

**概览**:4 个指标卡(24h 写入量、数据源在线数、ERROR 数、存储用量与估算成本,用 `data-count` 动画)、写入量折线(内联 SVG)、数据源状态列表、最近审计 5 条;无数据源时显示引导卡。

**数据源与向导**:顶部"添加数据源"按钮打开向导弹窗(4 步:场景 → 配置 → 命令 → 等待)。第 4 步用模拟轮询:约 6 秒后"收到"一条示例日志;提供"模拟超时"开关用于演示 120 秒排查清单(演示时缩短为 10 秒)。列表支持状态标签与删除(二次确认)。

**日志检索**:复用并扩展产品页的 `explorer.js` 思路,增加时间范围选择、service 筛选、点击直方图选择区间、详情抽屉含 Trace 列表与等价 SQL;"保存视图"把搜索词、时间范围和筛选条件存在 `localStorage`(不含日志内容);"用自然语言提问"是**规则解析的演示**(识别时间、级别、service、关键词),先显示"我理解为…"再由用户确认应用,不是真正的 AI。

**密钥管理**:两个分组卡片(写入 token / AI 只读 key);创建弹窗含范围多选、速率、到期日;创建成功弹窗一次性展示密钥并要求勾选"我已保存";轮换与吊销走确认弹窗;列表显示前缀、末 4 位、最近使用。

**解析规则**:左侧样本输入,右侧实时预览表(成功行、失败行高亮);格式自动识别(JSON / logfmt / nginx 的简化识别);"根据样本生成正则"是演示:按第一行的 token 结构推断命名分组,并把末尾连续的普通词合并为 `message`,生成后仍要预览和回测;回测按钮显示成功率进度;启用前必须回测通过(演示规则:成功率 ≥ 95%)。

**存储与留存**:连接卡(桶、区域、前缀;凭证区明示"通过环境变量注入,不在此处保存");"测试连接"有成功与三种失败的演示;保留期编辑含"将删除 N 个分区、X GB"的预估与确认;用量卡与 30 天趋势图;WAL 积压状态。

**合规与审计**:两个标签页。删除请求:条件表单 → 预估 → 确认 → 请求列表,每条请求在演示中按时间自动推进状态(已登记 → 已对查询隐藏 → 重写中 → 已完成)。审计:表格加类型与时间筛选、CSV 导出(导出的是示例数据,前端生成)。

## 11.8.6 前端实现约定

- 所有用户或日志内容插入 DOM 一律经 `esc()` 转义,高亮先转义后加 `<mark>`(与 `explorer.js` 一致)。
- 弹窗复用 `Cairn.modal`,toast 复用 `Cairn.toast`;新增确认弹窗的辅助函数 `confirmDialog({title, body, confirmText, danger})` 返回 Promise。
- 每个页面有 `aria-current="page"` 的侧栏项、唯一的 `h1`、地标区域;表格用 `<th scope>`。
- 页面 JS 独立、无全局副作用,只依赖 `Cairn` 与 `CairnDemo`。
- 不使用任何第三方库;图表用内联 SVG,颜色取设计令牌。

## 11.8.7 验收清单(原型)

| 项目 | 标准 |
| --- | --- |
| 覆盖 | 7 个页面都能打开,侧栏互通,当前页高亮 |
| 诚实 | 每页都有"演示数据"条;无真实网络请求(控制台 Network 无外发) |
| 向导 | 4 步走通,复制命令有 toast,轮询能成功也能演示超时 |
| 密钥 | 创建 → 一次性展示 → 关闭后只剩前缀与末 4 位;轮换、吊销有确认 |
| 解析 | 样本粘贴后实时预览,失败行高亮,回测通过才可启用 |
| 留存 | 缩短保留期时显示影响预估并需确认 |
| 删除 | 提交后状态自动推进,审计页出现对应记录 |
| 响应式 | 375、820、1280 三个宽度无横向溢出;手机侧栏抽屉可用 |
| 主题 | 亮暗主题都可读 |
| 无障碍 | 键盘可完成主要流程;弹窗焦点归位 |

## 11.8.8 文档页

`scripts/build_docs.py` 无第三方依赖,把 `docs/*.md` 生成到 `site/docs/*.html`,使官网和控制台里的文档链接在只部署 `site/` 时也能打开。修改文档后重新运行即可:

```bash
python3 scripts/build_docs.py
```

构建脚本把架构和路线图中的 Mermaid flowchart TD 转为内嵌 SVG。无需联网，窄屏可横向滚动。脚本仅支持这两张图使用的语法。
