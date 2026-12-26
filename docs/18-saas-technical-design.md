# SaaS 版技术设计

对应需求见 [SaaS 版需求](17-saas-requirements.md)。扩展控制面的已有实现见[扩展平台路线](14-scale-and-platform-roadmap.md)。

## 阶段

| 阶段 | 内容 | 状态(2026-12-23) |
| --- | --- | --- |
| 1 | 租户隔离 | 已完成 |
| 2 | 权限、账号与组织 | Cairn 侧已完成;Cognito 尚未开通和联调 |
| 3 | 套餐、Stripe、运营后台 | 套餐、支付和运营后台已实现;尚未对接真实 Stripe |
| 4 | AWS 部署、备份恢复演练、监控 | 未开始 |

建设顺序:阶段 1 收尾 → 权限 → 登录与注册 → 套餐与支付 → 部署。每一步单独提交、单独通过测试。

## 阶段 1:租户隔离

已修复:合批与去重、留存、审计、额度与单价权限、删除、查询缓存、解析样本、合并与重写文件、会话撤销、告警地址、查询槽位。测试见 `tenant_*_test.go`、`webhook_test.go`、`slots_test.go`。

随后补齐:

- **对象路径按租户区分**:非默认租户的文件写到 `segments/<批次>/tenant=<租户>/service=...`,归档对象键为 `tenant=<租户>/service=...`;默认租户和已有文件路径不变。`rebuild` 从路径得出租户并重建组织记录,路径里没有租户的文件归默认租户。
- 两个租户遍历 NDJSON、文本、OTLP(HTTP 与 gRPC)、Bulk、Loki、Syslog 写入,以及 HTTP 查询和全部 MCP 工具(`tenant_entries_test.go`)。
- `/metrics` 对外监听且未配置令牌时关闭;查询的租户为空时只看默认租户。

限制:在本次改动之前写入的非默认租户文件,路径里没有租户,`rebuild` 会把它们归入默认租户。正式开放前不应存在这样的数据。重建不恢复成员、密钥和订阅。

## 阶段 2a:权限

已实现:能力表在 `permissions.go`,逐角色逐接口测试在 `permissions_test.go`,新增接口未声明角色会使测试失败。`billing` 和 `org_close` 两项已定义,对应接口在阶段 3 和账号注销时加入。

按能力判断,一处定义:

```
能力          viewer operator admin owner
read             ✓       ✓      ✓     ✓
download                 ✓      ✓     ✓   下载检索结果
ingest_config            ✓      ✓     ✓   数据源、写入密钥、解析、告警
usage_read               ✓      ✓     ✓
read_keys                       ✓     ✓   AI 只读、人工查询密钥
data_policy                     ✓     ✓   留存、删除
audit_read                      ✓     ✓
members                         ✓     ✓   不含所有者
owners                                ✓
billing                               ✓
org_close                             ✓
```

- 每个接口声明所需能力,替换现在的 `admin bool`;控制台按会话返回的能力列表决定导航和按钮。界面隐藏不作为权限控制。
- 密钥接口按密钥类型判断能力。
- 平台能力单独判断,不属于任何组织角色。
- 新建组织不再自动把本地 `admin` 加为所有者;创建者本人是所有者。
- 测试:对每个接口和每个角色各发一次请求,按上表核对放行或 403。

## 阶段 2b:登录与注册

### 身份服务

用 **Amazon Cognito**(与数据同在 AWS)作为唯一的 OIDC 提供方,接 Google、Apple 和邮件一次性验证码。Cairn 不保存密码,现有 OIDC 代码可直接使用。

- 邮件验证码属于无密码登录,需要在用户池开启 "Email message one-time password",功能套餐不低于 Essentials,发信走 Amazon SES(SES 需申请移出沙箱)。开启后,开了 MFA 的用户不能用验证码作为首要方式。
- 费用:第三方资料显示 Essentials 每月前 1 万活跃用户免费,之后约每人 $0.015,邮件另计。上线前按 AWS 官方价格页核对。
- 配置沿用现有 `oidc` 段:issuer 为用户池地址,audience 和 client_id 为应用客户端 ID。
- 登录页三个按钮,分别带 `identity_provider=Google`、`SignInWithApple`、`COGNITO` 跳转。
- 同一邮箱多种方式:用户池注册前触发器按**已验证**邮箱关联身份。未验证邮箱绝不关联,否则可被用来接管账号。 触发器在 `deploy/cognito/pre_signup.py`,只用模拟用户池测试过;上线前要在真实用户池验证三点:关联到联合账号时目标账号的写法、Cognito 拒绝时回调带回 `state`、首次关联后再点一次能登录。

