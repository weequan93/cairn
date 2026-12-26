# 日志接入手册

## 按场景开始

选择与日志来源相符的指南。每一页都包含准备工作、配置步骤、从真实发送端验证的方法与常见问题。

| 应用与设备 | 主机与容器 | 迁移与云端 |
| --- | --- | --- |
| [HTTP / curl](connect-http.md) | [Linux 文件采集](connect-server.md) | [Loki / Fluent Bit](connect-loki.md) |
| [OpenTelemetry](connect-otel.md) | [Docker](connect-docker.md) | [Elasticsearch Bulk](connect-bulk.md) |
| [浏览器 SDK](connect-browser.md) | [Kubernetes](connect-k8s.md) | [CloudWatch Logs](connect-cloudwatch.md) |
| [Syslog](connect-syslog.md) | [上传文件与回填](connect-file.md) | [Cloudflare Tail Worker](connect-worker.md) |

## 先验证一条日志

用 `admin` 进入 **数据源 → 添加数据源**，选择实际来源，填写名称、服务、环境和时区。向导会创建绑定该来源和服务的写入密钥。密钥只完整展示一次。请存进密钥管理工具，再勾选已保存。复制命令时注意终端历史、截图和剪贴板同步。

普通后端示例假定服务为 `payments`，`CAIRN_WRITE_TOKEN` 已由环境注入。若用浏览器 SDK，请直接前往下文的浏览器部分。外部应用要使用可达的 HTTPS 地址。

```sh
export CAIRN_URL='http://127.0.0.1:4318'
export CAIRN_SERVICE='payments'
curl -fsS "$CAIRN_URL/v1/ping" -H "Authorization: Bearer $CAIRN_WRITE_TOKEN"
curl -fsS "$CAIRN_URL/ingest/ndjson" \
  -H "Authorization: Bearer $CAIRN_WRITE_TOKEN" \
  -H 'Content-Type: application/x-ndjson' \
  --data-binary '{"service":"payments","level":"ERROR","message":"timeout","trace_id":"test-7","order_id":42}'
```

响应中应有 `"accepted":1`。向导每 2 秒检查一次，持续 120 秒。浏览器中的“发送测试日志”用于验证 HTTP 入口和密钥。实际采集器仍需从它所在的主机或容器发送一次并在日志页验证。若无结果，依次检查网络、TLS、密钥绑定、发送端时钟、查询时间窗和采集端缓冲。

## 时间、回执与重试

