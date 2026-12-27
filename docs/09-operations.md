# 运行与恢复指南

Cairn 0.2.3 把控制台、日志写入、检索、SQLite 目录、DuckDB 和 MCP 放在同一个进程中。一个项目只运行一个写入实例。默认用本地磁盘，接入对象存储后仍须保留本地数据目录。

## 第一次运行

已有对应平台的压缩包时，先核对配套的 SHA-256 文件，解压后进入目录并以普通用户运行 `./cairn`。Linux 可执行文件使用 Debian 13 的 glibc 与 libstdc++。从源码执行 `make package` 可在 `dist/` 生成本机压缩包与校验文件。使用 Docker 的 `make package-linux` 可生成对应 Docker 主机架构的 Linux 包。升级时先停止服务并备份数据，将新程序指向原有的持久化数据目录。

在 macOS 或 Linux 上安装 Go 1.26 或更新版本、C/C++ 编译器和系统开发头文件。保持 CGO 开启。从仓库根目录执行以下命令。

```sh
make build
./cairn serve -config deploy/config.example.json
```

也可以直接执行 `go build -o cairn .` 和 `./cairn`。默认监听 `127.0.0.1:4318`。打开本机 `http://127.0.0.1:4318/console/`，账号为 `admin`。首次在回环地址运行且没有注入密码时，程序生成随机密码，写入权限为 `0600` 的 `data/admin.password`。可用本机文本编辑器打开，避免在共享终端显示密码。停止进程用 Ctrl+C 或 SIGTERM。

首次登录后，从概览添加 HTTP 数据源，选定服务和环境，保存写入密钥，再发送测试日志。收到首条日志后进入日志页，点击一行查看字段和 Trace。向导中的测试按钮会产生真实日志。访问 `site/app/` 只能看到原来的独立演示。

```sh
curl -fsS http://127.0.0.1:4318/healthz
curl -fsS http://127.0.0.1:4318/readyz
./cairn version
./cairn help
./cairn help upload
```

首次运行不需要模型、数据库服务器或云账号。控制台的字体、脚本和接入手册都随可执行文件提供；本指南只在代码库和 `site/docs` 中。更多步骤见[接入手册](10-collectors.md)和[API 与 MCP](12-api.md)。

## 容器

从仓库根目录运行。请在同一个终端会话中保存管理员密码，长期部署改用密钥管理工具。

```sh
export CAIRN_ADMIN_PASSWORD="$(openssl rand -hex 24)"
docker compose up --build
```

示例将服务发布在宿主机回环地址，容器采用只读根文件系统、非 root 用户、持久化数据卷、1 个 CPU 和 1 GiB 内存限制。容器内显式允许明文 HTTP，仅适合隔离的本机测试。`docker compose down` 保留卷。不要给这个命令加 `-v`，否则会移除数据卷。容器内的数据目录为 `/var/lib/cairn`，宿主机挂载目录要允许 UID 65532 写入。

将服务开放给其他机器前，配置 TLS 或在受控网络内由反向代理终止 TLS。只开放确实需要的入口。对外配置 `public_url` 时使用实际访问的 HTTPS 源地址，代理需保留原始 Host 并转发 `/console/`、`/api/v1/` 及所用协议的根路径。服务采用根路径部署。代理和负载均衡器需要允许相应请求体大小及流式 HTTP。不要把调试环境中的明文参数带到公网。

服务前面有反向代理或负载均衡器时，必须设置 `trusted_proxies`，填写代理所在的网段，例如 ALB 所在子网 `["10.0.1.0/24","10.0.2.0/24"]`。不设置时，所有访客都显示为代理的地址，会共用同一份登录限速，审计和密钥使用记录里的来源地址也不准确。开放注册、未配置 TLS 且没有设置此项时，启动日志会给出警告。收到来自内网地址且带有 `X-Forwarded-For` 的请求，而该地址不在列表中时，服务日志和 **平台运营** 页会显示这个代理地址。代理使用公网地址时（例如 CDN 直连本服务）无法自动识别，需要自行核对。Cairn 只在连接来自这些网段时读取 `X-Forwarded-For`，并从右往左跳过受信任的地址，访客自己写入的内容不会被采用。代理要追加而不是照搬这个头，ALB 默认就是追加。应用端口只对代理开放。

## 配置与凭证

优先级从高到低为命令行、环境变量、JSON 文件、内置默认值。`-config` 或 `CAIRN_CONFIG` 选择配置文件，路径相对于工作目录。拼错字段或填写未知字段会导致启动失败。参考 `deploy/config.example.json`，不在 JSON 文件中填写密码、写入密钥或对象存储凭证。

