# Cloudflare Tail Worker

适合采集 Cloudflare Worker 的应用日志、异常和非正常执行结果。需要一个可配置的生产者 Worker、独立的 Tail Worker，以及运行环境可访问的 Cairn HTTPS 地址。

## 配置转发

1. 在 **数据源** 选择 **边缘函数**，为生产者分配 Service 和独立密钥。
2. 从向导或 `$CAIRN_URL/console/downloads/cairn-worker.tar.gz` 下载并解压，将 `cloudflare.mjs` 作为 Tail Worker 入口，同时提供旁边的 `forward.mjs`。按[平台配置说明](https://developers.cloudflare.com/workers/observability/logs/tail-workers/)部署。
3. 设置 `CAIRN_URL` 和 `CAIRN_SERVICE`。在 Tail Worker 的机密中设置 `CAIRN_WRITE_TOKEN`。地址使用 HTTPS，不含路径、查询参数或凭据。
4. 在生产者的 `tail_consumers` 中引用该 Tail Worker。不要将转发器自身接回同一个消费链路。

## 验证

让生产者的一次测试请求执行下面的语句。在 **日志** 中选择绑定服务并搜索 `checkout worker check`。核对 `provider`、`script`、`outcome` 以及 Trace ID。

```js
console.log('checkout worker check', {route: 'checkout'});
```

## 排查

- 成功调用且未记录日志时不会产生事件。确认测试请求走到指定代码，并且消费者配置已在对应环境生效。
- 查看 Tail Worker 的执行错误，检查写入密钥、服务和 HTTPS 地址。模板会重试部分暂时性错误。个别日志被拒收时其余的照常写入，错误信息写明被拒条数和原因。
- 模板不会主动复制请求体和 Cookie。应用主动写入日志的内容仍会被转发，请在输出前去除敏感字段。
- 缺少调用关联 ID 和事件时间时，跨调用重试可能生成不同的 ID。保留上游依据以便核对。

[全部接入方式](10-collectors.md) · [运行与恢复](09-operations.md) · [接口与错误处理](12-api.md)