### Cairn 侧改动

以下已实现,用模拟身份服务测试(`signup_test.go`),尚未接真实 Cognito。

- 配置 `oidc.signup`:`off`(默认,成员手工维护)、`invite`、`open`。后两种要求 `email_verified`,未验证则拒绝。
- 新表 `users(subject, email, created_at, last_login_at)`;成员关系仍以 `subject` 为键,界面显示邮箱。
- 新表 `invitations(id, tenant_id, email, role, token_hash, invited_by, expires_at, accepted_at, revoked_at)`。接受时要求令牌有效**且**登录邮箱一致。配置发信后 Cairn 通过 SMTP 代发邀请链接(`mail.go`),否则由管理员自行转发。Apple 的"隐藏邮箱"会给出中转地址,登录页要说明需用受邀邮箱。 受邀人也可以拒绝(`declineInvitation`),按已验证邮箱匹配。
- 开启注册后,`PUT /members/{subject}` 只能修改已有成员(否则 `INVITE_REQUIRED`):未经同意的成员关系会改变对方下次登录进入的组织。例外是平台管理员为没有所有者的组织指定第一位所有者。
- 所有者都无法登录时由 `assignOwner`(`owner_recovery.go`)补救:只要有未封禁的所有者在 30 天内登录过就拒绝,避免运营方借此进入客户组织;已有成员直接升级,其他人走邀请并由本人接受。运营方发出的邀请不检查席位,否则席位已满的组织无法恢复。
- 登录后:从邀请链接进来则接受;没有链接时,控制台列出发给该邮箱的邀请,由本人点击加入;没有任何组织则进入创建组织页;多个组织则可切换。切换时签发新会话。
- 创建组织:限速,每账号最多 3 个 Free 组织。
- 单点登录会话存目录库(只存会话 ID 的摘要),重启不登出。本地密码账号的会话仍只在内存。全实例的会话满了以后,由占用最多的账号让出(`makeRoom`),不会让别人登录不了。登录后回到原来的页面(`sessionStorage`);邮件里的链接用 `?org=` 指明组织,控制台据此切换。
- 退出时同时跳转 Cognito 的登出地址。

## 阶段 3:套餐与支付

### 模式

固定月费订阅加硬额度,超额不计费。因此**不需要 Stripe 的用量计量接口**,只用订阅。

### 数据

- `plans`(代码内常量,`plans.go`):写入字节、查询次数、最长留存、成员数、是否含告警。
- `subscriptions(tenant_id, plan, status, stripe_customer_id, stripe_subscription_id, period_end, past_due_since, cancelling, keep_days, keep_until, checked_at, checkout_at)`。只有注册创建的组织有记录,有记录才按套餐限制。
- `stripe_events(id, type, received_at)` 用于去重。
- `usage_months(tenant_id, month, metric, quantity, last_at)`:由 `usage_events` 上的触发器累加,额度检查、套餐页、账单和运营页都读它,不再汇总全部明细。
- 限额在检查时由套餐实时计算,不回写 `tenant_quotas`,因此欠费、到期等随时间变化的状态不需要定时任务。限制项:写入字节、查询次数、留存天数、成员数、告警。
- 额度周期:所有组织按 UTC 自然月。按订阅周期计量留作后续。
- 留存缩短(降级、取消、长期欠费)后,原天数再保留 7 天。

### 接口

| 接口 | 作用 |
| --- | --- |
| `POST /api/v1/billing/checkout` | 所有者。创建 Stripe Checkout 会话并返回跳转地址 |
| `POST /api/v1/billing/portal` | 所有者。返回 Stripe 客户门户地址 |
| `POST /api/v1/billing/stripe` | Stripe 回调。无会话,校验签名和时间戳,按事件编号去重 |

处理事件:`checkout.session.completed`、`customer.subscription.created`、`customer.subscription.updated`、`customer.subscription.deleted`、`invoice.paid`、`invoice.payment_failed`。状态以回调内容重新向 Stripe 查询为准,不依赖事件到达顺序。

一个组织同时只有一个可付款的页面,编号存在 `subscriptions.checkout_id`。新建付款页或注销组织前先处理上一个:未付款则让它过期,已付款则立即同步订阅,不等回调。Stripe 拒绝过期时不建新页面。

价格 ID 在配置文件 `stripe.prices` 中,停售的旧价格在 `stripe.old_prices`(价格 ID 到套餐)中。遇到未配置的价格时照常同步状态,套餐依次取现有套餐、付款时写入订阅的 `metadata.plan`、Free;价格 ID 记入 `subscriptions.unknown_price`,每小时复查,平台运营页列出。降级前由门户自身确认;生效后的留存宽限和欠费由 Cairn 提醒。

