# Loki 与 Fluent Bit 转发

适合已有日志流水线的迁移。准备能发送 Loki Push 或 HTTP JSON Lines 的采集端、可达的 Cairn 地址和专用写入密钥。保留原有输出和回放数据，先用少量流量验证映射。

## 连接输出

1. 在 **数据源** 中选择 **Loki / Fluent Bit**。将服务名和写入密钥分别设为 `CAIRN_SERVICE` 和 `CAIRN_WRITE_TOKEN`，将源地址设为 `CAIRN_URL`。
2. Loki Push 输出使用 `/loki/api/v1/push`，携带 Bearer 密钥，并将 `service` 标签设为绑定服务。支持 JSON 以及 Snappy 压缩的 Protobuf。
3. 使用 Fluent Bit HTTP 输出时，设置 `Format json_lines`，URI 为 `/ingest/ndjson`，使用 TLS，添加授权头。使用包含服务字段的记录或绑定单个服务的写入密钥。

## 验证

以下示例用 Python 生成当前纳秒时间戳并提交一条 Loki 流记录。期望 HTTP 204。随后从实际采集端发送另一条已知消息，并在 **日志** 页核对两条消息及其标签。

```sh
python3 - <<'PY' | curl -fsS -o /dev/null -w '%{http_code}\n' "$CAIRN_URL/loki/api/v1/push" \
  -H "Authorization: Bearer $CAIRN_WRITE_TOKEN" -H 'Content-Type: application/json' --data-binary @-
import json, os, time
print(json.dumps({"streams": [{
    "stream": {"service": os.environ["CAIRN_SERVICE"], "job": "check"},
    "values": [[str(time.time_ns()), "checkout loki check"]]
}]}))
PY
```

## 排查

- 400 时确认 Loki JSON 每条时间戳使用纳秒数字字符串，检查压缩和实际请求格式是否相符。
- 无法用作 Trace ID 的值不影响写入，原值保留在 Attributes 中，但不能按 Trace 检索。
- 服务名按 `service`、`service_name`、`service.name`、`app`、`job` 依次查找。检查已有标签是否和密钥冲突。过长或含控制字符的服务名会被修正。
- JSON Lines 使用 NDJSON 路径，每行放一个对象。核对回执的 `accepted`、`duplicates` 和 `rejected`。

[全部接入方式](10-collectors.md) · [运行与恢复](09-operations.md) · [接口与错误处理](12-api.md)