| JSON 字段 | 环境变量 | 说明 |
| --- | --- | --- |
| `data` | `CAIRN_DATA` | 默认为 `./data`，目录需要独占、持久、可写。路径不能含通配符 |
| `wal_mirror` | `CAIRN_WAL_MIRROR` | 可选的 WAL 同步副本目录，建议放在第二块加密磁盘上。默认关闭 |
| `listen`、`port` | `CAIRN_LISTEN`、`CAIRN_PORT` | 监听 IP 和 HTTP 端口，端口 0 表示分配空闲端口 |
| `project`、`environment` | `CAIRN_PROJECT`、`CAIRN_ENV` | 顶栏显示的名称与环境。单项目部署 |
| `public_url` | `CAIRN_PUBLIC_URL` | 向导生成命令使用的源地址，不带路径或查询串 |
| `terms_url`、`privacy_url` | `CAIRN_TERMS_URL`、`CAIRN_PRIVACY_URL` | 服务条款和隐私政策的完整地址，与 `terms_version` 一起配置。设置后在单点登录页显示。开放注册而没有设置时，启动日志会警告 |
| `terms_version` | `CAIRN_TERMS_VERSION` | 条款和隐私政策的版本，例如生效日期 `2026-12-25`。新账号首次登录时，会保存时间、版本、两个地址和来源 IP。内容有实质变化时换新版本：已有账号会在控制台看到更新提示，点击同意后才记录，未同意时仍可使用。注销账号后记录仍保留 |
| `support_contact` | `CAIRN_SUPPORT_CONTACT` | 客户联系运营方的邮箱或网页地址。显示在登录页、使用帮助，以及组织暂停、账号封禁等提示中。开放注册而没有设置时，启动日志会警告 |
| `tls_cert`、`tls_key` | `CAIRN_TLS_CERT`、`CAIRN_TLS_KEY` | 证书链与私钥文件，一起配置。支持 TLS 1.2 及以上 |
| `allow_http` | `CAIRN_ALLOW_HTTP` | 默认关闭。非回环明文 HTTP、gRPC 和明文 Syslog 必须显式放行 |
| `grpc_port` | `CAIRN_GRPC_PORT` | OTLP/gRPC，默认 0 关闭。先验证密钥再接收正文，单批最大 4 MiB，须在 10 秒内传完；繁忙或限流时返回 `UNAVAILABLE`，采集器会重试 |
| `syslog_udp`、`syslog_tcp`、`syslog_tls` | `CAIRN_SYSLOG_UDP`、`CAIRN_SYSLOG_TCP`、`CAIRN_SYSLOG_TLS` | 独立端口，默认都关闭。TLS 端口需要证书 |
| `syslog_peers` | `CAIRN_SYSLOG_PEERS` | 允许的 CIDR 数组。环境变量使用逗号分隔，非回环监听时必填 |
| `trusted_proxies` | `CAIRN_TRUSTED_PROXIES` | 前置代理的 CIDR 数组，环境变量用逗号分隔。只采信这些网段转发的来源地址，HTTP 和 OTLP/gRPC 都适用 |
| `late_minutes` | `CAIRN_LATE_MINUTES` | 迟到阈值，默认 60 分钟。迟到写入、历史回填和大批次按组织轮流提交，不占用普通写入的名额 |
| `audit_days` | `CAIRN_AUDIT_DAYS` | 审计记录保留天数，默认 365，最少 30。填 `0` 表示永久保留 |
| `storage.hot_minutes`、`storage.cache_mb` | `CAIRN_HOT_MINUTES`、`CAIRN_CACHE_MB` | 远端归档后保留的热窗口和额外冷缓存，默认 15 分钟和 256 MiB |
| `assistant.model`、`assistant.endpoint` | `CAIRN_LOCAL_MODEL`、`CAIRN_LOCAL_ENDPOINT` | 可选的本机 Ollama 模型和回环地址 |
| `redact_patterns` | 仅配置文件 | 增加 RE2 脱敏规则，启动时编译，用于 AI 响应和查询审计，也适用于可选的写入脱敏 |
| `redact_on_ingest` | `CAIRN_REDACT_ON_INGEST` | 默认关闭。开启时在解析之后、写入 WAL 之前处理消息与属性值，默认规则见 [HTTP 接口](12-api.md)。已替换的值无法从原文找回 |

凭证用下列环境变量注入，也可改用同名变量加 `_FILE` 指向只读文件。例如 `CAIRN_ADMIN_PASSWORD_FILE=/run/secrets/admin`。同一种凭证只能选一种提供方式。各账号和用途使用不同的随机值。文件末尾的换行会被去除。

| 变量 | 用途 |
| --- | --- |
| `CAIRN_ADMIN_PASSWORD` | 本地管理员。非回环地址必填 |
| `CAIRN_ADMIN_TOTP_SECRET` | `admin` 登录用的动态验证码密钥，base32，至少 16 字节。见「运营账号的二次验证」 |
| `CAIRN_VIEWER_PASSWORD` | 设置后开启 `viewer` 账号，可查全部服务和原文 |
| `CAIRN_WRITE_TOKEN`、`CAIRN_READ_TOKEN` | 可选的全局引导密钥，分别只写和 AI 只读，实例重启时加载 |
| `CAIRN_SYSLOG_TOKEN` | Syslog 接收端代表设备使用的服务端写入密钥。未设置时尝试全局写入密钥 |
| `CAIRN_METRICS_TOKEN` | 设置后 `/metrics` 要求匹配的 Bearer 密钥。未设置时只有回环监听可访问；前面有反向代理时务必设置 |
| `CAIRN_MAIL_PASSWORD` | 发信服务的 SMTP 密码，见「邀请邮件」。同一配置也用来发用量和扣款提醒 |
| `CAIRN_STRIPE_SECRET_KEY`、`CAIRN_STRIPE_WEBHOOK_SECRET` | 在线支付的接口密钥和回调签名密钥，见「套餐与支付」 |
| `CAIRN_S3_ACCESS_KEY`、`CAIRN_S3_SECRET_KEY`、`CAIRN_S3_SESSION_TOKEN` | 对象存储访问密钥、秘密和可选的临时会话令牌 |
| `CAIRN_S3_CREDENTIALS` | 设为 `role` 时使用 AWS 实例角色的临时凭证，不再设置访问密钥 |

控制台密钥独立于引导密钥。使用控制台可配置服务、时间窗、有效期和每分钟速率，轮换、吊销与限额修改即时生效。引导密钥不会出现在管理列表中，变更需更新部署配置并重启。控制台会话空闲 30 分钟或累计 12 小时后过期，重启会使本地密码账号的会话失效，单点登录的会话保留。每个单点登录账号最多同时保留 10 个会话，全实例最多 20,000 个；满了以后，占用最多的账号先退出最久没用的一个，其他人仍能登录。变更部署密码后要重启进程。

供人使用的 `human_read` 密钥可通过 `/v1/query` 读取授权范围内的日志，查询结果可能含敏感原文。`ai_read` 可使用该路径和 `/mcp`，响应应用脱敏规则。两者都不能登录控制台。即使开启写入脱敏，也请勿把敏感信息放进服务名、Trace ID、日志 ID、键名和路由元数据。规则无法识别所有隐私内容，启用前请用脱敏样本验证。

## 单点登录与注册

在配置文件的 `oidc` 段填写身份服务，客户端密钥用环境变量 `CAIRN_OIDC_CLIENT_SECRET` 提供。

```json
{
  "oidc": {
    "issuer": "https://cognito-idp.ap-southeast-1.amazonaws.com/<用户池 ID>",
    "audience": "<应用客户端 ID>",
    "client_id": "<应用客户端 ID>",
    "redirect_url": "https://logs.example.com/api/v1/login/oidc/callback",
    "signup": "invite",
    "providers": ["Google", "SignInWithApple", "COGNITO"],
    "logout_url": "https://<域名>/logout?client_id=<应用客户端 ID>&logout_uri=https://logs.example.com/console/"
  }
}
```

