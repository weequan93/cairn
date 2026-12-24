# HTTP / curl 接入

适合先验证写入链路，或从脚本、函数、已有服务直接提交 JSON。需要能访问 Cairn 的终端和 curl。以下命令在运行 Cairn 的本机执行，远程发送要换成可达的 HTTPS 地址。

## 发送一条

1. 在 **数据源 → 添加数据源** 选择 **HTTP / curl**。填写名称，将 Service 设为 `payments`，选定环境。
2. 在下一步保存一次性写入密钥。可直接执行向导生成的命令，也可以把密钥安全注入 `CAIRN_WRITE_TOKEN` 后执行下例。
3. 每条事件占一行，换行符放在 JSON 字符串时要写成 `\n`。下面的请求 ID 专用于一次验证。

```sh
export CAIRN_URL='http://127.0.0.1:4318'
curl -fsS "$CAIRN_URL/v1/ping" -H "Authorization: Bearer $CAIRN_WRITE_TOKEN"
curl -fsS "$CAIRN_URL/ingest/ndjson" \
  -H "Authorization: Bearer $CAIRN_WRITE_TOKEN" \
  -H 'Content-Type: application/x-ndjson' \
  -H 'Idempotency-Key: payments-first-check' \
  --data-binary '{"service":"payments","message":"checkout check","level":"INFO","trace_id":"check-1"}'
```

## 验证

首次写入时查找 `"accepted":1`。在 **日志** 里选择 `payments` 和最近 15 分钟，搜索 `checkout check`。打开详情，确认 Trace 为 `check-1`。用完全相同的请求重试时，在去重窗口内应看到 `"duplicates":1`，列表仍只有一条。发送下一批时换用新的请求 ID。

## 排查

- 401 或 403 时检查密钥类型、吊销状态、绑定服务以及 Authorization 的 Bearer 前缀。
- 有部分拒收时，先查看响应中的行号和原因。每行必须是独立的 JSON 对象。
- 收到 429 时根据 `Retry-After` 延后重试。收到 413 时拆成更小的批次，并为每批分配独立的请求 ID。
- 向导里的 **发送测试日志** 写入真实数据。要核实发送端网络，请从发送端另外执行一次请求。

[全部接入方式](10-collectors.md) · [运行与恢复](09-operations.md) · [接口与错误处理](12-api.md)
