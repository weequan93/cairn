# Docker 容器日志

使用 Cairn 提供的 Compose 配置，从明确选择的容器采集标准输出与错误输出。需要受控的 Docker 主机、Compose、持久卷和容器可访问的 Cairn HTTPS 地址。此配置挂载 Docker 套接字，请事先审核访问权限。

## 配置采集

1. 在 **数据源** 中选择 **Docker**。令牌绑定到一个服务。向环境注入 `CAIRN_URL`、`CAIRN_SERVICE` 和 `CAIRN_WRITE_TOKEN`，保留写入令牌的私密性。
2. 在要采集的应用服务下加入下面的标签并使它在运行中的应用容器上生效。不要给 Cairn 或 Vector 自身加采集标签。
3. 下载采集配置并启动采集器。Compose 会将令牌作为 secret 提供给容器。

```yaml
labels:
  cairn.collect: "true"
```

```sh
curl -fsSL "$CAIRN_URL/console/downloads/cairn-vector.tar.gz" | tar -xz
docker compose -f cairn-vector/compose.yaml up -d
docker compose -f cairn-vector/compose.yaml ps
docker ps --filter label=cairn.collect=true
```

## 验证

让带标签的应用向标准输出写入 `checkout docker check`。在 **日志** 按绑定服务搜索该消息并核对容器信息。查看采集器的最近输出。

```sh
docker compose -f cairn-vector/compose.yaml logs --tail 30 vector
```

## 排查

- 容器内的 `127.0.0.1` 指向采集容器自身。核对服务域名、路由、TLS 证书链和端口。
- 检查应用是否只写本地文件。只写文件时可改用[文件采集](connect-server.md)。
- 多个服务要用互斥的采集范围，避免将不同应用标到同一服务或重复上报。
- HTTP 输出默认用内存缓冲及重试。需要独立磁盘队列时可在启动前设置 `CAIRN_VECTOR_BUFFER=disk`，请先阅读[交付与延迟说明](10-collectors.md)。Docker 日志源采用尽力交付，保留上游历史副本以便核对缺口。

[全部接入方式](10-collectors.md) · [运行与恢复](09-operations.md) · [接口与错误处理](12-api.md)