| 字段 | 作用 |
| --- | --- |
| `signup` | 省略或 `off`：成员由管理员手工添加。`invite`：只能按邮箱邀请，对方接受后才加入。`open`：任何邮箱已验证的账号都能创建组织 |
| `providers` | 每项在登录页显示一个按钮，作为 `identity_provider` 传给用户池。省略时只显示一个单点登录按钮 |
| `logout_url` | 退出时同时结束身份服务的会话 |

登录按来源地址限流，IPv6 按 /64 网段计算。记录满 8192 个来源后丢弃较久未用的，不会拒绝新来源。

`open` 会让互联网上的任何人在本实例建组织并写入日志。开放前先确认容量、监控和账单都已就绪。

### 运营账号的二次验证

`signup` 为 `invite` 或 `open` 时，`admin` 登录除密码外还要 6 位动态验证码。

- 未设置 `CAIRN_ADMIN_TOTP_SECRET` 时，首次启动在数据目录生成 `admin.totp`（权限 `0600`），启动日志的 `admin_totp_file` 给出路径。第一行是密钥，手动填进验证器应用即可；第二行是 `otpauth://` 地址，可转成二维码。不要用在线网站转换。
- 不开放注册的实例默认只用密码，设置该变量后同样要求验证码。
- 每个验证码只能用一次。服务器时间须准确，允许前后偏差 30 秒。
- 密码正确而验证码错误时写入审计 `login_code_refused`。出现陌生的这类记录时应立即更换密码。
- 丢失验证器时，从 `admin.totp` 重新添加；要更换密钥，删除该文件后重启。此文件不在备份中。
- 配置了 `providers` 时，公开登录页不显示本地账号表单。运营方从 `/console/?operator` 进入。`viewer` 账号不要求验证码，公开服务不建议启用。

### 邀请邮件

配置 `mail` 段后，邀请成员时 Cairn 通过 SMTP 把链接发给对方；不配置则由邀请人自己转发。链接用 `public_url` 拼接，必须同时设置。

```json
{
  "public_url": "https://logs.example.com",
  "mail": {
    "host": "email-smtp.ap-southeast-1.amazonaws.com",
    "port": 587,
    "username": "<SMTP 用户名>",
    "from": "Cairn <no-reply@example.com>"
  }
}
```

密码用环境变量 `CAIRN_MAIL_PASSWORD`（或 `CAIRN_MAIL_PASSWORD_FILE`）。

| 服务 | `host` | `username` | 密码 |
| --- | --- | --- | --- |
| Amazon SES | `email-smtp.<区域>.amazonaws.com` | SES 控制台生成的 SMTP 用户名 | 同时生成的 SMTP 密码，不是 IAM 访问密钥，也不能用实例角色 |
| SendGrid | `smtp.sendgrid.net` | 固定填 `apikey` | 有发信权限的 API 密钥 |

- 发件域名或地址要先在服务商处验证；SES 沙箱状态只能发给已验证的地址。
- 端口 465 用 TLS 直连，其他端口要求 STARTTLS；只有本机邮件服务允许明文。
- 邮件没发出时邀请仍然有效，界面提示改用链接。「已发出」指邮件服务已接收，不代表送达。
- 每个账号 24 小时内最多发 50 封邀请。组织名称含有像网址的内容时不写进邮件，`node.js` 这类名称也会省略。

### 用量和扣款提醒

用量达到额度的 80%、额度用完、扣款失败、逾期停写、逾期降级，套餐变小即将删除旧日志，写入密钥即将到期，以及已轮换的旧密钥仍在使用、快要停用时，控制台各页顶部显示提醒（操作员及以上可见）。配置 `mail` 后还会给组织的每位所有者发一封邮件：每个额度每月各一次，每次扣款失败的每个阶段各一次，每次留存缩短一次，每个即将到期的密钥一次。写入密钥在到期前 7 天提醒，只针对近 7 天用过、且不是临时创建（有效期不足 7 天）的密钥，同时最多 5 个。轮换后的旧密钥在宽限期的后半段（最多最后 3 天）仍有写入时提醒一次。每位所有者分别记录，重试只发给还没收到的人。组织自己设置的留存期本来就不长于新套餐时，不提醒留存缩短。约每 5 分钟检查一次；发送失败会重试，间隔从 5 分钟逐次变为 3 倍，最多 6 次，24 小时后放弃。手工管理的组织按自己设置的额度和提醒比例执行。

### 告警邮件

告警开始时通知一次，持续告警时按规则设定的间隔再提醒。数值恢复正常并保持 10 分钟（间隔更短时按间隔）后才算结束，中途再次越过阈值仍是同一次告警，所以来回波动不会反复通知。被封禁的账号收不到告警和其他通知邮件。

配置 `mail` 后，告警规则可以勾选邮件通知，发给组织的所有者和管理员，新建规则时默认勾选。已有规则保持关闭，需要自行打开。每个组织 24 小时内最多发 200 封，单条规则发满 100 封后不再占用其他规则的名额；发送失败约每 2 分钟重试，最多 5 次，超过 24 小时放弃。每个收件人分别记录，重试只发给还没收到的人。邮件与 Webhook 分开发送，邮件服务器变慢不影响 Webhook。Webhook 每轮快速尝试 3 次，失败后在 1 分钟、5 分钟、15 分钟、1 小时、3 小时、6 小时后各再试一轮，约 10 小时后放弃。同一规则较新的事件已经送达时，较早的不再补发。平台运营页只统计已经放弃的通知。规则名或组织名像网址时不写进邮件。在规则列表点「测试通知」可确认能收到：群机器人和 Webhook 收到测试消息，测试邮件只发给点按钮的人，每个组织每天最多 30 次。发送结果显示在告警记录中。

### 发到群聊

告警规则的通知地址可以直接填 Slack、飞书、钉钉或企业微信群机器人的地址，成员会在群里收到文字消息。

- 飞书和钉钉机器人开启签名（加签）时，把它的密钥填在规则里。服务器时钟须准确，否则对方会拒收。
- 钉钉机器人用「自定义关键词」时，关键词填 `Cairn`，每条消息都以它开头。
- 机器人限制来源 IP 时，填 Cairn 服务器的出口 IP。
- 对方拒收时，告警记录会显示返回的错误码。

配置 `public_url` 后，消息和邮件里带有打开告警页的链接，并会切换到对应的组织。

### 收不到日志和限定范围的告警

