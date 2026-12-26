# 浏览器 SDK

只在 HTTPS 页面或本地回环测试页上使用浏览器专用写入密钥。网页访客可以读到它。请为前端单独分配服务、限制来源与速率，并只发送经过筛选的字段。普通后端写入密钥、AI 只读密钥和管理密码不能放到网页上。

## 初始化

1. 在 **数据源** 中选择 **浏览器 SDK**。填入实际网页的来源，例如 `https://shop.example.com`。协议、主机和端口必须匹配，省略页面路径。
2. 在前端项目执行 `npm install https://logs.example.com/console/downloads/cairn-browser.tgz`，将域名换成你的 Cairn 地址。使用支持 ES 模块的构建工具。
3. 将向导生成的浏览器密钥交给下方的 `browserWriteKey`，将服务和地址换成实际值。网页内容安全策略需要允许连接该 Cairn 源。

```js
import { createLogger } from '@cairn/browser';
const logger = createLogger({
  endpoint: 'https://logs.example.com',
  service: 'storefront',
  token: browserWriteKey,
  onError: error => console.warn(error.message)
});
const queued = logger.log('checkout browser check', {fields: {route: 'checkout'}});
if (queued) await logger.flush();
```

## 验证

在允许的来源打开测试页面。确认 `queued` 为真，并在浏览器网络面板查看 `/v1/logs` 的响应。回到 **日志** 选择该前端服务，搜索 `checkout browser check`，核对 `route` 字段。向导从服务端确认收到事件。

## 排查

- 跨域或 403 错误时核对网页来源、浏览器专用密钥及绑定服务。反向代理需要正确转发 OPTIONS 和 POST。
- `log` 返回 `false` 时检查队列容量、单条大小和客户端是否关闭。收到 429 时调整采样与发送频率。
- 页面关闭或切到后台时，SDK 立即发送排队的日志。浏览器只保证约 64 KiB 能在关闭后送达，超出部分可能丢失，重要的业务记录应另由后端保存。禁止主动采集表单内容、Cookie、请求头或会话信息。

[全部接入方式](10-collectors.md) · [运行与恢复](09-operations.md) · [接口与错误处理](12-api.md)