对账(`reconcile.go`):回调可能丢失,后台按 `checked_at` 和 `checkout_at` 主动查询 Stripe,有效订阅每 24 小时、周期已结束的每小时、未完成的付款页两天内每 10 分钟。每轮最多 50 个,遇到故障停止本轮,出错的那个 10 分钟后重试。

Stripe 不认识的订阅(例如换了账号或模式)记入 `subscriptions.missing_since`,每小时复查,重新找到即清除。期间套餐不变,所有者可以立即重新购买;连续 7 天找不到则改为免费套餐,日志再按 7 天留存宽限处理。平台运营页显示数量,因为多半是密钥配错。Stripe 不认识的客户编号在购买时自动弃用。

### 提醒与暂停

- 提醒(`notices.go`):`notices(tenant_id, kind, period, created_at, mailed_at)` 记录每种提醒,`period` 为月份加额度、扣款失败时间或留存宽限的截止时间(`retention_shorter`),因此同一原因每位所有者只收一封邮件(`told` 记录已收到的人)。写入密钥到期前 7 天的提醒(`key_expiring`)和旧密钥停用提醒(`key_retiring`)以密钥 ID 为 `period`。发送失败按 `attempts`、`mail_at` 逐次拉长间隔,最多 6 次。写入被拒时直接记录"已用完",因为超限的整批不计入用量,单看合计判断不出。
- 暂停(`suspension.go`):`subscriptions.uncollected_id` 记录已停止收款的订阅,与组织状态不一致时每分钟对账一次,Stripe 故障不妨碍暂停。

密钥通过 `CAIRN_STRIPE_SECRET_KEY`、`CAIRN_STRIPE_WEBHOOK_SECRET`(或 `_FILE`)提供,不写入配置文件和日志。先全部在测试模式开发。

现有的按单价计费页面(`billing.go`)保留给运营方做成本核算,不向客户显示。

## 组织注销

已实现(`closure.go`,测试 `closure_test.go`):组织状态 `active → closing → closed`,记录在 `closures` 表。注销立即停用并撤销邀请,订阅设为到期不续(撤销时恢复续费,但注销前用户已自行取消的订阅保持取消);7 天后立即取消订阅、让文件退役、由现有回收流程删除本地文件和归档对象,全部删完后从审计文件中移除该组织的行(`removeAudit`),再清目录记录并写完成记录。注销后由 `closure_mail.go` 给每位所有者发一封邮件,`closures.told` 记录已收到的人,失败的重试间隔从 10 分钟逐次加倍、最长一天,直到开始删除。任一步失败下一分钟重试;开始删除后不能撤销。

缺口:备份和对象旧版本靠部署配置在 30 天内过期;注销前已打开的 Stripe 付款页若之后付款,会扣一次款,订阅在清除时取消;完成记录只在控制台显示,不发邮件。

个人退出组织与账号注销在 `account.go`(测试 `account_test.go`)。缺口:身份服务中的用户需运营方手工删除。

## 阶段 4:AWS 部署

首发单节点,区域 `ap-southeast-1`。

| 组件 | 做法 |
| --- | --- |
| 计算 | 一台 EC2,容器运行 Cairn;前面用 ALB 终止 TLS,`trusted_proxies` 填 ALB 子网 |
| 本地数据 | 独立 EBS 卷;另一块卷放 WAL 副本;定时快照 |
| 归档 | S3 桶:禁止公开访问、默认加密、只允许该实例访问 |
| 凭证 | 归档用实例角色临时凭证(`CAIRN_S3_CREDENTIALS=role`,已实现,尚未在真实 AWS 上验证) |
| 邮件 | Amazon SES 或 SendGrid,走 SMTP(已实现,尚未用真实账号发过) |
| 监控 | `/metrics` 仅内网抓取;积压、写入失败、磁盘、5xx 告警 |
| 备份 | 目录库和归档定期备份,按月做一次恢复演练 |
| 出网 | 安全组限制出网,作为告警 Webhook 地址检查之外的第二道防线 |

写入先接收正文再占用处理名额(`writes.go`):正文内存每组织 16 MiB、全实例 192 MiB;有多个组织时,每个组织最多占一半处理名额。攻击者仍可用十几个组织一起占满接收内存,需要靠暂停组织处理。