规则可以选「低于设定数量」，阈值填 1 就是一条日志都没有时告警。服务启动后的前 10 分钟（窗口更短时按窗口）不检查这类规则，避免重启引起误报。组织的写入因额度用完或欠费被拒绝时，它同样会告警。

错误日志和写入条数可以只统计某个服务、或正文包含某个关键词的日志。这类规则每次检查都搜索日志，全实例同时只运行一个，每次最多 5 秒；日志太多时规则显示「无法检查」。统计按日志自身的时间，晚于窗口到达的日志不计入。

降级到不认识这些字段的旧版本之前，先停用「低于」规则和限定范围的规则：旧版本会按「达到」和整个组织处理。

### 同一邮箱只建一个账号

成员关系按账号的 `subject` 记录。用 Google 登录过的人改用 Apple 或邮件验证码，需要落到同一个账号上，否则看不到原来的组织。`deploy/cognito/pre_signup.py` 是为此写的 Cognito 注册前触发器，接多种登录方式时必须启用。

- 部署为 Python Lambda（处理函数 `pre_signup.handler`），设为用户池的 **Pre sign-up** 触发器。
- 执行角色需要本用户池上的 `cognito-idp:ListUsers` 和 `cognito-idp:AdminLinkProviderForUser`。
- Google 和 Apple 身份提供商的属性映射必须包含 `email` 和 `email_verified`，否则不会关联。
- 只关联双方邮箱都已验证的账号。Apple 的隐藏邮箱是另一个地址，不会关联。
- 首次关联时 Cognito 会拒绝这一次登录，登录页提示再点一次。
- 先用 Google 或 Apple 注册的人改用邮件验证码时，会被要求用原来的按钮登录。
- 本地测试：`cd deploy/cognito && python3 -m unittest test_pre_signup`。

## 官网与法律文件

`site/` 是静态官网。所有页面共用 `site/assets/js/config.js`：把 `consoleUrl` 设为控制台源地址后，导航和价格页显示登录与注册入口；留空时价格页说明云服务尚未开放。

`site/terms.html` 和 `site/privacy.html` 是草稿，没有经过法律审阅，【】中的内容需要填写。开放注册前由律师定稿，去掉草稿标记和 `noindex`，再配置 `terms_version`、`terms_url` 与 `privacy_url`。数据处理协议也需另行准备。

**通知客户**　计划维护、价格调整或条款变更时，在 **平台运营 → 公告** 发布，所有登录用户都会在控制台顶部看到。勾选邮件后，每分钟最多发 50 封给使用中和已暂停组织的所有者，每人一封；失败的最多尝试 5 次。发布后不能修改，只能撤回，已发出的邮件无法收回。条款变更时先发公告说明内容和生效日期，到生效日再更换 `terms_version` 并重启。

`python3 scripts/check_docs.py` 会核对价格页与 `plans.go` 是否一致。

## 套餐与支付

通过注册创建的组织按套餐管理：写入量、查询次数、留存天数、成员数和是否含告警都由套餐决定。运营方手工创建的组织不受套餐影响，继续使用自己的配额和留存设置。不配置支付时，注册的组织停留在 Free。

查询次数包括控制台检索、翻页、自动刷新和下载结果、打开日志详情、规则回测与重新解析、查看解析失败样例、删除预估、`/v1/query` 与 MCP 调用，每次计一次，失败的也计入。达到上限后这些查询返回 `QUOTA_QUERIES`，次月 1 日（UTC）恢复。删除预估只计数、不受上限阻止，确认删除不再计一次，所以额度用完后仍能删除自己的日志。各月合计保存在 `usage_months` 表，随每条用量记录同步更新；升级后首次启动会从 `usage_events` 汇总一次，明细不删除。

在 Stripe 建 Team 和 Business 两个产品及其按月、按年价格，然后在配置文件中填写价格 ID，并设置 `public_url`：

```json
{
  "public_url": "https://logs.example.com",
  "stripe": {
    "prices": {
      "team_monthly": "price_…",
      "team_yearly": "price_…",
      "business_monthly": "price_…",
      "business_yearly": "price_…"
    }
  }
}
```

接口密钥和签名密钥用 `CAIRN_STRIPE_SECRET_KEY`、`CAIRN_STRIPE_WEBHOOK_SECRET`（或 `_FILE`）提供。先用测试模式的密钥和价格验证全流程。

**调整价格**　Stripe 的价格不能修改金额，调价要新建价格。把新的价格 ID 填入 `prices`，同时把旧 ID 移到 `old_prices` 并注明所属套餐，然后重启：

```json
{
  "stripe": {
    "prices": { "team_monthly": "price_新" },
    "old_prices": { "price_旧": "team" }
  }
}
```

老客户继续按旧价格付款。漏填时，欠费和取消仍会生效，套餐保持不变；无法判断套餐的新订阅按 Free 限制，但不会让客户重复购买。平台运营页会列出未配置的价格 ID，补上并重启后约一小时内恢复。套餐页显示的金额来自 `plans.go`，调价时一并修改。

在 Stripe 后台还要完成两项：

1. 添加回调端点 `https://logs.example.com/api/v1/billing/stripe`，订阅事件 `checkout.session.completed`、`customer.subscription.created`、`customer.subscription.updated`、`customer.subscription.deleted`、`invoice.paid`、`invoice.payment_failed`。
2. 开启客户门户，允许更换付款方式、在上述价格间切换和取消订阅。降级和取消设为当前周期结束时生效。Cairn 会自行发送扣款失败提醒，不需要重复收到时在 Stripe 关闭对应邮件。

扣款失败 7 天后暂停写入，读取照常；30 天后按 Free 限制处理。套餐缩小导致留存变短时，旧数据再保留 7 天才删除，这期间控制台和邮件会提醒，套餐页显示具体日期。成员数超过新套餐上限时，现有成员仍可使用，套餐页会提示，但不能再邀请。

回调可能丢失，所以 Cairn 也会主动向 Stripe 核对：每个有效订阅每天一次，已付周期结束后每小时一次，未完成的付款页在两天内每 10 分钟一次。Stripe 无响应时保持现有套餐，10 分钟后重试。Stripe 中查不到的订阅按下一段处理。从备份恢复后，首次启动会按备份时间向 Stripe 列出此后新建的订阅并补登记，同时重新核对全部已知订阅；Stripe 暂时不可用时每分钟重试。备份之后才注册的组织不在目录里，它们的订阅只写进服务日志（`Stripe bills an organisation that this catalog does not know`），需要在 Stripe 手工取消或退款。组织注销不受影响；如果订阅在另一个 Stripe 账号里，要到那里手工取消。