- 日志已注明时区时按原时间转换到 UTC。缺少时区时采用解析规则指定的时区，其次为数据源时区，默认 UTC。例如把来源配置为 `Asia/Singapore`，`2026-12-15 09:00:00` 对应 `2026-12-15T01:00:00Z`。修改时区只影响之后的写入。收到比现在晚半小时以上的日志时，控制台会提醒检查时区和时钟。时间缺失或无效时使用接收时间并标记。
- 级别取自 `level`、`severity` 或 `lvl`，没有可识别的值时再看 `log.level`、`levelname`、`level_name`、`loglevel`、`severity_text` 和 `@l`。不区分大小写，`crit`、`alert`、`emergency` 记为 FATAL，`severe` 记为 ERROR，`notice` 记为 INFO，`verbose` 记为 DEBUG，Pino 和 Bunyan 的数字 10 至 60 记为 TRACE 至 FATAL。含义不完全相同时，原值保留在 `level_raw`；无法识别的记为 UNKNOWN。时间取自 `timestamp`、`ts`、`time` 或 `@timestamp`，都没有时再看 `datetime`、`asctime` 和 `@t`。
- `source_id` 可用于检查 HTTP 请求与绑定来源是否一致。密钥决定来源与权限。写入不能通过日志中的 `cairn.source_id` 改变归属。有效密钥丢失时请轮换，密钥过期或吊销后可在数据源设置重新签发。
- 服务器端 HTTP 批次建议控制在 4 MiB 以内，压缩前后均有上限。一次最多 65,536 条，归一化后最多 32 MiB，HTTP、OTLP（含 gRPC）、Elasticsearch Bulk 和 Loki 相同，因此 OpenTelemetry Collector 默认的每批 8,192 条可以直接使用。超过 4,096 条、8 MiB 或 64 个服务与事件小时组合的批次会分几次写入，回执合并返回；中途失败时原样重发即可，已写入的部分计为重复。这类大批次、涉及 16 个以上服务与小时组合的批次、迟到日志和历史导入按组织轮流写入，不占用普通写入的名额；等候较久时返回 429，原样重发会从中断处继续。浏览器 SDK 和其他协议还有各自的限制。遇到 413 时按完整事件拆分，子批次使用不同的请求键。
- `/ingest/ndjson` 与 `/ingest/text` 的成功回执包含 `accepted`、`duplicates`、`rejected`，有问题时查看 `errors` 和 `truncated`。历史导入中早于留存期的条数在 `expired`，已包含在 `rejected` 内。一个字段被截短的事件仍可计入成功数。`message` 和序列化后的 `attributes` 各限 512 KiB，超过时保留合法 UTF-8 和 JSON，并将原字节数写入 `attributes` 中的 `cairn.truncated`。小于上限、超过 4 KiB 的原文另存，可通过详情取回。被截去的尾部或在写入时脱敏的值无法恢复。
- 每个组织最多使用 500 个服务名。超出后，新服务名的日志仍会保存，但归入服务 `other`，原名写入属性 `service_raw`，控制台会提示，所有者会收到邮件。已有的服务名和密钥中指定的服务不受影响。请勿把请求 ID、容器 ID 等不断变化的值作为服务名，应放在属性中。
- 收到 429 时遵守 `Retry-After`，收到 503 或连接中断时使用有上限的退避重试。`Idempotency-Key` 用于同一请求的重试。客户端 `log_id` 应在项目内唯一。服务为每个组织保留最近 50,000 个请求键与客户端日志 ID 的指纹，互不影响，超出后重复发送可能再次入库。没有带 `log_id` 的日志由服务端生成 ID，不占用这个窗口，重试时靠 `Idempotency-Key` 识别。不要在确认后改变正文并复用原请求键。

## 服务器文件与 Docker

