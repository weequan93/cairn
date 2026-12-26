# CloudWatch Logs 转发

适合已有 AWS 日志组的应用。需要配置 Lambda 和日志组订阅的权限、具备原生 fetch 与 Web Crypto 的 Node.js 运行时，以及函数可访问的 Cairn HTTPS 地址。

## 配置函数

1. 在 **数据源** 中选择 **CloudWatch**。为该组日志分配服务和独立的写入密钥。
2. 从向导或 `$CAIRN_URL/console/downloads/cairn-cloudwatch.zip` 下载部署包，原样上传到函数。根目录包含 `aws.mjs` 和 `forward.mjs`，入口为 `aws.handler`。
3. 为函数提供 `CAIRN_URL`、`CAIRN_SERVICE`，并由受保护的配置注入 `CAIRN_WRITE_TOKEN`。地址只填写 HTTPS 源地址。
4. 限定允许调用函数的日志组，先接一个低流量的业务[订阅过滤器](https://docs.aws.amazon.com/AmazonCloudWatch/latest/logs/SubscriptionFilters.html)。排除转发器自己的日志组，避免递归发送。

## 验证

从订阅的应用记录一条 `checkout cloudwatch check`，先在原始日志组确认事件出现，再在 **日志** 中选择绑定的服务和相应时间段。展开 Attributes，核对 `provider`、`log_group`、`log_stream` 和 `event_id`。比较事件时间与原始记录。

## 排查

- 没有调用记录时检查调用授权、区域、日志组与订阅过滤模式。`CONTROL_MESSAGE` 仅用于检查，不会产生业务日志。
- 初始化失败时检查入口和两个模块是否放在同一层级。请求失败时检查 DNS、HTTPS 证书链、网络出口和密钥范围。
- 查看函数的失败与重试情况，保留上游记录。个别日志被拒收时其余的照常写入，错误信息写明被拒条数和原因。模板按来源与事件 ID 生成稳定的日志 ID。重复重放超过去重窗口后仍需对账。

[全部接入方式](10-collectors.md) · [运行与恢复](09-operations.md) · [接口与错误处理](12-api.md)
