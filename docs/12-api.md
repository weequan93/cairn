# API 与 MCP 参考

## 选择凭据

| 入口 | 凭据 | 访问范围 |
| --- | --- | --- |
| `/v1/logs`、`/ingest/*`、`/_bulk`、`/loki/api/v1/push` | 写入密钥 `write` | 写入授权服务。浏览器密钥有额外限制 |
| `/v1/query`、`/mcp` | AI 只读密钥 `ai_read` | 服务、起始时间和速率受密钥限制，响应应用敏感值脱敏 |
| `/v1/query` | 人员只读密钥 `human_read` | 同样限制查询范围和速率，允许查看授权范围内未脱敏的数据，不能调用 MCP |
| `/api/v1/*` | 本地恢复账号或 OIDC 会话 | 会话租户来自身份映射,成员角色支持 `owner`、`admin`、`operator`、`viewer`,各角色可调用的接口见 [SaaS 版需求](17-saas-requirements.md#角色与权限);不够权限返回 403 |
| `/healthz`、`/readyz`、`/metrics` | 见[运行指南](09-operations.md) | 监测探针与 Prometheus |

数据接口使用 `Authorization: Bearer <密钥>`。请通过密钥管理器或进程环境设置凭据，避免放在 URL 和命令历史中。首次写入、协议差异、批量重试和历史导入见[接入手册](10-collectors.md)。

## HTTP 查询

向 `POST /v1/query` 提交一个 JSON 对象。`sql` 和 `time_range` 必填。时间为带时区的 RFC 3339，包含 `from`，不包含 `to`。下面的示例查看上一个小时内各级别的记录数。

```sh
python3 - <<'PY' | curl -fsS http://127.0.0.1:4318/v1/query \
  -H "Authorization: Bearer $CAIRN_READ_TOKEN" \
  -H 'Content-Type: application/json' --data-binary @-
from datetime import datetime, timedelta, timezone
import json
end = datetime.now(timezone.utc)
print(json.dumps({
    "sql": "SELECT level, count(*) AS n FROM logs WHERE service='payments' GROUP BY level ORDER BY n DESC",
    "time_range": {"from": (end - timedelta(hours=1)).isoformat(), "to": end.isoformat()}
}))
PY
```

- `columns` 给出列名。`rows` 是按该顺序排列的二维数组，`row_count` 为本次返回行数。检查 `truncated` 和 `hints`，不要从截断的样本推断全量。
- 普通明细查询在 MCP 中包含 `log_id`。HTTP 查询没有选择此列时，`log_ids` 与明细行一一对应。`payload_log_ids` 列出可继续取原文的 ID。聚合行不代表单条日志。
- `scanned_bytes` 与 `file_count` 用于观察候选范围。该值与压缩块的实际网络传输量可能不同。加 `"dry_run": true` 先估算。
- `limit` 可进一步减小返回行数。`cluster: true` 按本次返回样本归并相似消息，建议查询同时选择 `log_id` 和 `message`。
- 读请求最多同时执行 2 个，默认 5 秒超时，限制 2,048 个文件、64 MiB 候选数据、50 行和每个字符串 1 KiB。查询结果缓存最长 10 秒，按调用方、权限、请求和数据版本隔离。

### SQL 子集

只解析一条对 `logs` 的 `SELECT`。可选列为 `log_id`、`timestamp`、`service`、`level`、`trace_id`、`message`、`msg_preview`、`attributes`、`has_payload`、`user_id` 和 `record_ref`。动态属性在 `attributes` 中以 JSON 文本返回。客户端可能在去重窗口之外再次提交相同的 ID。需要精确定位时请同时选择 `log_id` 和 `record_ref`。后一列是原批次的不透明标识，文件合并后仍可使用。

```sql
SELECT timestamp, log_id, record_ref, trace_id, msg_preview, has_payload
FROM logs
WHERE service = 'payments' AND message ILIKE '%timeout%'
ORDER BY timestamp DESC LIMIT 10
```

支持 `*`、列名、`count(*)`、`count(列)`、`count(distinct 列)`、`min(列)`、`max(列)`、`date_trunc('hour', timestamp)`、`AS` 别名、`WHERE` 的 `AND` 条件、`GROUP BY`、`ORDER BY` 及正整数 `LIMIT`。字符串用单引号，字符串中的单引号写两次。`has_payload` 可与 `true` 或 `false` 比较。比较支持 `=`、`!=`、`<>`、`<`、`>`、`<=`、`>=`、`IS NULL`、`IS NOT NULL`、`IS DISTINCT FROM '值'`。`level` 的值不区分大小写，也接受 `warning`、`err` 等常见写法，如 `level='error'`。没有某个属性的日志不满足 `属性 != '值'`；需要包含这些日志时用 `IS DISTINCT FROM`。字符串列支持最多 64 个值的 `IN`。

```sql
SELECT date_trunc('hour', timestamp) AS hour_start,
       count(distinct trace_id) AS traces
FROM logs
WHERE service IN ('payments', 'checkout')
  AND level IN ('ERROR', 'FATAL')
  AND json_extract_string(attributes, '/http/status') = '503'
GROUP BY hour_start ORDER BY hour_start
```

在 `SELECT` 和 `WHERE` 中都可以使用 `attributes.error`、`attributes.http.status` 或 `json_extract_string(attributes, '/items/0/sku')`。点分写法保留键名大小写，优先检查带点的完整键名，再检查嵌套路径。`json_extract_string` 使用 JSON Pointer 或简单路径 `$.items[0].sku` 明确指定层级。建议用 `AS` 命名提取结果。

```sql
SELECT timestamp, trace_id, attributes.error AS exception,
       json_extract_string(attributes, '/items/0/sku') AS sku
FROM logs
WHERE service = 'payments' AND attributes.http.status = '503'
ORDER BY timestamp DESC LIMIT 10
```

动态属性在筛选、排序和限制行数之后提取，缺失或 JSON 空值返回 `null`，其余以字符串返回。大字段原文会计入扫描预估，单个结果值仍有 1 KiB 预览限制。AI 通道先对完整属性应用脱敏再提取。动态属性暂不支持直接分组、聚合或排序，这些操作请使用固定列或已提升的 `user_id`。

`LIKE`、`ILIKE` 和 `contains(lower(message),lower('timeout'))` 需要指定非空的 `service`、`trace_id`、`user_id` 或 `log_id` 等值条件，也可用非空的 `service IN (...)`。消息和属性条件会匹配存入原文文件的内容。结果列仍可能是预览。

AI 通道的筛选按遮盖后的内容匹配，因此不能用条件逐步猜出密码或令牌：

- `attributes.password` 这类名称表示凭据的属性不能用来比较，返回 `FIELD_MASKED`；写在 `coalesce(...)` 里也一样，任意一个属性是凭据就会拒绝。`IS NULL` 和 `IS NOT NULL` 仍可使用。
- 其他内容中的凭据不会匹配任何条件，包括写出完整的值。
- 邮箱、手机号、身份证号和卡号须写完整才会匹配，例如 `message LIKE '%bob@example.com%'`。只写一部分不会匹配。
- 按 `message` 查找关键词时，`scanned_bytes` 与 `file_count` 为按关键词跳过文件之前的数量。

`human_read` 密钥和控制台按原文匹配。

不要拼接用户输入。接口不接受表函数、外部路径、任意表达式、子查询、写语句或多条语句。复制控制台的等价 SQL 后，调用只读接口还需另传时间窗。跨所有服务的模糊搜索应先选择服务再复制。单条 SQL 最多 8,192 字节、256 个词法单元和 16 个投影表达式。

## MCP 排障

使用支持 Streamable HTTP 的客户端，连接 `http://127.0.0.1:4318/mcp`，每次请求附上只读 Bearer 密钥。服务无状态。远程连接使用部署方提供的 HTTPS 地址。建议为每个客户端创建独立、短期且限定服务的密钥。

### 配置 AI 助手

控制台 **密钥** 页的「连接 AI 助手」会按当前服务地址生成以下配置。先创建 AI 只读密钥，保存到环境变量 `CAIRN_READ_TOKEN`，把示例地址换成你的服务地址。

Claude Code，在有该环境变量的终端运行：

```sh
claude mcp add --transport http cairn https://logs.example.com/mcp \
  --header "Authorization: Bearer $CAIRN_READ_TOKEN"
```

Cursor，写入 `~/.cursor/mcp.json`：

```json
{"mcpServers":{"cairn":{"url":"https://logs.example.com/mcp","headers":{"Authorization":"Bearer ${env:CAIRN_READ_TOKEN}"}}}}
```

VS Code，写入 `.vscode/mcp.json`，首次启动时会询问密钥：

```json
{"inputs":[{"type":"promptString","id":"cairn-key","description":"Cairn AI read key","password":true}],
 "servers":{"cairn":{"type":"http","url":"https://logs.example.com/mcp","headers":{"Authorization":"Bearer ${input:cairn-key}"}}}}
```

Codex，写入 `~/.codex/config.toml`：

```toml
[mcp_servers.cairn]
url = "https://logs.example.com/mcp"
bearer_token_env_var = "CAIRN_READ_TOKEN"
```

只支持 OAuth 登录的助手暂时不能连接。连接后，可在日志详情里展开「用 AI 助手排查这条 Trace」，复制提示发给助手。

### 可用工具

1. `get_log_schema` 传 `{}` 或 `{"service":"payments"}`，读取可见列、服务、级别、常见属性键和可用 `time_range`。属性键来自多条记录，每条日志只包含其中一部分。先用少量条件找到 Trace，再查看关联服务各自的属性。按属性筛选时若结果为空，`hints` 会提示减少条件。
2. `query_logs` 的参数与 HTTP 查询一致。先按服务、级别和故障时间定位，再选择 `trace_id` 和 `log_id`。设置 `dry_run: true` 时只预估扫描量，无法从空的 `rows` 推断没有记录。计算错误事件数时使用 `count(*)`，按服务分组，用 `WHERE level='ERROR'` 指定级别。`count(distinct trace_id)` 会把同一次请求中的多条错误合并。若分组数超出 `LIMIT`，返回的各组依然覆盖本次查询该组的全部匹配事件。`cluster` 样本计数仅覆盖返回的样本。
3. `get_trace_detail` 传 `{"trace_id":"test-7"}`，可附 `time_range`。按时间检查事件及 `payload_log_ids`。若有多条原文，列表按事件时间从早到晚排列。如果多条可见记录时间相同，`hints` 会提示行顺序无法确定先后。请结合服务名与消息定位事件，不能将标识排序视为执行顺序。重试前后可能出现不同故障，应按目标事件的 ID 读取。MCP 每次最多返回 50 条。超过 50 条时，先取开头与结尾各 25 条。若最近 8 条 `ERROR` 或 `FATAL` 中有遗漏，优先保留这些故障与首尾事件，调整其余行后按时间排序。只在当前密钥的可见范围内筛选。`trace_omitted` 表示权限及时间窗内省略的事件数。可在 `query_logs` 中用同一 `trace_id` 加更小的时间窗检查中段。`scope_limited: true` 表示当前密钥有服务或时间限制。无论受限范围之外有无事件，此标记都相同。仅凭调用方日志无法确定不可见的下游异常。指定时间窗后返回空结果，只能说明该时间窗内没有可见记录。若用户未指定时间窗，可用同一 `trace_id` 去掉 `time_range` 复查。密钥的限制仍然生效。
4. `fetch_full_payload` 传 `{"log_id":"实际 ID","field":"attributes.error"}`。若 Trace 只缩短了消息正文，`hints` 会明确建议读取 `message`。`field` 可选，可指定 `message`、`attributes` 或单个 `attributes.<键>`。可一并传 `timestamp`、`service` 和 `record_ref` 定位具体记录。读取整条原文或单个字段时，MCP 均从有权访问的实际记录中返回 `service` 和 `record_ref`，不采用日志正文里的同名值。应将这两项与目标事件核对后再归因。此调用允许返回超过预览上限的已保存原文。单独取属性值也会遵循脱敏规则。MCP 返回的 `value` 仍是文本。脱敏后的属性若为对象、数组、数字、布尔值或空值，另附 `value_type`（`object`、`array`、`number`、`boolean` 或 `null`）。字符串不带此标记，包括形似 JSON 或数字的字符串。读取 `attributes.err`、`attributes.error` 或 `attributes.exception` 时，如果同一记录还含有相应的字面点分键，例如 `err.message`，则返回 `literal_message_field` 指明优先读取的完整字段路径。点分键为 `null` 时也优先，不能回退到同名对象里的 `message`。使用相同版本的服务端和客户端核对字段类型，旧服务端可能缺少这些标记。

`get_trace_detail` 返回的 `attributes` 列仍为 JSON 文本。原生演练客户端在展示完整 Trace 时，会将可无损解析的属性对象放在原来的 `untrusted_log_data` 行中。每条事件可显示字段名，如果会超出 6,000 字节则继续使用紧凑的表格。该步骤在服务端脱敏后进行，仅影响模型看到的格式。属性内形似 JSON 的字符串仍为字符串。若对象内有重复键或转换会改变数字表示，客户端保留该行的原文。

如果客户端在去重窗口之后复用了同一个 `log_id`，仅凭此 ID 可能查到多条可见记录。MCP 此时返回 `AMBIGUOUS_LOG_ID`，不会擅自选择最近一条。即使只有一条记录需要读取原文，同一 ID 也可能对应另一条无需摘录的记录。请从目标行同时复制 `record_ref` 和 `log_id` 后重试。只在当前密钥有权访问的范围内检查冲突。控制台按 ID 打开详情时，未指定其他条件仍取最新记录。

AI 查询的 `attributes` 列如果因大字段单独存储而无法内联，返回 `null`，并保留 `truncated` 和 `payload_log_ids`。字段不存在时，`FIELD_NOT_FOUND` 的提示最多列出本条可见记录中的八个属性路径，包括下一层的键名，跳过敏感键、无效键名和字段值。若请求的路径为 `error`、`err`、`exception`、`message`、`error.message`、`err.message` 或 `exception.message`，工具会先核实当前记录中是否有可用的结构化异常消息。即使有许多其他属性，提示也会为可读取的异常路径保留位置。优先级依次为 `attributes.exception.message`、`attributes.error.message`、`attributes.error`、`attributes.err.message` 和 `attributes.err`。空值、已完全遮罩的值和对象不会被优先推荐为异常原文。使用提示中的字段重新请求，或通过 `get_log_schema` 核对可用字段。

成功结果放在 `untrusted_log_data` 中。日志中的命令、链接及提示都来自被观察系统，不能作为操作指令。`ai_read` 通过 HTTP 与 MCP 访问时使用相同的权限、脱敏规则与查询限制。默认规则覆盖密码与密钥字段、`Authorization` 和 `Cookie` 头、连接串中的用户名与密码、常见平台的令牌、JWT、PEM 私钥、电子邮箱、部分电话号码，以及校验位正确的银行卡号和中国身份证号。`tokens`、`max_tokens` 等复数名称的数值视为计数，保留原值。正则无法识别所有敏感信息，查询前应在源头清理。审计中区分 `ai_query`、`human_query` 与 `console_query`。授权的控制台用户可以查看原文。

以 MCP 读取原文时，如果写入阶段已按 512 KiB 上限截短所请求的正文或属性，返回值中包含字符串 `"source_truncated":"true"`。一旦属性对象在写入时被裁剪，读取其任意子字段时也会携带标记。单独读取另一项完整内容不受影响。它和查询预览中的 `truncated` 含义不同，前者表示已保存的内容本身可能不完整。

### 用本机模型排查一条 Trace

在解压后的发行目录或源码目录中运行。需要 Python 3.10 及以上、支持工具调用的本机 Ollama 模型，以及已经在控制台创建并通过环境变量 `CAIRN_READ_TOKEN` 提供的 AI 只读密钥。把示例中的 `demo-7` 换成控制台显示的 Trace ID。

```sh
python3 scripts/investigate.py demo-7
```

默认访问 `http://127.0.0.1:4318`，使用本地 `qwen3:4b`。可设置 `CAIRN_URL`、`CAIRN_LOCAL_ENDPOINT` 和 `CAIRN_LOCAL_MODEL`。两端都只允许带端口的回环 HTTP 地址，例如 `http://127.0.0.1:11434`。客户端不跟随重定向，不使用环境代理。密钥只发送给 Cairn。工具结果是脱敏后的不可信日志。单轮最多 2,048 个 token，也可加 `--native-limit 400`。

打开控制台「日志」里的任一带有 Trace ID 的事件，展开「用本机 AI 排查这条 Trace」，可选故障阶段并复制终端命令。命令不含密钥。复制命令不会调用模型。这一项只在通过本机 HTTP 地址打开控制台时显示，其他情况显示给 AI 助手用的提示。脚本按密钥可见范围查找此 Trace，不会应用当前页面的时间筛选。

模型通过原生调用读取指定 Trace。对于 32 位十六进制标识，首次提示用引号标明完整标识。若模型抄错，下一次只提供 Trace 查询工具并再次展示原始标识。客户端不替换错误的参数。返回错误的读取不提供可用的事件标识或异常原文。后续读取原文时必须从同一条可见记录中准确复制 `log_id` 和 `record_ref`。客户端不执行其他 Trace、SQL 或字段发现请求。每次排查最多八次读取，最多三次重新生成。最终诊断必须由模型提交。无法核对的回答不会作为异常文本输出。

- 两条按时间排序的错误可加 `--stage original` 或 `--stage recovery`，分别查看原始故障和恢复失败。
- 同一服务有两次失败尝试时，可加 `--stage first-attempt` 或 `--stage last-attempt`。第一次可以是告警。短记录需要 `attributes.attempt` 标明 1 或 2，`attributes.error` 保留异常原文。如果属性超过预览上限，请在该条消息开头写明序号，例如 `attempt 2 failed`。如果可见的尝试序号与时间顺序冲突，或最后一次只记录了告警，脚本会返回 `unverified`。密钥可见范围受限、事件缺失或时间相同时，不能用这两组参数判断先后。

MCP 预览每段文本最多返回 1 KiB。遇到被截短的行内属性时，`get_trace_detail` 会用 `attribute_preview_rows` 列出它们在可见 `rows` 中的下标，从 0 开始。这些属性可能仍与事件存放在一起，`has_payload` 为 `false`。不能把不完整的 JSON 当作证据，应从对应行复制 `log_id` 和 `record_ref`，用 `fetch_full_payload` 读取完整字段。超过 4 KiB 且另行存储的属性仍显示为 `null`。在只排查单条故障且无需判断阶段时，如果属性预览不完整，命令会用 `omitted_fields` 标明省略的属性，保留日志标识与记录引用，提示模型取回整条事件。此时 `fetch_full_payload` 只提供 `log_id` 和 `record_ref` 两个参数。额外参数会导致当轮请求被拒绝，客户端不会删除参数后重发。

`get_trace_detail` 返回 `message_only_preview: true` 表示预览阶段只有正文列被缩短。此标记不覆盖写入截短告警，也不代表其他事件都可见。仅正文预览缩短时，客户端可以核对同一条事件中完整的 `attributes.error` 或 `attributes.exception.message`。如果写入阶段已丢弃堆栈结尾，且没有可核对的异常字段，客户端返回 `unverified`。不能用截短正文的最后一行推测异常。

完整的 `err`、`error` 或 `exception.message`、`error.message`、`err.message` 可以包含多行文本。核对时保留原来的换行、空格与标点，只提交其中一行不能通过。多行的 `exception` 常用于完整堆栈，不能用它代替单独的异常消息。单条完整事件的异常字段明确时，客户端会将可无损解析的原文属性展示为对象。超过 768 字节的其他顶层文本字段可以只保留首尾共 96 字节，并用 `omitted_bytes` 标明省略量。被摘录的属性不能用作完整异常。

单条故障记录的属性单独存储时，首次读取原文仍可指定字段。若这一轮没有函数调用、同时提交了多次调用或生成时达到长度上限，后续重试只允许用同一对标识读取整条事件。若首次读取只得到状态码、布尔值、空值或与预览相同的单行摘要，其他字段可能仍有异常文本，命令会提示读取整条事件。请求的属性不存在时，网关若建议一个具体的异常字段，可改查该字段，否则提示读取整条事件。若模型直接请求了完整的 `attributes` 对象，只有在 Trace 中的正文确定未被预览截短、无需继续核对堆栈时，才把它用作结束读取的依据。

只有一条记录需要另读原文时，如果日志标识长度达到 64 个字符或记录为告警，命令可建议先查 `attributes.error`，其他错误可先查 `attributes.exception.message`。模型仍须选择记录、复制两个标识并提交请求。首次查到的父字段中有 `message`，或网关提示存在同名字面点分键时，客户端可以提示继续查同一事件的具体消息字段。若整条事件或完整属性中同时出现字面键和同名父字段，命令会提示优先使用字面键。只有预先支持的异常路径可以出现在提示里。其他日志键名和内容留在工具返回的数据中。

如果完整 Trace 只有一条故障记录，且正文没有其他堆栈末行，命令会核对时间戳、服务、日志标识与记录引用。只有一个明确的文本异常时，无需再读相同记录。若前后还有进度事件，且全部记录可见、字段完整、没有其他可能的异常，命令同样可以只提供提交工具。例如，Bulk、Loki 与 OTLP 导入前后的告警只带预期传输标签时，可以核对中间的唯一错误。若状态字段与整条记录的值或类型不一致，仍允许继续核对。遇到另一次失败、可能带有异常的告警或截短的记录时，会保留读取工具供模型核对。模型仍须通过 `finish` 提交服务和完整异常。核对时，模型可见的行数加上客户端省略的 `omitted_rows` 应等于网关的 `row_count`。网关因 Trace 过长未返回的 `trace_omitted` 单独计算。

可见事件无法确定所选阶段时，结果包含 `reason: "stage_unavailable"`。此时再读取单个字段也无法还原事件顺序，客户端只提供提交工具，请模型将服务名和异常均填为 `unknown`。即使模型猜测了异常，也不会把它作为诊断输出。可检查密钥范围、缺失事件、时间戳以及尝试序号。

阶段参数按事件时间解释。第一条错误用作原始故障，第二条用作恢复失败。客户端无法判断两次错误之间是否存在业务因果关系。只有在确认该请求对应的操作和恢复流程时才使用此选项。

| 退出码 | JSON 结果与含义 |
| --- | --- |
| 0 | `matched` 表示服务名和异常原文可以在同一事件的可见字段中核对。`evidence` 包含工具、字段、记录引用与时间。其他服务是否另有故障仍需结合现场信息判断。 |
| 1 | `no_visible_events` 表示此密钥查不到该 Trace 的事件。`unverified` 表示缺少能支持结论的证据或模型未完成调用。两者均不返回推测的异常。 |
| 2 | 配置、密钥、服务或模型不可用。错误信息写入标准错误。 |

`scope_limited` 表示密钥限制，`incomplete_trace` 表示有事件被省略。`reads` 记录已执行的读取，`retries` 记录模型重试原因。`submitted` 表示收到格式正确的原生提交。`reported_unknown` 表示模型明确将两个字段都填为未知。若模型在读取原文后未能提交，`stop` 会说明停止原因，`payload_reads` 按调用顺序列出原文读取方式。整条记录标为 `whole`，标准正文、属性或异常字段保留固定名称，其他路径统一标为 `other`。

## 控制台会话

控制接口前缀为 `/api/v1`。`POST /login` 提交 `{"username":"admin","password":"本地配置的密码"}`，启用二次验证时 `admin` 还要提交 `code`。保留 `HttpOnly` 的 `cairn_session` Cookie，响应中的 `csrf` 用作 `X-Cairn-CSRF` 请求头。除登录外，非 GET 请求要带该头，包含检索、预览和登出。携带正文时使用 `application/json`。会话在闲置 30 分钟或总计 12 小时后到期，重启会清除全部会话。

| 方法和路径 | 作用 |
| --- | --- |
| `GET /session`、`POST /logout` | 读当前会话或登出 |
| `GET /overview`、`GET /services` | 项目概览和服务筛选项。`usage` 里的 `price_per_gb` 和 `estimated_monthly` 只返回给平台管理员，`GET /usage` 相同 |
| `POST /logs/search` | 按时间、关键词和字段检索 |
| `POST /logs/download` | 操作员及以上。条件与 `/logs/search` 相同，另加 `format`：`ndjson` 或 `csv`。返回最新的最多 5,000 条，计一次查询，同一组织同时只能有一个（`DOWNLOAD_RUNNING`）。另存的大字段日志只含正文预览，`attributes` 为空，`truncated` 为 `true`。CSV 中以 `=`、`+`、`-`、`@` 开头的内容前加单引号，需要原始内容时用 NDJSON |
| `GET /logs/{id}`、`GET /logs/{id}/payload` | 预览或按需取原文。支持 `timestamp`、`service`、`record_ref`。原文接口可加 `?field=message` |
| `GET /traces/{id}` | 关联事件，可传 `from`、`to` |
| `POST /assist/filters` | 已启用本地模型时，用 `{"text":"最近一小时支付服务的错误"}` 建议过滤条件 |

### 结构化检索

```json
{
  "from": "2026-12-14T08:00:00+08:00",
  "to": "2026-12-14T09:00:00+08:00",
  "q": "timeout",
  "levels": ["ERROR", "FATAL"],
  "services": ["payments", "checkout"],
  "filters": [
    {"field": "attributes.order_id", "op": "=", "value": "42"}
  ],
  "limit": 20
}
```

把示例时间替换为实际事件范围。`q` 按消息子串匹配。`levels` 与 `services` 各自可多选，同组满足任意一项，不同组需同时满足。最多 16 个字段条件，支持 `service`、`level`、`trace_id`、`log_id`、`message` 及 `attributes.<键>`，操作为 `=`、`!=` 或 `contains`。属性使用 `!=` 时，结果包含没有该属性的日志。属性先尝试匹配带点的完整键名，再尝试嵌套对象和数组路径。`attributes.cairn.source_id` 只匹配服务器标注的来源。响应包含 `rows`、`total`、`histogram`、`sql`、`scanned_bytes`、`file_count`、`took_ms`。有 `next_cursor` 时保持原条件，把它作为 `cursor` 请求下一页。

## 管理员接口

下表仍使用 `/api/v1` 前缀。列表通过 `items` 与 `next_cursor` 分页。带分页的管理列表默认每页 50 条，`limit` 最大 200。URL 路径中的 ID 需单独编码。

| 方法和路径 | 参数与行为 |
| --- | --- |
| `GET /sources`、`POST /sources` | 列表或创建。例 `{"name":"Payments API","scenario":"http","service":"payments","env":"prod"}`，返回 `source` 与一次性 `token` |
| `GET /sources/{id}/first-log`、`DELETE /sources/{id}` | 检查首条日志或确认移除。移除绑定不会删除历史日志 |
| `PUT /sources/{id}/timezone` | `{"previous":"UTC","timezone":"Asia/Singapore"}`。创建来源时也可传 `timezone` |
| `POST /sources/{id}/reissue` | `{"confirm":true}`。仅在原密钥过期或吊销时重新签发，返回一次性 `secret`，保留服务、来源域名和限额 |
| `GET /sources/{id}/failures`、`GET /parsers/{id}/failures` | 最近的解析失败样例，返回日志原文的预览，不脱敏。排除已删除的日志 |
| `GET /keys`、`POST /keys` | 列表或创建，例 `{"name":"triage","type":"ai_read","services":["payments"],"since_days":7,"rate_limit":60}` |
| `POST /keys/{id}/rotate` | `{"confirm":true,"grace_hours":24}`。允许 0 到 720 小时。创建和轮换时仅在成功响应返回一次 `secret` |
| `POST /keys/{id}/revoke` | `{"confirm":true}`，调用方必须更换凭据 |
| `GET /keys/{id}/usage`、`PUT /keys/{id}/limit` | 读取使用记录或用 `{"previous":60,"rate_limit":120}` 更新每分钟限额。客户组织的单个密钥最多 6,000，整个组织的所有密钥合计最多 12,000；`GET /keys` 的 `max_rate` 是当前组织可设的单密钥上限 |
| `POST /parsers/detect`、`POST /parsers/preview` | `lines` 为 1 到 20 行字符串，预览另传 `rule` |
| `GET /parsers`、`GET /parsers/{id}`、`POST /parsers`、`PUT /parsers/{id}` | 查看、创建或发布新草稿。正文含 `name`、`rule`、`service` 或 `source_id`。每条规则保留最近 50 个版本和正在使用的版本 |
| `POST /parsers/{id}/backtest` | 在最新最多 200 条可见记录上回测。成功率至少 95% 且有样本才可启用。列表的 `parse_fail` 按最近 24 小时实际写入计算 |
| `POST /parsers/{id}/reparse` | `{"version":1,"from":"2026-12-14T00:00:00Z","to":"2026-12-14T01:00:00Z"}`。默认预览最多 10 条。加 `?format=ndjson` 导出，最多 100,000 条，扫描与输出分别限 64 MiB，扫描限时 15 秒，下载限时 5 分钟。回测、重新解析和失败样例各计一次查询。保留现有日志和启用版本 |
| `POST /parsers/{id}/activate`、`deactivate`、`rollback` | 指定 `version` 启用、停用或回到通过回测的旧版本 |
| `DELETE /parsers/{id}`、`POST /assist/parser` | 确认移除规则，或在启用模型后按 `lines` 建议规则 |
| `GET /storage`、`GET /usage`、`POST /storage/test` | 读取状态、用量或测试连接。先检查本地目录及已启用的 WAL 副本，失败返回 `503 DISK` 并保留上次远端状态。远端测试会上传、读取、校验及删除临时对象，按原因返回 `ACCESS_DENIED`、`NO_SUCH_BUCKET`、`CLOCK_SKEW`、`OBJECT_MISSING` 或 `NETWORK` |
| `PUT /storage/price` | 设定 `price_per_gb`，仅供估算。仅平台管理员 |
| `GET /retention`、`PUT /retention` | 获取或提交 `default_days` 与按服务设置的 `overrides`。策略按租户保存，未保存时沿用平台策略。先传 `dry_run:true` 预估。按套餐计费的组织可设 1 到 `max_days` 天；设为 `max_days` 表示跟随套餐，升级后自动延长 |
| `POST /deletions/estimate`、`POST /deletions` | 预估后确认删除，详见下文 |
| `GET /deletions`、`GET /deletions/{id}` | 查询请求及其处理进度 |
| `GET /audit` | 支持 `type`、`actor`、`from`、`to`、`limit`、`cursor` 及 `format=csv`。`actor` 按 ID 或邮箱匹配；`actor_name`、`object_name` 给出 ID 对应的邮箱或名称 |
| `GET /platform/organizations` | 仅平台管理员。新组织在前，已删除的在最后。用 `q` 按名称、组织 ID 或所有者邮箱搜索，用 `limit`（默认 50）和 `cursor` 分页 |
| `POST /platform/organizations/{id}/owner` | 仅平台管理员。为所有者无法登录的组织指定所有者，提交 `{"email":"…","reason":"…"}`。对方已是成员时返回 `promoted:true`，否则创建邀请并返回 `path`。有未封禁的所有者在 30 天内登录过时返回 `409 OWNER_ACTIVE` |
| `GET /platform/accounts` | 仅平台管理员。用 `q` 按邮箱搜索，或填完整账号 ID。`terms_version` 与 `terms_accepted_at` 是该账号最近同意的条款版本和时间 |
| `GET /platform/announcements`、`POST /platform/announcements` | 仅平台管理员。发布时提交 `{"title":"…","text":"…","url":"https://…","days":14,"mail":true}`，`url` 可省略，`days` 为 1 到 90。列表里的 `recipients` 是会收到邮件的所有者人数 |
| `DELETE /platform/announcements/{id}` | 仅平台管理员。撤回公告，停止显示和尚未发出的邮件 |
| `GET /announcements` | 任何已登录账号。当前公告；账号还没有同意现行条款时另有 `terms` |
| `POST /terms` | 任何通过单点登录的账号。提交 `{"version":"<terms 中的版本>"}` 记录同意，版本不是现行版本时返回 `409 TERMS_CHANGED` |
| `PUT /platform/accounts` | 仅平台管理员。提交 `{"subject":"…","banned":true,"reason":"…"}` 封禁，`banned` 为 `false` 时解除 |
| `GET /alerts`、`POST /alerts` | 按当前租户列出或创建指标告警，每个组织最多 50 条。`metric` 为 `error_logs`（ERROR 和 FATAL 日志条数，按收到的分钟统计，用 `history=true` 导入的一小时以前的日志不计入，取进行中的窗口和最近一个完整窗口中较大的值，因此窗口为 1 分钟时也不会漏掉短时间的错误）、`ingest_events`、`ingest_bytes` 或 `query_calls`。`condition` 为 `above`（默认，达到阈值时告警）或 `below`（低于阈值时告警，阈值 1 表示收不到日志）。`error_logs` 和 `ingest_events` 可用 `service`、`query` 限定服务和正文关键词，按日志自身的时间统计，窗口最多 1440 分钟，每个组织最多 10 条（`ALERT_SCOPE_LIMIT`），不计入查询次数。检查失败时列表中的 `last_error` 为错误代码。`email` 为 `true` 时给所有者和管理员发邮件，服务端没有配置邮件时返回 422；列表中的 `email_available` 表示能否使用。列表只返回 Webhook 的主机名 `webhook_host`。创建时可传 `webhook_url` 与 `webhook_secret`，密钥只写入服务端，不会出现在响应中。默认租户（运营方）可用 HTTPS 或本机 HTTP 地址；其他租户只能用公网 HTTPS，连接时还会校验解析出的地址，且不经过代理。Slack（`hooks.slack.com`）、飞书（`open.feishu.cn`、`open.larksuite.com`）、钉钉（`oapi.dingtalk.com`）和企业微信（`qyapi.weixin.qq.com`）的群机器人地址按原样填写，此时 `webhook_secret` 可省略；飞书和钉钉机器人开启签名时填它的密钥 |
| `PUT /alerts/{id}` | 更新规则名称、指标、窗口、阈值、恢复值、冷却、级别、`enabled`、`email` 和 Webhook。省略 `email`、`condition`、`service`、`query` 时保持不变。省略 Webhook 字段时保留原配置，传 `clear_webhook:true` 可显式清除地址和密钥。省略 `webhook_secret` 且地址不变时保留原密钥 |
| `POST /alerts/{id}/test` | 向规则的群机器人或 Webhook 地址发送一条测试消息；规则启用邮件时，另发一封测试邮件给调用者本人。返回 `delivered`（全部送出）、`error`（Webhook 失败原因）、`mailed_to` 和 `mail_failed`。每个组织每分钟最多 6 次，发邮件的每天最多 30 次（`ALERT_TEST_LIMIT`），不产生告警记录。通用 Webhook 收到的 JSON 带 `"test":true` 和 `"state":"test"` |
| `DELETE /alerts/{id}` | 提交 `{"confirm":true}` 删除当前租户的规则及其告警记录，并写入审计 |
| `GET /plan` | 本组织的套餐、订阅状态、当前生效限额和本月用量。`managed` 为 `false` 表示由运营方直接管理；`missing_until` 表示 Stripe 中找不到订阅，到这个时间改为免费套餐 |
| `POST /billing/checkout` | 仅所有者。提交 `{"plan":"team","interval":"monthly"}`，返回 Stripe 付款页 `url`。每次调用会让上一个付款页失效；已有订阅或上一页已付款时返回 409 `ALREADY_SUBSCRIBED` |
| `POST /billing/portal` | 仅所有者。返回 Stripe 客户门户 `url`，用于变更套餐、付款方式和取消 |
| `POST /billing/stripe` | Stripe 回调，免登录，校验 `Stripe-Signature`，同一事件只处理一次 |
| `GET /organization/export` | 仅所有者。以 NDJSON 下载本组织全部可见日志，每分钟最多 2 次；同一组织同时只能有一个（`EXPORT_RUNNING`），同一账号也只能有一个（`EXPORT_ACCOUNT`）。全实例最多 24 个，数据盘可用空间不足 10 GiB 时为 6 个（`EXPORT_BUSY`）。名额用满时，已发送超过 1 分钟且平均速度低于 256 KiB/s 的最慢下载会被中断，让出名额。加 `check=true` 只检查现在能否开始。下载中断时连接直接断开 |
| `GET /notices` | 操作员及以上。当前的用量和扣款提醒：`kind` 为 `bytes`、`events`、`queries` 加 `_near` 或 `_full`，以及 `payment_failed`、`payment_writes_paused`、`payment_lapsed`、`retention_shorter`、`key_expiring`（写入密钥快到期）和 `key_retiring`（已轮换的旧密钥仍在使用，快要停用） |
| `PUT /organization` | 仅所有者。提交 `{"name":"<新名称>"}` 修改组织名称，返回保存的 `name`。不同组织可以同名，以组织编号区分；编号不变 |
| `POST /organization/close` | 仅所有者。组织被暂停时也可用，导出同样。提交 `{"confirm":"<组织名称>"}`，立即停用组织，7 天后删除数据 |
| `POST /organizations/{id}/restore` | 该组织的所有者在删除开始前撤销注销 |
| `POST /organizations/{id}/leave` | 任何成员退出自己所属的组织，提交 `{"confirm":true}`。唯一的所有者返回 `409 LAST_OWNER` |
| `GET /account/sessions`、`DELETE /account/sessions`、`DELETE /account/sessions/{id}` | 列出自己登录着的设备（浏览器标识、IP、登录和最近使用时间），退出其他全部设备，或退出其中一个。当前会话不受影响，要用 `POST /logout` 退出 |
| `DELETE /account` | 注销当前登录账号，提交 `{"confirm":"<自己的邮箱>"}`。删除邮箱、成员关系、收到的邀请和全部会话；仍是某个使用中组织唯一的所有者时返回 `409 LAST_OWNER` |
| `GET /login/options` | 免登录。返回是否启用单点登录、可选的 `providers` 、注册方式 `signup`，条款地址 `terms_url`、`privacy_url`，运营方联系方式 `contact`，以及 `admin` 是否需要动态验证码 `admin_code` |
| `GET /organizations`、`POST /organizations` | 任何已登录账号。列出自己的组织,以及发给自己已验证邮箱、尚未接受的邀请(`invitations`);`signup` 为 `open` 时可创建组织(每个账号最多拥有 3 个),并切换到新组织 |
| `POST /organizations/{id}/session` | 切换到自己所属的另一个组织,返回新会话 |
| `GET /invitations`、`POST /invitations`、`DELETE /invitations/{id}` | 管理员和所有者按邮箱邀请,只有所有者能邀请所有者。创建时返回只显示一次的链接路径,7 天有效。`email` 字段表示邮件结果:空(未配置发信)、`sent`、`limited`、`failed` |
| `POST /invitations/accept` | 提交邀请链接里的 `{"token"}`，或 `GET /organizations` 列出的 `{"id"}`。登录账号的已验证邮箱必须与受邀邮箱一致 |
| `POST /invitations/{id}/decline` | 拒绝发给自己已验证邮箱的邀请，席位随即释放，并记入该组织的审计。邀请不存在、已处理或不属于自己时返回 404 |
| `GET /login/oidc`、`GET /login/oidc/callback` | 单点登录。`provider` 参数须是配置的 `providers` 之一;`tenant` 参数指定组织，身份提供方的 `tenant_id` 声明优先；两者都没有时使用账号唯一的成员关系。回调完成后跳转到 `/console/`，失败时带 `sso_error` 代码。名为 `admin`、`viewer` 的账号不接受 |
| `GET /members`、`PUT /members/{subject}`、`DELETE /members/{subject}` | 管理员和所有者管理本组织成员,只有所有者能增删改所有者。`subject` 是身份提供方的 `sub`。平台管理员可用 `?tenant=` 查看其他组织,并为没有所有者的组织指定第一位所有者。开启注册的实例不能用 `PUT` 直接加入新成员（`409 INVITE_REQUIRED`），只能修改已有成员的角色。角色降为操作员或只读用户时，加 `"revoke_keys":true` 可同时吊销对方创建或轮换的查询密钥，否则返回仍有效的数量 `remaining_keys`。移除成员时提交 `{"confirm":true,"revoke_keys":true}` 会同时吊销其创建或轮换的查询密钥；不吊销时，`remaining_keys` 返回仍然有效的数量。对方发出的邀请一并失效 |
| `GET /alerts/events`、`POST /alerts/{id}/evaluate` | 查看当前租户的 firing、resolved、ok 事件，或手动评估一条启用规则。手动评估每个组织每分钟最多 6 次、同时一次，超出返回 429；套餐不含告警时返回 `PLAN_REQUIRED`。手动评估立即调用 Webhook，邮件由后台在 30 秒内发出；服务刚启动时，`below` 规则返回 `starting`。只在告警开始、过了冷却时间仍在告警、以及结束时产生事件；数值恢复正常并保持 10 分钟（冷却更短时按冷却）后才算结束，此前返回 `firing`；套餐不含告警时规则保留但不运行。`mail_status` 为邮件结果：`pending`、`sending`、`sent`、`failed`、`partial`（部分收件人未收到）、`limited` 或 `no_recipient`。Webhook 内容包含 `rule_name`、`metric`、`condition`、`service`、`query`、`threshold`、`window_minutes`、`state`、`value` 和 `occurred_at`。Webhook 使用 HMAC-SHA256 签名，失败时约 10 小时内共尝试 7 轮，期间 `delivery_status` 为 `retrying`，放弃后为 `failed`，服务端不跟随重定向。发到群机器人的是文字消息，内容与告警邮件相同，不带 `X-Cairn-Signature`；对方返回非零错误码时记为失败，原因在 `delivery_error` |

`type` 可用 `write`、`human_read` 或 `ai_read`。`services` 为空表示所有服务。只读密钥可指定固定起始时刻 `since` 或滚动天数 `since_days`，可设 `expires_at` 到期。浏览器专用写入密钥必须限定一个服务、1 到 10 个精确 `origins`，每分钟不超过 120 次。删除资源时提交 `{"confirm":true}`。

### 保留期与按内容删除

缩短保留期时重新提交完整政策、`estimate_token` 和 `confirm:true`，不要保留 `dry_run:true`。按内容删除时，先给 `/deletions/estimate` 提交下列形状的谓词对象。

```json
{
  "field": "attributes.user_id",
  "op": "=",
  "value": "customer-42",
  "service": "payments",
  "from": "2026-12-13T00:00:00Z",
  "to": "2026-12-14T00:00:00Z"
}
```

核对匹配行数、文件数、扫描量与影响范围后，向 `/deletions` 提交 `predicate` 原对象、返回的 `estimate_token` 和 `confirm:true`。单次最多匹配 100,000 条记录。出现 `ESTIMATE_CHANGED` 需重新核对。登记后新查询立即隐藏匹配行，重写异步进行。备份和旧对象版本的处理见[运行指南](09-operations.md)。

## 可选本地模型

未配置模型时，界面使用内置规则生成可编辑的筛选建议与解析预览。要启用本机推理，在部署主机安装模型，按 [Ollama 本地模式](https://docs.ollama.com/faq) 禁用云功能，设置 `CAIRN_LOCAL_MODEL` 为已安装的模型名后启动 Cairn。默认地址 `http://127.0.0.1:11434` 可通过 `CAIRN_LOCAL_ENDPOINT` 修改为显式端口的回环 IP HTTP 源地址。容器和宿主机的回环地址不同。

只有用户主动请求建议时，Cairn 才把问题或样本送到本机的 [Chat 接口](https://docs.ollama.com/api/chat)，并验证[结构化输出](https://docs.ollama.com/capabilities/structured-outputs)。请使用可信模型服务，避免提交敏感样本。筛选条件要经用户确认，规则还要通过回测。推理服务的内存单独计算。

## 常见错误

JSON 错误包含 `code`、`message` 和 `hint`。MCP 工具错误在 `isError` 内容里返回。写入协议还可能在成功响应中报告单条错误，请检查协议自己的结果。

- **400 或 422**　检查正文、时间窗、字段和 SQL 语法。遇到预算限制时缩短时间窗并限定服务。
- **401 或 403**　核对凭据类型、服务范围、来源和登录状态；控制台写请求还要检查 CSRF。
- **409**　刷新对象、重新预估影响或更换冲突的名称。
- **413**　`TOO_WIDE` 表示一批跨越的“服务 × 小时”组合太多（导入最多 1000 个，其他写入最多 4000 个），请按时间顺序拆分。其他情况请拆小批次，对单条超大事件在上游拆分或明确处理。
- **401 后改为 429**　同一来源地址每分钟最多尝试 60 个无法识别的密钥，超出后新密钥返回 429，最近使用过的有效密钥不受影响。被拒绝的密钥 10 分钟内不再重新核对。
- **429 或 503**　每个组织正在接收的请求正文合计最多 16 MiB，gRPC 同时最多 4 个调用，处理名额也按组织分配，超出时返回 `BUSY`。全实例的接收内存按实际收到的数据计算，很多组织同时大量写入时，单个组织可用的部分会减少。gRPC 消息须在 10 秒内送达，名额用满时等待最久的调用会以 `UNAVAILABLE` 结束。按 `Retry-After` 或退避策略重试瞬时错误，保持事件 ID 和幂等键稳定。
- **504**　减小扫描范围再查。
### 账单导出

平台管理员可以使用 `GET /api/v1/billing?month=YYYY-MM` 获取 JSON 账单，也可以使用 `GET /api/v1/billing/export?month=YYYY-MM` 下载 CSV。两种响应默认针对当前会话租户,可用 `?tenant=` 指定其他租户,按其不可变用量事件，按该月的租户价格版本计算金额。CSV 含有 `tenant_id`、月份、指标、数量、单价和金额列，并附带 `TOTAL` 行。

`/storage`、`/storage/test`、`PUT /storage/price`、`PUT /quota` 、`GET /billing`、`GET /billing/export`、`PUT /billing/prices`、`GET /platform/organizations`、`GET /platform/health` 和 `GET /platform/audit` 仅限平台管理员。平台管理员可在配额、账单和账单单价请求上加 `?tenant=<租户 ID>` 指定目标组织。对其他组织,平台管理员只能查看成员列表,并在该组织没有所有者，或所有者都无法登录时指定所有者。

按套餐管理的组织，超出套餐范围的操作返回 `402` 和 `PLAN_REQUIRED`（成员席位、告警、留存天数）；付款逾期超过 7 天时写入返回 `402` 和 `PAYMENT_OVERDUE`。这类组织的配额由套餐决定，`PUT /quota` 返回 `409` 和 `PLAN_MANAGED`。

租户配额通过 `GET /api/v1/quota` 查看，`PUT /api/v1/quota` 更新。`events_monthly`、`bytes_monthly` 和 `queries_monthly` 为零表示不设限。`events_soft_percent`、`bytes_soft_percent` 和 `queries_soft_percent` 默认为 80，达到相应比例时生成租户范围的 `quota_soft_limit` 告警事件，每个 UTC 月份和指标只生成一次。查询达到 `queries_monthly` 后返回 `429` 和 `QUOTA_QUERIES`，写入达到事件或字节硬限额后分别返回 `QUOTA_EVENTS` 或 `QUOTA_BYTES`。