项目使用 [Vector 0.63.0](https://github.com/vectordotdev/vector/releases/tag/v0.63.0)。文件采集从头读取新文件，合并缩进堆栈、异常原因和 Python 回溯。将 `service` 和 `log_id` 写入记录后，经 gzip 以 NDJSON 发到 Cairn。每批最多 500 条或约 1 MiB，批次等待上限为 0.5 秒。文件扫描、多行合并和网络另需时间。

```sh
export CAIRN_LOG_PATH='/var/log/myapp/*.log'
curl -fsSL "$CAIRN_URL/console/downloads/cairn-vector.tar.gz" | tar -xz
# 只输出配置，目标必须是新的绝对路径
bash cairn-vector/install.sh --render "$PWD/collector-preview"
# 在确认过的 Linux systemd 主机安装并启用服务
sudo --preserve-env=CAIRN_URL,CAIRN_SERVICE,CAIRN_WRITE_TOKEN,CAIRN_LOG_PATH \
  bash cairn-vector/install.sh
```

安装脚本支持 Linux AMD64 和 ARM64，会检查写入权限、下载固定版本、校验 SHA-256、创建专用系统账号并启用 `cairn-vector.service`。确保该账号有日志文件的读取权和父目录的遍历权。密钥文件位于 `/etc/cairn-vector/secrets/cairn_token`。轮换后更新文件并重启采集器。单独渲染的配置不包含密钥。参阅 [Vector 文件输入](https://vector.dev/docs/reference/configuration/sources/file/)、[HTTP 输出](https://vector.dev/docs/reference/configuration/sinks/http/)和[密钥目录](https://vector.dev/docs/reference/configuration/secrets/)。

**交付与重放**　[文件输入](https://vector.dev/docs/reference/configuration/sources/file/)开启下游确认，检查点在本机持久化。保留源文件及检查点，连接恢复或进程重启后即可重读未确认部分。文件事件按服务、主机、路径、行起始偏移和消息内容计算 SHA-256 标识。相同内容出现在不同偏移时仍是不同记录。同一主机在同一路径截断重写相同内容，若偏移也相同，可能在去重窗口内被当成重试。请使用带时间或序号的唯一文件名，保留尚未确认的文件，避免就地截断。

[Docker logs](https://vector.dev/docs/reference/configuration/sources/docker_logs/) 和 [Kubernetes logs](https://vector.dev/docs/reference/configuration/sources/kubernetes_logs/) 采用尽力交付，源端不支持端到端确认。每个事件生成随机 ID，HTTP 重试沿用。容器停机、日志轮转、磁盘故障或进程被杀都可能丢失或重复记录。需要逐批核对回执时，使用受控文件导入或直接接入，并保留可重放的上游副本。

**缓冲选择**　默认 HTTP 输出使用 256 条事件的内存队列，队列满时等待，网络错误自动重试。进程退出后内存内容会丢失。需要独立的[磁盘队列](https://vector.dev/docs/architecture/buffering-model/)时，在运行安装脚本或 Compose 前设置 `CAIRN_VECTOR_BUFFER=disk`，使用 sudo 时将此变量加入保留列表。Helm 使用 `--set bufferType=disk`。队列默认 512 MiB，需使用持久卷并监控剩余空间。在本机 Docker Desktop 的低流量测试中，曾观察到单条记录在 Vector 磁盘队列中等待超过 25 秒。请先测试现场流量，低频接入建议使用默认模式。切换缓冲类型前停写并排空队列。详见[验收记录](11-evaluation.md)。

容器采集只接收带 `cairn.collect=true` 标签的容器。先给应用容器加该标签，再把 `CAIRN_URL` 设置为采集容器可达的 HTTPS 源地址。容器中的回环地址指向容器自己。

```sh
curl -fsSL "$CAIRN_URL/console/downloads/cairn-vector.tar.gz" | tar -xz
docker compose -f cairn-vector/compose.yaml up -d
docker compose -f cairn-vector/compose.yaml logs --tail 30
```

Docker 采集要访问 Docker 套接字，挂载只读也不能限制其 API 权限。仅在受控机器上运行。密钥通过 Compose secret 提供。不要采集 Cairn 或采集器自身的输出。因网络隔离采用明文的本地实验需要显式设置 `CAIRN_ALLOW_HTTP=true`。更多运行方式见 [Vector Docker 指南](https://vector.dev/docs/setup/installation/platforms/docker/)。

## Kubernetes

`cairn-agent.tgz` 是采集端 Helm Chart，由 Cairn 服务器提供下载。部署为 Linux 节点上的 Vector DaemonSet，读取 Pod 日志，默认筛选 `cairn.collect=true`。密钥来自已存在的 Secret，默认键名 `token`。先核对集群上下文、命名空间、RBAC、主机日志挂载和缓冲目录。

```sh
# 先把单独的写入密钥放在受限文件 /run/secrets/cairn-write，文件末尾不加换行
kubectl -n observability create secret generic cairn-write --from-file=token=/run/secrets/cairn-write
curl -fsSLO https://logs.example.com/console/downloads/cairn-agent.tgz
helm template cairn-agent cairn-agent.tgz -n observability \
  --set-string endpoint=https://logs.example.com \
  --set-string service=payments --set-string existingSecret=cairn-write
```

先检查渲染结果，再将 `helm template` 换成 `helm upgrade --install` 发布到选定的命名空间。一个发布实例使用一个绑定服务的密钥。多组服务分别设置 `service` 和互斥的 `podSelector`。采集字段和选择器见 [Vector Kubernetes Logs](https://vector.dev/docs/reference/configuration/sources/kubernetes_logs/)。

## OpenTelemetry

应用需实际初始化日志导出器。支持标准环境变量的 SDK 可以使用下列配置。日志发送到 `/v1/logs`，Trace ID 用于日志关联。Cairn 首版不接收独立的 span 或指标导出。

```sh
export OTEL_SERVICE_NAME="$CAIRN_SERVICE"
export OTEL_LOGS_EXPORTER=otlp
export OTEL_EXPORTER_OTLP_LOGS_PROTOCOL=http/protobuf
export OTEL_EXPORTER_OTLP_LOGS_ENDPOINT="$CAIRN_URL/v1/logs"
export OTEL_EXPORTER_OTLP_LOGS_HEADERS="Authorization=Bearer%20$CAIRN_WRITE_TOKEN"
```

也可在服务器开启 `grpc_port`，例如 4317，将导出协议改为 `grpc`，使用带端口的 gRPC 源地址，授权元数据为 `authorization: Bearer <token>`。按 SDK 文档处理头值编码和证书信任。参考 [OTLP Exporter 规范](https://opentelemetry.io/docs/specs/otel/protocol/exporter/)。

## 从其他系统迁移

- **Loki push** 使用 `POST /loki/api/v1/push`，支持带字符串纳秒时间戳的 JSON 或 Snappy 压缩的 Protobuf。密钥通过 Bearer 头发送。服务标签按 `service`、`service_name`、`service.name`、`app`、`job` 查找。成功返回 204。
- **Elasticsearch Bulk** 使用 `POST` 或 `PUT`，路径为 `/_bulk` 或 `/{index}/_bulk`。每条日志使用一行 `index` 或 `create` 元数据和一行文档。检查 `errors` 和每项 `status`。不支持修改、删除、索引管理或集群探测。需要这些接口的客户端请通过 Vector 或 HTTP 输出转发。
- **Fluent Bit** 可用 [HTTP 输出](https://docs.fluentbit.io/manual/data-pipeline/outputs/http) 的 `json_lines`，把 URI 指向 `/ingest/ndjson`，增加授权头。将绑定服务名设为日志字段或使用仅限一个服务的密钥。
- **Syslog** 需在服务端注入 `CAIRN_SYSLOG_TOKEN` 并开启独立监听。支持 UDP、按换行或长度分帧的 TCP，以及 TLS。非回环地址还要配置 `syslog_peers` CIDR。设备和服务端之间按来源网络限制，设备不发送 Bearer 头。优先使用 TLS 和受控网络。密钥超过每分钟次数或存储暂时不可用时，服务端保留已收到的日志并重试；密钥被撤销、组织停用或额度用完时丢弃并记入服务日志。等待期间最多保留 4096 条或 16 MiB，之后 TCP 设备会暂停发送，UDP 日志会丢弃。所有设备的日志合并写入，每批计一次调用。TCP 和 TLS 最多同时连接 1024 台设备，空闲的连接不会断开。单条日志超过 64 KiB 时保留开头，并在 `syslog_truncated_bytes` 属性中记录原始字节数。UDP 和未获得应用确认的发送方式可能丢包。

```sh
curl -fsS "$CAIRN_URL/_bulk" \
  -H "Authorization: Bearer $CAIRN_WRITE_TOKEN" \
  -H 'Content-Type: application/x-ndjson' --data-binary @- <<'EOF'
{"create":{"_index":"checkout","_id":"demo-01"}}
{"service":"payments","message":"paid","level":"INFO","trace_id":"test-7"}
EOF
```

## 服务端 SDK

以下包来自本仓库。示例使用 `CAIRN_URL` 和 `CAIRN_WRITE_TOKEN`。远端请使用 HTTPS，确保服务名与密钥范围相符。客户端异步发送，队列有上限。退出前等待刷新并处理失败，进程被直接杀死时，尚留在应用内存中的日志可能丢失。需要磁盘排队时使用采集器。

四种服务端 SDK 限制单条事件为 480 KiB，每批最多 200 条、1 MiB。首次发送和重试使用同一组日志 ID、请求键与正文。遇到网络故障、响应中断、无法解析的 JSON、HTTP 408、429 或 5xx 时持续重试，间隔从 0.25 秒逐步加长到 30 秒，期间的新日志留在队列（默认 2,048 条、8 MiB），恢复后继续发送。调用刷新或关闭时，连续失败四次就返回错误：刷新后日志仍留在队列，关闭则放弃未发出的日志并说明条数。

记录日志不会让应用出错。队列已满或单条过大时，Node.js、Python 和 Java 的 `log` 返回空字符串，Go 返回 `ErrFull` 或 `ErrTooLarge`。Node.js 的 `onError` 和 Python 的 `on_error` 会收到每次丢失的原因，刷新和关闭也会报告。Pino 单行过大时保留开头部分，`client.pino()` 的流不会触发 `error` 事件。属性中 JSON 无法表示的值（如日期、`Decimal`、`UUID`、NaN、循环引用）自动转成文字。有效回执中含拒收、计数不符或字段被截断时，刷新或关闭会报告异常。先核对回执、字段大小和已写入的数据，避免为已接收的记录生成新 ID 后重新发送。

### Python 3.10 及以上

运行 `python3 -m pip install ./sdk/python`。可直接调用 `client.log` 或挂载标准日志处理器。

```python
import logging
from cairn_logs import Client, CairnHandler

with Client("payments") as client:
    handler = CairnHandler(client)
    log = logging.getLogger("checkout")
    log.addHandler(handler)
    try:
        log.warning("payment delayed", extra={"trace_id": "test-7", "attributes": {"order": 42}})
    finally:
        log.removeHandler(handler)
```

`extra` 中的字段都会成为属性，例如 `extra={"user_id": 42}` 记为 `attributes.user_id`，日志过滤器加到记录上的字段也一样。也可以像上例那样放进 `attributes`，同名时以它为准。对象按 `str()` 的结果记录，例如 Django 自动附带的 `request` 会包含请求路径和查询参数；不想发送的字段请用日志过滤器删除。整条日志超过 480 KiB 时先舍去这些附加字段。

进程 fork 后（例如 Gunicorn 的 `--preload`、Celery 和 `multiprocessing`）可以继续使用同一个客户端，子进程会启动自己的发送线程，fork 之前排队的日志由父进程发送。`multiprocessing` 的子进程结束前请调用 `client.flush()`。uWSGI 需要开启 `enable-threads`。

调用 `logger.exception` 时，`attributes.exception` 保留完整堆栈。Python 和下方的 Logback 适配器还会分别提供 `attributes.exception.message` 与 `attributes.exception.type`，可以用 `fetch_full_payload` 单独读取。显式提供的同名字段会保留。若增加这些字段会使事件超过 480 KiB，适配器会尝试只发送原本的记录和堆栈。

### Go slog

在当前模块下可直接执行 `go run ./tests/sdk`，测试程序使用服务名 `sdk-go`。其他本地 Go 项目可通过 `go mod edit -replace=github.com/weequan93/cairn=/absolute/path/to/cairn` 指向检出目录，并在导入后执行 `go mod tidy`。

```go
package main

import (
    "context"
    "log/slog"
    "time"
    cairn "github.com/weequan93/cairn/sdk/go"
)

func main() {
    c, err := cairn.NewFromEnv("payments")
    if err != nil { panic(err) }
    logger := slog.New(c.Handler(slog.LevelInfo, func(err error) { slog.Error("delivery", "error", err) }))
    logger.Warn("payment delayed", "trace_id", "test-7", "order", 42)
    ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
    defer cancel()
    if err := c.Close(ctx); err != nil { panic(err) }
}
```

记录失败时可以用 `logger.Error("attachment rejected", "trace_id", traceID, "err", err)`。适配器保留 `err` 键并写入 `err.Error()` 的原文。本机 AI 可核对 `attributes.err` 和 `attributes.error`。

### Node.js 18 及以上

在应用中使用本地路径安装 `npm install /absolute/path/to/cairn/sdk/node`。以下示例另需 `pino`。用 Winston 时请安装 `winston` 和 `winston-transport`，通过 `client.winston()` 创建 transport。完整关闭顺序见 `tests/sdk/example.cjs`。

```js
const { once } = require('node:events');
const { Client } = require('@cairn/logs');
const pino = require('pino');

async function main() {
  const client = new Client('payments');
  const stream = client.pino();
  const log = pino({base: null}, stream);
  log.info({trace_id: 'test-7', order: 42}, 'paid');
  const done = once(stream, 'finish');
  stream.end();
  await done;
  await client.close();
}
main().catch(error => { console.error(error); process.exitCode = 1; });
```

Pino 可用 `log.error({trace_id, err}, 'delivery failed')`，标准错误序列化器会将消息放在 `attributes.err.message`。Winston 可用 `logger.error('delivery failed', {trace_id, err})`。`client.winston()` 保留顶层 `err`、`error` 或 `exception` 中原生 `Error` 的消息、类型、堆栈和自定义属性。直接传递 `Error` 时，适配器另存 `attributes.exception.message`、`attributes.exception.type` 和堆栈，保留已有的同名字段。用 `logger.error('delivery failed', err)` 时，只有格式化后仍保留完整的尾部异常消息和原堆栈，适配器才会另外提供异常字段。增加堆栈后超过 480 KiB 时，先尝试去掉补充的堆栈，仍放不下时退回原始记录。这种情况下可能没有可核对的异常字段。升级适配器不会补回原记录中丢失的字段。

### Java 17 与 Logback

运行 `mvn -f sdk/java/pom.xml install`，在应用中引用 `dev.cairn:cairn-logs:0.2.3`。直接客户端实现 `AutoCloseable`。Logback 是可选依赖。使用 `dev.cairn.CairnAppender` 时配置 `service`，并将 `trace_id` 放入 MDC。示例见 `sdk/java/src/test/java/dev/cairn/Example.java`。

```java
try (var client = new dev.cairn.Cairn("payments")) {
    client.log(java.time.Instant.now(), "INFO", "paid", "test-7", java.util.Map.of("order", 42));
}
```

## 浏览器

在添加数据源向导选择浏览器，填写实际网页的源地址，如 `https://shop.example.com`。单独为网页分配服务与以 `cairn_b_` 开头的密钥。可在密钥页面配置 1 至 10 个精确来源，每个密钥最多 120 次请求每分钟。浏览器密钥只可写入一个服务，支持 `/v1/logs` 和 `/ingest/ndjson`，请求不得压缩，大小上限为 128 KiB。来源限制不能证明发件人身份，页面中包含的密钥对访问者可见。

在前端项目运行 `npm install https://logs.example.com/console/downloads/cairn-browser.tgz`。仅使用已允许的源地址，明确挑选要上传的字段。不要直接上传请求头、会话凭证或表单内容。客户端若返回 `false`，说明日志过大、队列已满或已关闭。

```js
import { createLogger } from '@cairn/browser';
const log = createLogger({
  endpoint: 'https://logs.example.com',
  token: browserWriteKey,
  service: 'storefront',
  onError: error => console.warn(error.message)
});
log.log('checkout loaded', { fields: { route: 'checkout' } });
await log.flush();
```

断网或服务不可用时，日志留在页面内存的队列中（最多 256 条），重试间隔从 1 秒逐步加长到 30 秒，网络恢复后立即补发。连续失败四次时 `onError` 会收到一次通知，日志仍会继续发送。服务明确拒绝的批次不再重试，并交给 `onError`。`flush()` 在连续失败四次后返回错误，日志仍留在队列；`close()` 此时放弃未发出的日志并说明条数。关闭或刷新页面后，队列中的日志不会保留。

## 历史回填

向导支持 32 MiB 以内的 UTF-8 NDJSON、JSON Lines 与逐行文本。大文件、gzip、Zstd 或单个常规 Parquet 文件使用 CLI。`-` 表示标准输入。输入文件的服务字段优先，`-service` 提供缺失时的默认值。导入器分批写入，返回错误时此前成功的批次仍然存在。

```sh
./cairn upload -service payments -id import-2026-12 ./access.ndjson.gz
./cairn upload -format text -service payments ./archive.log.zst
./cairn upload -service payments ./source.parquet
./cairn upload -dry-run -service payments s3://example-logs/imports/payments/
./cairn upload -service payments s3://example-logs/imports/payments/
```

`s3://` 需要专用输入前缀、读取与列举凭证。可指定 `-s3-type`、`-s3-endpoint` 和 `-s3-region`。每个前缀最多 10,000 个符合条件的文件，每个最多 1 GiB，必须有 ETag。一次只下载一个临时文件。`-dry-run` 只列举并统计对象，不解析每条日志。禁止用正在使用的 Cairn 归档作为导入源，遇到关联大字段的 Parquet 应使用[恢复工具](09-operations.md)。

请保存导入 ID 和进度。浏览器和 CLI 会自动拆分收到 HTTP 413 的多行批次。遇到暂时性错误时，每批最多尝试五次，单次重试等待最多 30 秒。相同批次重试要保持文件内容、顺序与 ID 不变。去重窗口有上限，大规模任务建议先按小时拆分并记录成功的文件。回填使用事件时间。早于目标服务留存期的记录会跳过，不计用量，导入继续进行，结束时给出条数。

需要按新规则分析旧日志时，在 **解析规则 → 版本历史** 选择版本和时间窗，先预览，再按需导出 NDJSON。导出使用已保存的消息，遵守已登记的删除范围。它保留原日志和当前启用的规则版本。管理员应按原始日志的权限保管导出文件。

## 云日志转发

两套模板只接受部署者指定的 `CAIRN_URL`、`CAIRN_SERVICE` 与 `CAIRN_WRITE_TOKEN`，在云平台将密钥作为机密保存。使用平台能访问的 HTTPS 源地址。处理非成功响应，监控函数执行失败和重试。个别日志被拒收时，其余批次照常发送，函数最后仍报告失败并写明原因。不要把转发器自身日志再次接回同一个转发器。

- **AWS CloudWatch Logs** 下载 `/console/downloads/cairn-cloudwatch.zip`，原样作为部署包上传，使用具备原生 fetch 和 Web Crypto 的 Node.js 运行时，入口 `aws.handler`。配置允许日志组调用的权限和[订阅过滤器](https://docs.aws.amazon.com/AmazonCloudWatch/latest/logs/SubscriptionFilters.html)。转发器解码 gzip 数据，处理控制消息，根据来源及事件 ID 生成日志 ID。
- **Cloudflare Workers** 下载 `/console/downloads/cairn-worker.tar.gz`，其中 `cloudflare.mjs` 为入口，与 `forward.mjs` 一起部署为 [Tail Worker](https://developers.cloudflare.com/workers/observability/logs/tail-workers/)，在生产者上声明 `tail_consumers`。接收[日志和异常](https://developers.cloudflare.com/workers/runtime-apis/handlers/tail/)，不复制请求体、地址或 Cookie。优先使用请求关联 ID，缺失时根据调用时间和内容计算标识。缺少两者时无法保证跨调用重试去重。

## Grafana Explore

仓库的 `deploy/grafana/cairn-logs-datasource` 是自托管 Grafana 13.2 及以上版本的前端数据源。它使用 [Grafana 的服务器代理与机密配置](https://grafana.com/developers/plugin-tools/how-to-guides/data-source-plugins/add-authentication-for-data-source-plugins)。查询继承仪表盘或 Explore 时间窗，以及 Cairn 只读密钥的服务范围、脱敏和限额。

1. 审查代码，将整个插件目录放入自托管 Grafana 的插件目录。仓库里的插件尚未签名。隔离测试环境只放行 `cairn-logs-datasource` 这一个 ID，例如 `GF_PLUGINS_ALLOW_LOADING_UNSIGNED_PLUGINS=cairn-logs-datasource`，然后重启 Grafana。正式分发请按 [Grafana 签名要求](https://grafana.com/docs/grafana/latest/administration/plugin-management/plugin-sign/) 处理。
2. 在 Connections 中新建 **Cairn Logs**，填写 Grafana 服务器能访问的 HTTPS 源地址与专用 AI 只读密钥，选择 **Save & test**。只有受信任的管理人员可以编辑连接地址。根据 Grafana 用户实际所需的数据范围划分数据源。
3. 在 Explore 选择该数据源，设置时间，执行默认查询。包含 `timestamp` 和 `message` 或 `msg_preview` 的结果按日志展示，聚合结果按表格展示。Ctrl 或 ⌘ 加 Enter 可执行查询。此插件只提供查询功能。
