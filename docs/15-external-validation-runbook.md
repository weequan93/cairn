# 外部环境验收 Runbook

本文用于实体设备、真实集群和生产等价环境。每次执行都应在独立目录保存命令输出和 JSON 结果，禁止保存密钥、密码或完整生产日志。

## 实体 Linux ARM64

在目标主机下载 `linux-arm64` 归档后执行 `sha256sum -c cairn-0.2.3-linux-arm64.tar.gz.sha256`、`tar -xzf ...`、`make platform-preflight ARCHIVE=... DATA_DIR=/var/lib/cairn REQUIRE_PLATFORM=linux-arm64`。随后用独立数据目录完成 `./cairn version`、启动、NDJSON 写入、时间窗查询、重启、`verify`、`backup` 和恢复目录查询。保存 `uname -a`、`ldd --version`、磁盘类型、峰值内存、启动耗时和恢复耗时。通过条件是已知 Trace、原文、事件总数和校验结果在重启、升级和恢复后保持一致。

## Kubernetes 与 Vector

准备可写测试服务的 HTTPS endpoint 和只读引用的 token Secret。执行 `KUBE_CONTEXT=... make k8s-live K8S_ENDPOINT=https://... K8S_SECRET=... K8S_NAMESPACE=cairn-live`。脚本会检查 context、Secret key、Helm 安装、DaemonSet Ready、节点架构和 Pod 重启后的 Ready replacement，并默认清理自身资源。双架构集群应分别执行 `helm template` 并保存 `kubectl get nodes -o json`、Pod 状态和 Vector 日志摘要。通过条件是无权限错误、无重复日志、无丢失日志，且接收端恢复后磁盘队列清空。

## 真实对象存储

创建临时 bucket、前缀和最小权限凭据，使用 HTTPS 与独立测试租户。执行写入、冷读、Range 读取、压实、删除、备份、恢复和 `verify`。人为阻断一次上传和一次读取，保存请求计数、传输字节、对象字节和错误摘要。通过条件是错误可诊断、未持久化数据不会被确认、恢复后的 Trace 和原文一致、对象前缀没有越界，删除回执可重试。

## 共享文件系统故障切换

让两个节点使用同一 `-lease-file`，并记录挂载参数。并发写入后停止持有租约的节点，等待 TTL 过期，让候选节点接管，再恢复旧节点尝试写入。模拟短暂网络分区、重复批次和陈旧 epoch。保存接管耗时、RPO、RTO、`verify` 输出和已知 Trace 查询。通过条件是每个 epoch 只有一个写入者，旧 epoch 提交被拒绝，WAL 恢复通过且 Trace 只出现一次。

## 生产等价成本基线

按实际事件大小、服务比例、查询比例、归档读取、备份和副本因子运行至少 30 天等价负载。每天保存 `scripts/local_soak.py` 或生产采集器生成的样本，用 `scripts/cost_baseline.py --aggregate` 汇总。分别记录写入、查询、归档、网络、备份和副本字节，并与对象存储指标和云账单按区域、折扣、税费假设对账。短期容器结果只能作为开发基线。