OTLP/gRPC 注册为流式方法(`listeners.go`),线上格式不变:普通方法在正文全部进入内存后才调用处理函数,流式方法可以先验证密钥、占用同一份正文内存额度,再接收正文。流控窗口固定,限制验证前到达的数据量。

告警邮件(`alert_mail.go`)每个事件在 `alert_mails` 占一行,先认领再发送,避免重复;收件人只取本组织未被封禁的所有者和管理员(`notBanned`,其他通知邮件共用),逐人记录是否送达(`sent_to`)。告警事件和待发的 Webhook、邮件在同一事务写入,进程中断后由重试补发;每个组织的邮件单独发送,不阻塞 Webhook。单条规则最多用每日额度的一半,按事件开始时计算,同一事件的收件人不会只收到一部分。

告警是否结束由 `alert_rules.quiet_since` 判断:数值恢复正常时记下时间,再次越限或回到两个阈值之间则清零,持续满 `alertCalm`(10 分钟,冷却更短时取冷却)才写入结束事件。修改规则时清零。

告警任务先读完规则再逐个组织并行评估(`alertRound`):目录库只有一个连接,遍历结果时再查询会死锁。慢的 Webhook 只拖慢自己的组织。Webhook 的重试间隔由 `alertWait` 按已尝试次数给出,是否还会重试由 `alertRetried` 一处判断,告警记录和运营页共用。

目录库的每份备份都带 `snapshot_taken`(备份时间),正在使用的目录库没有这一项。启动后看到它就说明这是恢复出来的目录库,`findSubscriptions` 据此补登记备份之后的订阅,完成后删除该项。

全局维护锁只在修改目录时短暂持有。删除预估、规则样本和回测占用本组织的查询名额并固定文件(`pins`),不占维护锁;删除在扫描后才取锁,并重新核对文件。编译后的解析规则按原文缓存(`ruleCache`),编译时不占目录库连接。

后台维护为所有组织共用,因此:

- 单个文件读写失败时记下并跳过(`trouble.go`),1 至 30 分钟后重试,其余文件照常合并、上传和备份目录。对象存储本身不可用时仍整轮重试。
- 重写和上传的时限随文件大小增加,每一步单独计时;一轮内处理约 20 秒后不再开始新文件,先完成上传和备份。有人等待确认删除或留存时也提前让出。
- 去重窗口按组织保存(`recent_by_tenant`),内存中最多约 100 万个指纹,超出时先移出最久未用的组织,需要时再从目录读取。旧版共用的 `recent` 表继续参与判断,新到 50,000 个指纹后清空。
- 一次提交最多 64 个服务与小时分区、4,096 条、8 MiB。单个请求解析后最多 65,536 条、32 MiB(`maxEntries`、`maxExpanded`),超出单次提交的批次由 `split`(`batch.go`)拆开依次提交,没有 ID 的日志按请求键(没有时取内容摘要)和行号生成 ID,重发时逐条识别,这种 ID 不计入写入用量。Loki 采集端遇到 4xx 会丢弃整批,所以推送中无效的 Trace ID、服务名和编码就地修正,原值留在属性里。
- 迟到、历史导入、需拆分为 3 次以上或涉及 16 个以上分区的批次由 `longWrites`(`writes.go`)安排:交还普通写入槽位,每次提交前按组织轮流取得写入权,总内存上限 128 MiB,每个组织最多占用剩余量的三分之一。等候超过 10 秒或总时长超过 25 秒时返回 429,重发后继续。没有请求键且没有事件时间的批次重发后无法识别,所以开始后会一直写完。
- 每个组织最多 500 个服务名(`maxServices`),因为每个服务每小时至少产生一个文件。超出的名称归入 `other`。
- 写入额度先预留再写入,写入期间不持有额度锁,所以同一组织的小请求可以合写。只因其他进行中的请求而可能超额时返回 429 `RATE_LIMIT`,稍后重试即可。

采集器文件(`downloads.go`)打包进可执行文件,由 `/console/downloads/` 免登录提供:采集主机没有控制台会话,文件中也没有机密。Syslog 接收器需在服务端配置,只对运营方组织显示。

限制:只有一个写入节点;节点故障时靠恢复流程,可用性承诺以演练结果为准。查询槽位 2 个,容量上限需在开放注册前压测确定。容量不足时按组织分到多个实例。

控制台内置手册免登录即可访问,因此只收录接入手册、API 与 MCP 和各接入场景页(`scripts/build_docs.py` 中的白名单,`manual_test.go` 检查);设计、运维和评审文档不进入可执行文件。官网 `site/docs` 仍生成全部文档,公开部署官网前需另行决定。