平台运营页提示「订阅在 Stripe 中找不到」时，先检查密钥是否属于正确的 Stripe 账号和模式（测试或正式）。找不到期间套餐不变，连续 7 天后改为免费套餐；在这 7 天内改正密钥，约一小时内自动恢复。所有者也可以在套餐页重新购买；旧订阅若在另一个账号中，请在那里手工取消，避免重复扣款。

## 对象存储

先创建专用桶和空前缀。一个前缀只允许一个活动目录。归档账号需要探测桶、读取对象元数据、分段读取、写入、条件创建与删除对象的权限。列举权限用于判定对象是否存在及重建清单。只对指定前缀授予数据权限。启用桶端加密，并为本地 WAL、SQLite、缓存及备份使用加密磁盘。

```json
{
  "data": "./data-archive",
  "storage": {
    "type": "minio",
    "endpoint": "http://127.0.0.1:9000",
    "bucket": "observability",
    "prefix": "cairn/project-a",
    "region": "us-east-1",
    "hot_minutes": 15,
    "cache_mb": 256
  }
}
```

将示例另存为 `archive.local.json`。先注入访问密钥文件，运行 `./cairn serve -config archive.local.json`。S3 用 `s3` 和实际区域，R2 用 `r2` 及账号的 HTTPS 端点，默认区域为 `auto`。MinIO 与 R2 使用路径式访问。对应变量为 `CAIRN_S3_TYPE`、`CAIRN_S3_ENDPOINT`、`CAIRN_S3_BUCKET`、`CAIRN_S3_PREFIX`、`CAIRN_S3_REGION`。非回环对象存储默认要求 HTTPS。`storage.allow_http` 或 `CAIRN_S3_ALLOW_HTTP` 仅供受控测试。

在 AWS 上运行时用实例角色，不必保存访问密钥：设置 `storage.credentials` 为 `role`（或 `CAIRN_S3_CREDENTIALS=role`）。凭证取自 EC2 实例元数据、ECS 任务角色或 EKS 服务账号，到期前自动续期。只支持 `s3` 类型和 `amazonaws.com` 端点，同时设置访问密钥会拒绝启动。

- 角色权限：桶上的 `s3:ListBucket`，对象上的 `s3:GetObject`、`s3:PutObject`、`s3:DeleteObject`、`s3:AbortMultipartUpload`。
- 在 EC2 上用容器运行时，实例元数据的 `HttpPutResponseHopLimit` 要设为 2，否则容器取不到凭证。

- 首次绑定前检查已有的 `_cairn/catalog.sqlite`，以条件写入建立 `_cairn/owner`。新的空目录不能接管已经使用的前缀。已经绑定的目录要求原配置，重启遇到临时网络故障仍能使用本地数据。前缀标记无法协调两份从同一个备份恢复出来的目录。切换机器前务必停掉旧实例。
- **测试连接** 会写入、回读、校验并删除专用测试对象。失败时根据权限、桶名、时钟或网络提示排查。请勿对正在使用的对象设置早于 Cairn 留存期的外部生命周期清理。
- 远端布局为 `service=.../year=.../month=.../day=.../hour=.../*.parquet`。分区名按 URL 编码处理，超长服务名改用摘要，真实服务以列值为准。大字段原文另存于 `_cairn/blobs/`。外部引擎读文件时用 `coalesce(msg_preview,message)` 得到预览，并关闭自动覆盖 `service` 的 Hive 推断。
- 直接扫描整个桶可能重复读到待回收文件，也会绕过访问范围、脱敏及逻辑删除。需要与控制台一致的结果时通过 API 查询。大字段恢复还需要对应的压缩原文文件。

## 持久性边界

接收端在确认成功之前，同步压缩 WAL，写入并同步所有分区和大字段文件，原子发布目录，再提交 SQLite 事务。启动时重放未完成的 WAL。归档模式会把已发布的 WAL 留在 `pending/`，待相关对象上传成功再释放。前台查询可立即读取已提交的本地文件。

同一来源、服务和事件小时的实时小请求可在约 4 毫秒内合写。每个请求单独计算回执和去重结果。每组最多 16 个请求、4,096 条或 4 MiB 归一化内容。迟到、回填、跨分区或超过 512 条、256 KiB 的请求独立提交。合写不改变确认时点，进程中止时客户端应使用原请求键重试未收到回执的批次。

后台约每 2 秒尝试上传和回收，约每分钟处理到期数据和已结束的 UTC 小时。小文件合并每次最多 16 MiB 原始数据、65,536 行。大分区逐个行组重写，目标为 128 至 256 MiB 的归档文件。每轮最多 64 个输入、512 MiB 原始数据和 200 万行，时间重叠时用独立临时 SQLite 文件排序。数据量少、重复 ID 或达到资源限制时允许更小的文件。新文件用 Parquet V2 和 Zstd，现有的早期文件仍可读。

归档模式先记录合并计划，上传原文和新 Parquet 后，才在目录事务中切换活动文件。如果上传中断，旧文件仍可查。重试前核对删除范围，必要时废弃中间产物并重新生成。旧对象要等新目录快照发布、旧读者退出后才回收。超出热窗口的数据按最近使用顺序回收本地缓存。支持按列和行组读取，核对块摘要后重用本地副本。小文件可能一次读完。

**本地确认不能保证整块磁盘损坏后无损恢复。** 归档上传和目录快照异步执行。正常情况下约每 15 分钟尝试快照，物理清理前和正常退出时也尝试。积压或网络故障会延长窗口。持续监视最新目录快照和上传队列。生产部署需自行配置跨故障域复制并演练恢复。

### 第二块磁盘上的 WAL

先确认第二块磁盘已挂载，准备独立的空目录，权限为 `0700`，由运行账号拥有。两个目录不能互相包含。程序能检测运行中挂载点被替换，无法替部署者确认物理磁盘独立性。通过配置文件、环境变量或下列命令启用。

```sh
./cairn serve -data ./data -wal-mirror /mnt/second/cairn-wal
```

副本保存带校验和的压缩 WAL。重启只修复有主目录写入记录或活动待上传分区佐证的副本。损坏的待上传文件只能在重新生成后与已提交的 SHA-256 完全一致时恢复。镜像不可用时就绪探测失败，写入可能返回 503。先恢复原挂载，再重试。停机维护时请保持参数一致。要关闭镜像，请先等待待上传批次清空，再停止服务并移除配置。

