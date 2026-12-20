# 外部验收清单与证据模板

本文把当前工作区无法替代的外部验收整理成可执行模板。模板只包含占位符，不包含真实地址、密码、令牌或生产日志。复制前请把 `{{...}}` 替换为测试环境值，并把结果写入独立的证据目录。

本仓库当前为 Private。匿名 `raw.githubusercontent.com` 地址会按 GitHub 规则返回 404。拥有仓库读取权限的验收人员应先完成 `gh auth login`，再运行 `python3 scripts/download_external_validation.py --repo weequan93/cairn --ref main`。脚本通过 GitHub Contents API 下载并校验 11 个文件的 Git blob SHA。不要把认证 token 写入命令输出。

## 使用规则

1. 从 `docs/external-validation/env/validation.env.example` 复制环境变量模板到受保护的位置。
2. 只在临时测试租户、测试 bucket、测试 namespace 和测试 webhook 上运行。
3. 每个项目使用独立证据目录，例如 `evidence/2026-12-20-arm64-host-a`。
4. 保存命令、版本、摘要和退出状态。不要保存密码、令牌、完整日志或完整生产事件。
5. 运行完成后撤销临时凭据并删除测试资源。

## 项目总览

| 编号 | 验收项目 | 必要外部条件 | 入口模板 | 通过证据 |
| --- | --- | --- | --- | --- |
| A | 实体 Linux ARM64 | 真实 ARM64 Linux 主机和 SSH | `commands/arm64-host.sh` | 写入、查询、重启、升级、备份恢复结果一致 |
| B | Kubernetes 与 Vector | 可写测试集群、Helm、Cairn HTTPS endpoint | `commands/kubernetes-live.sh` | 两架构 Ready、重放无丢失无重复 |
| C | 真实对象存储 | HTTPS S3/R2 bucket 和最小权限凭据 | `commands/object-storage.md` | 冷读、Range、压实、删除、故障恢复一致 |
| D | 共享文件系统故障切换 | 两节点真实 NFS/云文件系统 | `commands/shared-lease.md` | 唯一 writer、旧 epoch 拒绝、RPO/RTO 可记录 |
| E | 生产等价成本基线 | 30 天等价流量、账单和对象指标只读权限 | `commands/cost-baseline.md` | 每日样本与账单可勾稽 |
| F | OIDC SSO | 测试 issuer、client、用户和租户 claim | `commands/oidc-sso.md` | 正常登录和负面校验通过 |
| G | 告警 Webhook | 可返回成功、失败和超时的测试 endpoint | `commands/alert-webhook.md` | firing/resolved、签名和重试可核对 |
| H | 浏览器与部署兼容性 | 目标浏览器、代理、TLS 和触屏设备 | `commands/browser-deployment.md` | 登录、回调、上传、搜索和升级流程通过 |

## 证据目录

每个项目复制 `evidence/evidence-index.json.example`，将 `status`、时间、主机摘要、命令退出码和结果文件路径补齐。推荐目录结构如下：

```text
evidence/<run-id>/
  evidence-index.json
  environment-summary.txt
  commands.txt
  results/
  metrics/
  screenshots/       # 只放脱敏截图，可选
```

证据索引只记录摘要和文件哈希。不要把以下内容写入证据目录：`CAIRN_*SECRET*`、访问令牌、管理员密码、OIDC client secret、完整日志正文、用户标识或账单明细中无关的业务信息。

## A. 实体 Linux ARM64

要求一台真实 ARM64 Linux 主机。执行 `commands/arm64-host.sh` 前设置 `ARM64_HOST_EVIDENCE_DIR` 和已下载的 `linux-arm64` 归档路径。升级测试还需要可信的旧版本二进制。

通过条件是 `uname -m` 为 `aarch64`，版本和校验通过，写入总数、Trace、原文和 `verify` 结果在重启、升级和恢复后保持一致。

## B. Kubernetes 与 Vector

要求可创建临时 namespace 的测试集群、Helm 3、`kubectl` 和 Cairn HTTPS endpoint。目标 namespace 中预先创建只读引用的写入 token Secret。执行 `commands/kubernetes-live.sh`，保存节点架构、DaemonSet、Pod replacement 和 Vector 日志摘要。

通过条件是 amd64 和 arm64 渲染与部署均通过，接收端恢复后磁盘队列清空，事件无重复和丢失。

## C. 真实对象存储

要求 HTTPS S3、R2 或兼容服务的临时 bucket、独立前缀和最小权限访问密钥。把凭据放在受保护的环境文件中，执行 `commands/object-storage.md` 中的写入、冷读、Range、压实、删除、备份、恢复和故障注入步骤。

通过条件是对象前缀没有越界，阻断上传或读取时不会确认未持久化数据，恢复后的 Trace 和原文一致。

## D. 共享文件系统故障切换

要求两个独立节点挂载同一个真实 NFS 或云文件系统，并能停止、恢复服务及模拟短暂网络分区。两个节点使用同一专用 `-lease-file`。执行 `commands/shared-lease.md`，记录挂载参数、租约 TTL、接管耗时、RPO、RTO 和 `verify` 结果。

通过条件是每个 epoch 只有一个 writer，旧 epoch 的提交被拒绝，接管后的 WAL 可校验，已知 Trace 只出现一次。

## E. 生产等价成本基线

要求至少 30 天的等价事件大小、服务比例、查询比例、归档读取、备份和副本负载。每天保存脱敏 `workload_bytes` 样本，使用 `scripts/cost_baseline.py --aggregate` 汇总，并与对象指标和云账单核对。

通过条件是事件数、错误率、查询延迟、恢复结果和费用记录能够相互勾稽，并明确区域、折扣和税费假设。

## F. OIDC SSO

要求测试 issuer 的 discovery、授权、token 和 JWKS endpoint，测试 client、redirect URI、用户和租户 claim。执行 `commands/oidc-sso.md`，不要把 client secret 写入证据。

通过条件是授权码登录、issuer/audience/nonce/时间校验、JWKS 轮换、租户映射和角色隔离均通过，错误 issuer、错误 audience、过期 code 和错误 nonce 均被拒绝。

## G. 告警 Webhook

要求专用 HTTPS endpoint，能返回 2xx、4xx、5xx 和超时，并能核验 HMAC-SHA256 签名。执行 `commands/alert-webhook.md`，保存请求摘要和服务端事件状态，不保存 webhook secret。

通过条件是 firing、resolved、冷却、签名、失败重试和最终状态均可核对。

## H. 浏览器与部署兼容性

要求目标用户使用的 Safari、Chrome/Chromium、Firefox、Edge、真实触屏设备，以及目标反向代理、TLS 证书链、容器运行时或托管平台。执行 `commands/browser-deployment.md`，记录版本和脱敏截图。

通过条件是登录、OIDC 回调、响应式布局、移动键盘、上传、搜索、删除、权限、TLS、代理和升级回滚流程通过。

## 完成判定

只有当每个项目的证据索引为 `passed`，且外部凭据已撤销、测试资源已删除、证据已脱敏，才可把该项目标为完成。缺少真实设备、真实集群、真实对象存储或账单对账时，应保持 `blocked_external`，不能用本地容器结果替代。
