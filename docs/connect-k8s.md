# Kubernetes 采集

使用 Cairn 提供的 Helm Chart 安装 Vector DaemonSet。需要 Linux 节点、kubectl、Helm、目标命名空间和 Pod 可以访问的 Cairn HTTPS 地址。安装前请审核集群上下文、RBAC、主机日志目录和缓冲目录权限。

## 准备与部署

1. 在 **数据源** 中选择 **Kubernetes**，例如服务 `payments`。用密钥管理工具保存写入密钥。将密钥原文写入只有操作者可读的本地文件 `/run/secrets/cairn-write`，末尾不加换行。
2. 以下示例使用已有的 `observability` 命名空间，部署名为 `cairn-agent`。先核对上下文与地址，下载 Chart，创建独立 Secret，检查模板。若已配置 Secret，可直接引用其名称。
3. 将标签 `cairn.collect=true` 加入接入应用的 Pod 模板。确认渲染结果后，将 `helm template` 改为 `helm upgrade --install`，保留命名空间和参数。

```sh
kubectl config current-context
kubectl -n observability create secret generic cairn-write --from-file=token=/run/secrets/cairn-write
curl -fsSLO https://logs.example.com/console/downloads/cairn-agent.tgz
helm template cairn-agent cairn-agent.tgz -n observability \
  --set-string endpoint=https://logs.example.com \
  --set-string service=payments --set-string existingSecret=cairn-write
```

## 验证

```sh
kubectl -n observability rollout status daemonset/cairn-agent-vector
kubectl -n observability get pods -l app.kubernetes.io/instance=cairn-agent
```

让带标签的 Pod 输出一条 `checkout pod check`，在 **日志** 中选择相应服务并搜索，核对命名空间与 Pod 名称。

## 排查

- 未调度时检查 Linux 节点选择、污点、资源限制、主机路径与准入策略。
- 没收到数据时检查 Secret 是否位于相同命名空间，键名是否为 `token`，以及选择器是否匹配 Pod。
- 每个发布实例使用一个服务和一套互斥的 `podSelector`。变更密钥后重新加载采集器并验证。
- 默认内存缓冲可处理部分下游中断。需要节点磁盘队列时可设置 `--set bufferType=disk`，请先阅读[交付与延迟说明](10-collectors.md)。日志源采用尽力交付，节点丢失或快速轮转仍可能产生缺口。

[全部接入方式](10-collectors.md) · [运行与恢复](09-operations.md) · [接口与错误处理](12-api.md)