仅使用本地存储时，目录提交后即可移除镜像段。归档模式会保留至各分区上传成功或按策略退役清理。副本无法覆盖已释放的日志、密钥、删除遮罩或目录快照之间的间隙。主盘不可恢复时，先停止原实例，保护好副本，在隔离环境审查候选清单。列表中可能有已删除、已过期、未确认或与远端重复的记录。

```sh
./cairn recover-wal -wal-mirror /mnt/second/cairn-wal > candidates-wal.txt
# 只把审核通过的文件名逐行写到 reviewed-wal.txt
./cairn recover-wal -wal-mirror /mnt/second/cairn-wal -files reviewed-wal.txt -out ./rescued
./cairn verify -data ./rescued
```

恢复命令只向全新的本地目录写入。先核对事件、留存、删除范围和访问限制，再决定怎样使用恢复结果。不能把清单直接导入运行中的目录。

### 共享文件系统上的 writer 租约

需要多个候选节点访问同一个受支持的共享文件系统时，可以设置 `lease_file` 或 `-lease-file` 指向共享目录中的专用文件。节点使用独占锁、TTL 和单调递增 epoch 取得租约，旧 epoch 的心跳和写入会被拒绝。只有取得租约的节点才应提供写入流量，候选节点应在 `/readyz` 失败后等待租约过期再接管。

```sh
./cairn serve -data /srv/cairn -wal-mirror /mnt/second/cairn-wal -lease-file /mnt/shared/cairn/writer.lease
```

共享文件系统必须提供可靠的独占创建、原子重命名和一致的时间语义。NFS、容器卷或云文件系统的这些保证需要由部署方单独确认。这个文件租约只协调 writer，不复制 SQLite、Parquet 或 WAL。生产故障切换仍需使用共享归档或独立复制方案，并演练网络分区、节点中止和恢复后读写一致性。

### 大字段原文

当 `message` 或 `attributes` 超过 4 KiB 时，Cairn 将原文移到相同分区的 `.ndjson.zst` 文件中。每条原文是一个独立的 Zstd 帧，解压后为带换行符的 JSON 对象，包含 `log_id`、`message` 和 `attributes`。可用支持连续帧的 Zstd 工具离线查看。读取归档原文会绕过控制台权限和查询脱敏，须遵守与原始数据一致的访问限制。

Parquet 中的 `blob_ref` 使用 `分段/文件名#起始字节:压缩字节数:SHA256`。对象键在配置前缀的 `_cairn/blobs/` 下。查询一条冷数据时只读取对应的字节区间，核对帧摘要和日志 ID。多条原文匹配同一文件时会优先共享文件读取。目录第 4 版中的独立 `.json.zst` 原文仍可读，分区重写时会转成新格式。迁移或备份请保留 Parquet、原文和一致的元数据目录。

## 留存、删除与审计

默认留存为 0 天，表示无限期。支持按服务覆盖。使用事件时间，整个 UTC 小时都超过期限后才移出目录。普通写入的时间越过当前服务留存下界或超过未来一天时会改用接收时间并标记。历史导入保留有效的旧时间，已超过留存期的记录不会写入，也不计用量，回执的 `expired` 给出条数。

管理员在合规页提交精确字段、值、服务和时间窗。预估与确认绑定到当前会话、谓词及匹配文件与行，结果变化须重新预览。登记提交后，新的控制台及 MCP 查询都跳过这些行。先前已开始的读取可以完成。后台重写其余行，清理完已退役对象后才标记完成。删除只针对确认时匹配的记录，后来重新导入的数据要单独处理。

审计保留操作人、SQL、删除条件、调用来源与时长。控制台检索记录成功、缓存命中和失败，隐藏 SQL 字符串，不另存原始关键词和筛选值。包含 `json_extract_string` 或点分属性路径的查询也会隐藏 SQL 字符串。普通 SQL 应用脱敏规则。SQLite 审计表和本地 `audit.ndjson` 仍可能含有未识别的敏感字面量。控制台不能删除审计记录。超过 `audit_days` 的记录自动清除，组织删除、账号注销和封禁的记录除外；从旧版本升级后，超期记录会在启动后几分钟内开始清除，需要保留时先导出或设为 `0`。`audit.ndjson` 每满 100 MiB 换一个新文件，旧文件名为 `audit-<时间>.ndjson`，按同样的天数删除。用量明细保留 35 天，账单使用的月度汇总不删除。告警记录、已处理的支付回调编号和过期邀请保留 90 天。独立备份、对象存储旧版本、跨区副本、外部导出和审计数据由部署方另行治理。对象锁、凭证失效和联网失败都会影响物理清理时间。需要防篡改保留时将审计副本送往独立受控存储。

目录应仅供服务账号访问。程序启动后对新文件应用至少 `0077` 的权限掩码，将旧 SQLite 主文件的访问权限收紧至 `0600`。启动持有独占目录锁时，清理中断的临时查询、下载、目录快照和写入暂存文件。已提交的分段、未完成的远端替换及待确认 WAL 按恢复流程处理。请勿把其他应用的文件放到数据目录中。

## 组织注销

所有者在成员页导出日志（NDJSON）并注销组织。每个组织和每个账号同时只能导出一次，全实例最多 24 个，数据盘可用空间不足 10 GiB 时为 6 个；读取数据轮流进行，每次一个服务的一小时，以免拖慢检索。注销后会话和密钥立即失效，订阅停止续费，7 天内可撤销。配置 `mail` 后，每位所有者都会收到一封邮件，写明由谁注销、何时删除以及如何撤销。到期后后台任务取消订阅，删除日志文件、归档对象和目录记录，组织状态变为 `closed`。用量数字保留用于对账，所有者的成员记录保留用于查看完成记录。`audit.ndjson` 及其历史文件中属于该组织的行也会删除；旧版本写入的行没有组织编号，按该组织的密钥识别，旧版本中控制台检索留下的行无法识别，按 `audit_days` 到期删除。运营方自己的组织不能注销。

程序不能改写已经生成的副本。为了在注销后 30 天内清除干净，部署时需要：

- 送往其他系统的审计副本按同样期限删除该组织的记录（每行有 `tenant_id`）；
- 独立备份和磁盘快照的保存期不超过 30 天（桶里自动保留的目录快照最长 14 天，不需处理）；
- 对象存储开启版本控制时，用生命周期规则让旧版本在 30 天内过期；
- 从备份恢复后，重新核对 `closures` 中已注销的组织。

