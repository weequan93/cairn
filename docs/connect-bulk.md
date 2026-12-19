# Elasticsearch Bulk 写入

适合已有 Bulk 输出或迁移脚本。Cairn 支持 `POST` 和 `PUT` 写入 `/_bulk` 或 `/{index}/_bulk`。客户端需能直接提交 `index`、`create` 动作和 Bearer 令牌。

## 配置与发送

1. 在 **数据源** 中选择 **Elasticsearch Bulk**，示例服务设为 `payments`。将令牌与 Cairn 源地址分别注入 `CAIRN_WRITE_TOKEN`、`CAIRN_URL`。
2. 将迁移客户端的输出改为 Bulk 写入地址。每条数据前写一个动作对象，使用 NDJSON 格式并保留最后一行的换行符。
3. 从采集器主机执行一次下列命令。`_id` 应当对每条业务事件唯一，重试同一事件时保持不变。

```sh
curl -fsS "$CAIRN_URL/_bulk" \
  -H "Authorization: Bearer $CAIRN_WRITE_TOKEN" \
  -H 'Content-Type: application/x-ndjson' --data-binary @- <<'EOF'
{"create":{"_index":"checkout","_id":"payments-bulk-check-1"}}
{"service":"payments","message":"checkout bulk check","level":"INFO"}
EOF
```

## 验证

检查 `errors` 和 `items` 中每项的状态。打开 **日志**，选择 `payments`，搜索 `checkout bulk check`。核对消息后，再用已有客户端提交小批量数据并比较发送数与接收数。

## 排查

- 批量请求可能整体返回 HTTP 200 且部分动作失败。定位失败条目，修正后重试这些条目。
- 采集器依赖集群探测、模板管理、索引创建、更新或删除时，请改用通用 HTTP 或 [Vector 采集](connect-server.md)。
- 收到 413 时保持动作和文档成对拆分。确认服务字段与令牌范围匹配。

[全部接入方式](10-collectors.md) · [运行与恢复](09-operations.md) · [接口与错误处理](12-api.md)
