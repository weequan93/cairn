# OpenTelemetry 日志

使用已启用日志导出器的 OpenTelemetry SDK 或 Collector。Cairn 接收 OTLP 日志，可按日志中的 Trace ID 关联事件。独立的指标和 span 导出需使用对应的其他接收端。

## 配置应用

1. 在 **数据源** 中选择 **OpenTelemetry**。确认应用的 `service.name` 和写入密钥绑定的 Service 一致。
2. 将 Cairn 访问地址、服务和写入密钥分别注入 `CAIRN_URL`、`CAIRN_SERVICE` 和 `CAIRN_WRITE_TOKEN`。以下环境变量适用于支持标准配置的 HTTP 导出器。
3. 确认日志管道实际启用，再用新配置启动应用。若使用 Collector，请将认证信息配置在对应的日志输出端。

```sh
export OTEL_SERVICE_NAME="$CAIRN_SERVICE"
export OTEL_LOGS_EXPORTER=otlp
export OTEL_EXPORTER_OTLP_LOGS_PROTOCOL=http/protobuf
export OTEL_EXPORTER_OTLP_LOGS_ENDPOINT="$CAIRN_URL/v1/logs"
export OTEL_EXPORTER_OTLP_LOGS_HEADERS="Authorization=Bearer%20$CAIRN_WRITE_TOKEN"
```

## 验证

让应用的一个请求输出 `checkout otel check`，等候导出器刷新队列。在 **日志** 中按服务搜索，核对时间、级别和资源属性。若请求带有效的 Trace 上下文，打开详情并选择 **查看同一 Trace**。

## 排查

- 404 或 415 时核对路径 `/v1/logs`、传输协议和内容类型。HTTP 端口默认 4318。gRPC 需要在服务端单独启用 `grpc_port`。
- 401 时核对 SDK 是否按预期解码 `%20`。直接设置元数据时使用 `authorization: Bearer <token>`。
- 检查应用是否把日志框架连接到导出器，短生命周期进程须在退出前刷新。查看响应中是否有部分拒收信息。

[全部接入方式](10-collectors.md) · [运行与恢复](09-operations.md) · [接口与错误处理](12-api.md)