## 备份、验证与恢复

以下维护命令需要独占数据目录。先停止服务，并保持配置与凭证一致。`backup`、`compact` 和 `verify` 要求已有 Cairn 目录或可升级的旧版清单，空目录不会被当成已验证的项目。维护命令打开已有目录时也会执行必要的恢复和格式升级。存放备份的目标必须为空。操作后用 `verify` 检查并抽查一次已知 Trace。各命令的参数可用 `./cairn help 命令名` 查看。

```sh
./cairn verify -data ./data
./cairn backup -data ./data -out ./backup-01
./cairn verify -data ./backup-01
./cairn compact -data ./data
```

`compact` 在停机时处理已有的删除遮罩、合并小文件、清理退役对象，并压缩 SQLite 目录。归档模式会先同步活动对象和目录快照再清理旧对象。合并和 SQLite 整理需要额外临时磁盘空间。命令出错时先处理故障，再重新运行。

本地备份包含活动数据和一致的 SQLite 目录，包括密钥哈希、规则、删除记录和审计表。登录密码文件、部署配置和附加的 `audit.ndjson` 文件需另行妥善保管。恢复时使用一份完整备份副本作为新的 `-data` 目录，重新提供账号密码。检查成功再切换流量。

```sh
./cairn backup -config archive.local.json
./cairn restore -config archive.local.json -data ./recovered
./cairn verify -config archive.local.json -data ./recovered
./cairn serve -config archive.local.json -data ./recovered
```

归档备份会先补齐上传，再在原前缀生成目录快照。`restore` 校验目录并恢复到空目录，后续读取按需下载。`verify` 对 SQLite 做完整性和外键检查，流式校验活动对象长度及 SHA-256。它会读取所有已归档对象，可能产生流量费。报告中的 `pending_partitions` 表示仅有本地副本的待上传分区。校验成功不代表历史快照比当前目录新。

运行中的归档实例约每 15 分钟更新一次目录快照。每小时和每天的第一份快照另外保留：最近 24 小时每小时一份，最近 14 天每天一份，放在 `_cairn/catalog-history/` 下，到期后自动被新的覆盖。目录损坏或设置被误改、最新快照也已经带上错误时，可以用较早的一份恢复：

```sh
./cairn restore -config archive.local.json -list
./cairn restore -config archive.local.json -data ./recovered -copy hour-09 > left-out.txt
./cairn verify -config archive.local.json -data ./recovered
```

较早的目录与现在的桶不完全一致，`restore -copy` 会按桶里的实际文件调整：

- 之后被合并或删除的文件不再列入，命令会报告涉及多少条日志。
- 之后写入或合并出来的文件会逐个读取并自动接回，命令报告接回多少条。合并前后的文件都还在桶里时，只用合并后的那份。命令要下载这些文件，数量多时需要较长时间。
- 损坏的文件，以及所属组织不在那份快照里的文件不会接回，路径写到标准输出，原因写到标准错误。文件仍在桶里，审核后可用 `rebuild -files` 重建到另一个目录。
- 那份快照之后做的删除、组织注销、密钥撤销、成员移除和账号封禁都不在其中，已删除但尚未从桶里清除的日志也可能随文件接回。对外开放前，重新执行这些操作。

最新快照可用时优先用它，不带 `-copy` 即可。

任何一种恢复都会清除控制台会话，所有人需要重新登录，避免恢复出已经退出的会话。

如果没有可用的目录快照，`rebuild` 可列出本地或归档中的候选文件。只有人工依据独立记录排除重复、已退役或包含删除数据的文件后，才可把审核过的清单用于新目录。

```sh
./cairn rebuild -config archive.local.json > candidates.txt
# 保存审核后的路径到 reviewed.txt
./cairn rebuild -config archive.local.json -files reviewed.txt -out ./rebuilt-local
./cairn verify -data ./rebuilt-local
```

重建会下载选中的分区和原文到新本地目录，文件路径里的 `tenant=` 目录决定归属，对应组织会以 ID 为名重新建立，成员、密钥和订阅需要重新配置，恢复前核对各组织的限额。不会复原原目录中的账号范围、留存、删除遮罩、审计、解析版本或请求幂等键。恢复这些控制项并核验删除记录之前应限制访问。切勿直接将未经审核的文件列表公开。

### 从 0.2.1 或 0.2.2 升级到 0.2.3

0.2.3 会把旧目录按顺序迁移到当前 schema v18，包含租户隔离、账单价格版本、查询配额和软限额字段。停机，用原版本执行 `backup` 并对备份执行 `verify`，保留配置与密码文件。使用 0.2.3 指向原目录启动，检查 `/readyz` 和一条已有查询。模型工具调用演练可在任意临时目录中使用解压包独立执行，见[验收记录](11-evaluation.md)。

发行包安装步骤如下。

1. 从 v0.2.3 Release 下载与主机匹配的 `darwin-arm64`、`linux-arm64` 或 `linux-amd64` 压缩包及 `.sha256` 文件。
2. macOS 使用 `shasum -a 256 -c`，Linux 使用 `sha256sum -c` 验证压缩包。
3. 将压缩包解压到新的私有目录，确认 `./cairn version` 返回 `0.2.3`，再停止旧服务并执行备份。
4. 用新二进制指向原数据目录启动，检查 `/readyz`、一条旧查询和一条新写入。
5. 确认日志、密钥、配置和 `data/admin.password` 均可用后，再切换服务管理器或反向代理。

如果 GitHub 的 `releases/download` 地址暂时返回 404，但 Release 页面已经列出资产，可以使用 GitHub CLI 通过 API 下载同一资产，然后照常校验：

```sh
gh release download v0.2.3 --repo weequan93/cairn \
  --pattern 'cairn-0.2.3-linux-arm64.tar.gz*'
sha256sum -c cairn-0.2.3-linux-arm64.tar.gz.sha256
```

将文件名中的 `linux-arm64` 替换为 `linux-amd64` 或 `darwin-arm64`。

回滚时停止新服务，恢复旧二进制和升级前的备份。旧程序不能直接打开已经由 0.2.3 写入的目录。Linux 发布包使用 Debian 13 构建，需要兼容的 glibc 与 libstdc++。macOS 发布包适用于 Apple Silicon。

