# 公网 HTTPS 内测

[入口配置](../deploy/Caddyfile)配合已有的构建代理、发布器和私有网关。受邀账号能发布，应用本身面向公网。应用域名会进入证书透明度日志，不能用难猜的地址保护内容。只在获准环境部署经过审查的项目和公开数据。

## 接线

1. 为 API 和应用分别配置域名。API 主机名为 `DEPLOYPOP_PUBLIC_API_HOST`，应用为单层应用 ID 加 `DEPLOYPOP_SITE_SUFFIX`。两者需使用不同的名称空间。将 API 和应用泛解析指向入口。仅入口需要接收公网 TCP 443。为 Caddy 配置专属低权限用户、可持久化的私有数据目录和自动启动。先验证配置，获得域名所有者和 ACME 协议授权后再启动。
2. 按[发布说明](publisher.md)运行平台。模板假定 API、私有构建协议和网关 TLS 分别在回环端口 18080、18081、18443。设置 `DEPLOYPOP_LISTEN_ADDR`、`DEPLOYPOP_AGENT_ADDR`、`DEPLOYPOP_GATEWAY_ADDR` 和私有 `DEPLOYPOP_ROUTE_SOCKET`。网关内部证书要覆盖应用通配域名和 `gateway.internal`。让 Caddy 和发布器读取同一份 `DEPLOYPOP_GATEWAY_CA`，不要让 Caddy 接触私钥以外的服务凭据或 Docker。
3. 向 API 和 Caddy 提供相同的两个域名设置。Caddy 只转发 API 的 `/v1/*`，拒绝浏览器 Origin，去掉 Cookie。应用请求保留原 Host，移除外部探测头。私有工作端口的 `GET /internal/tls?domain=...` 只放行 API 或具有有效路由的应用。使用 [Caddy 按需 TLS](https://caddyserver.com/docs/caddyfile/options#on-demand-tls) 和 [TLS-ALPN-01](https://letsencrypt.org/docs/challenge-types/)，按主机名申请和自动续期。泛解析本身不能触发签发。监控证书有效期、签发限额、网络、磁盘与隧道。
4. 构建接口与仓库仅绑定回环。跨机使用经过身份校验的私网隧道，分开推送与只读拉取权限。发布器按配置的运行机上下文操作资源。API 进程不能访问 Docker。构建工作根目录保持 0700，内部只读挂载的源文件须能由沙箱用户读取。

## 登录和验收

公网模式禁用临时开发邮箱。独立内测库可配置固定随机 `DEPLOYPOP_AUTH_KEY`、单个 `DEPLOYPOP_PILOT_EMAIL` 和绝对路径 `DEPLOYPOP_PILOT_INBOX`。仅在回环监听、目录权限 0700、未启用其他投递方式时使用。管理员通过受保护的渠道读取本次验证码，及时清理邮件。此开关限制新登录，不撤销已有设备会话。开放更多账号前需另行配置邮件、准入、限额与滥用防护，不能直接移除限制开放注册。

发布器先通过内部 TLS 检查候选和切换。托管 CLI 再从调用端独立发起不带凭据的 HTTPS 请求，核对版本和镜像摘要。公网校验未通过时保留服务端发布结果，可用 `deploypop status` 重试。健康检查、内部签发策略和探测密钥不能在公网暴露。另用全新浏览器检查页面、资源及交互。下线时先停止新发布并核对流量，保留现有数据、证书状态和密钥，按域名撤回入口。
