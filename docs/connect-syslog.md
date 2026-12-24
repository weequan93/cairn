# Syslog 设备接入

Cairn 可接收 UDP、按换行或长度分帧的 TCP 和 TLS 流。设备不会在每条消息上发送 Bearer 头。请将接收器放在受控网络，按来源限定设备，并优先使用 TLS。

> 接收器在 Cairn 服务端配置，只有自部署的运营方可以启用。使用托管服务时，请在本地用 Vector 等转发器接收 Syslog，再通过 [HTTP](connect-http.md) 发送。

## 启用接收器

1. 在 **数据源** 中选择 **Syslog**，创建此组设备专用的写入密钥。将密钥保存到服务端受保护的文件中。
2. 先在本机通过 TCP 验证。停止原有 Cairn 进程，在原工作目录用相同的数据目录和其他配置启动。下面的文件路径请替换为真实路径。
3. 外部设备需要配置可访问的监听地址、`syslog_peers` CIDR 白名单、证书和 `syslog_tls` 端口。检查防火墙和设备时钟。

```sh
export CAIRN_SYSLOG_TOKEN_FILE='/run/secrets/cairn-syslog'
export CAIRN_SYSLOG_TCP=5514
./cairn
```

## 验证

在同一台机器的另一个终端发送一条包含当前 UTC 时间的测试消息。在 **日志** 中按该服务搜索 `checkout syslog check`，核对级别、原文与来源 IP。

```sh
python3 - <<'PY'
import datetime, socket
now = datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
line = f"<14>1 {now} router checkout 42 ID47 - checkout syslog check\n"
with socket.create_connection(("127.0.0.1", 5514), timeout=5) as conn:
    conn.sendall(line.encode())
PY
```

## 排查

- 连接失败时检查服务启动日志、实际监听端口、TLS 模式和来源白名单。
- TCP 发送后没有结果时检查换行符或长度前缀、服务器密钥与允许的服务。
- 设备发送成功不表示写入已持久化。UDP 可能丢包。需要逐批回执时建议通过本地转发器接入 HTTP。

[全部接入方式](10-collectors.md) · [运行与恢复](09-operations.md) · [接口与错误处理](12-api.md)