仓库还提供自动化迁移和回滚验收。把可信的 0.2.0、0.2.1 或 0.2.2 Linux 二进制传给 `OLD_BINARY`，测试会在临时目录写入旧数据，运行当前版本迁移，检查 schema v18、租户控制项、密钥、查询、MCP、压缩、校验和恢复后的旧目录回滚。

```sh
make upgrade-test OLD_BINARY=/path/to/cairn-0.2.2
```

该测试需要旧二进制能在当前主机执行。macOS Apple Silicon 不能直接执行 Linux ELF，Linux ARM64 或 AMD64 主机应使用与主机匹配的旧发布包。

### 从 0.2.0 升级

停机后用旧二进制对现有项目执行 `backup` 和 `verify`。单独保存旧程序、配置和密码文件。0.2.1 至 0.2.3 首次打开旧目录时会按顺序执行 SQLite 目录迁移，最终启用租户隔离所需的 traffic、parser traffic、key usage 复合键、账单价格版本以及租户内 source/parser 名称唯一性。已有来源按 UTC 处理无时区的时间，解析规则的接收统计从升级后开始。旧文件的 `record_ref` 由所属分段派生，重写后保留其值。启动后检查就绪状态、旧日志查询、原文、密钥和新写入。回滚时使用旧程序与升级前同一时点的备份，另行处理升级期间收到的写入。旧程序不能直接打开升级后的目录。

## 运行监控

运营账号 `admin` 在控制台有「平台运营」页：实例健康（磁盘、WAL 积压、归档、告警投递失败、逾期未完成的删除）、各组织的套餐与用量（可按名称、组织 ID 或所有者邮箱搜索）、暂停与恢复、手工管理组织的额度，以及运营账号的审计记录（不含日志检索，检索记录在运营组织的「合规与审计」中）。后台维护连续失败超过 5 分钟，或有数据文件处理失败时，页面也会显示。页面不读取任何日志内容。通过注册创建的组织额度随套餐，不能在此修改。页面只在打开时查询，不会主动通知；需要告警时抓取下面的指标。

暂停组织后，写入、检索和全部密钥立即停用，数据保留。成员仍能登录，但只看到暂停说明；所有者可以导出日志或注销组织。撤销注销后组织仍是暂停状态。有付费订阅时，Cairn 让 Stripe 停止收款（`pause_collection`，期间的账单作废），恢复后继续收款；Stripe 没有响应时每分钟重试。已付的费用不会自动退还，需要时在 Stripe 处理。

平台运营页可以按邮箱搜索账号并封禁。封禁立即结束对方的全部会话，撤回其发出的邀请，并拒绝同一账号和同一邮箱再次登录。所在组织和组织的密钥不受影响，需要时另外暂停组织。本地账号 `admin` 和 `viewer` 不能封禁。

**所有者无法登录**　唯一的所有者被封禁、离职或丢失邮箱时，在组织所在行点「指定所有者」，填写邮箱和原因。对方已是成员时立即成为所有者，否则收到邀请，接受后生效，不受套餐席位限制。只要有未封禁的所有者在 30 天内登录过，就不能指定；账号被盗时先封禁它。操作和原因记入该组织的审计，并发邮件给现有所有者。Cairn 无法核实对方身份，请先通过合同、付款记录等方式确认。

用户注销个人账号后，Cairn 删除邮箱、成员关系、收到的邀请和会话，并在平台审计写入 `account_deleted`，对象是账号 ID。Cairn 没有身份服务的管理权限，运营方需据此在 Cognito 用户池中删除该用户，否则其邮箱仍留在那里。对方再次登录会得到一个没有任何组织的新账号。各组织的审计记录保留，已有备份按备份的过期时间清除。

`/healthz` 表示进程可响应。`cairn health` 请求本机服务的 `/readyz`，失败时返回非零退出码，用作容器健康检查；`compose.yaml` 已经配置。编排系统会重启不健康的容器时改用 `cairn health -live`，只检查 `/healthz`，避免对象存储短暂故障引起反复重启。`/readyz` 探测 SQLite、目录写入并在归档模式检查桶可达性，结果沿用 5 秒，频繁访问不会增加磁盘写入和对象存储请求。它无法替代完整的对象校验。`/metrics` 提供 Prometheus 文本指标。自身日志输出到标准输出，请把 Cairn 的日志从采集目标中排除。

- `cairn_files_set_aside` 是维护时处理失败而暂时跳过的数据文件数，`cairn_maintenance_failing` 为 1 表示上一轮维护没有完成。两者持续不为 0 时，查看平台运营页和服务日志。一个文件损坏或缺失不影响其他文件的合并、上传和目录备份，系统在 1 至 30 分钟后重试；把对象恢复到原路径后会自动完成未做完的删除。标为“已丢失”的文件从未归档，本机和保留的 WAL 都无法还原，目录备份不包含它。
- 关注 `cairn_wal_bytes`、`cairn_pending_uploads` 和 `cairn_upload_failures_total`。持续上升时检查存储连接、密钥、网络及本地余量。
- 当 `cairn_wal_mirror_enabled` 为 1 时，`cairn_wal_mirror_ready` 应为 1。结合 `/readyz` 检查两块盘的可写性。`cairn_disk_used_bytes` 和 `cairn_disk_available_bytes` 表示数据目录所在卷的占用与可用空间。
- `cairn_buffer_bytes` 表示已归一化且尚未完成提交的内容大小。`cairn_grouped_requests_total` 统计参与合写的请求数。结合 `cairn_truncated_total`、`cairn_http_429_total`、`cairn_http_503_total` 观察超长记录、限流和服务异常。
- `cairn_unexpected_failures_total` 应保持为 0。程序内部出现意外错误时，只有当次请求或任务失败，服务继续运行，该计数加 1，日志中 `unexpected failure` 一行带有调用栈。数值增加时请把这一行交给开发者。
- 关注 `cairn_backpressure_total`、`cairn_throttled_total` 及 `cairn_query_errors_total`。建议在持续 5 分钟出现背压或磁盘用量达到 80% 时通知运维，具体数值按实际业务调整。
- 磁盘规划要包括目录、审计、上传期间的 WAL、热数据、冷缓存和合并临时空间。控制台存储估算以活动 Parquet 和大字段文件为基础，另计请求、出口、版本、快照和复制费用。实测见[验收记录](11-evaluation.md)。
