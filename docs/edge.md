# 公网 HTTPS 入口

[入口配置](../deploy/Caddyfile)配合已有的构建代理、发布器和私有网关。验证邮箱后可按注册策略发布，应用本身面向公网。应用域名会进入证书透明度日志，不能用难猜的地址保护内容。只在获准环境部署经过审查的项目和公开数据。

## 接线

1. 为 API 和应用分别配置域名。API 主机名为 `DEPLOYPOP_PUBLIC_API_HOST`，应用为单层应用 ID 加 `DEPLOYPOP_SITE_SUFFIX`。两者需使用不同的名称空间。将 API 和应用泛解析指向入口。仅入口需要接收公网 TCP 443。为 Caddy 配置专属低权限用户、可持久化的私有数据目录和自动启动。先验证配置，获得域名所有者和 ACME 协议授权后再启动。
2. 按[发布说明](publisher.md)运行平台。模板假定 API、私有构建协议和网关 TLS 分别在回环端口 18080、18081、18443。设置 `DEPLOYPOP_LISTEN_ADDR`、`DEPLOYPOP_AGENT_ADDR`、`DEPLOYPOP_GATEWAY_ADDR` 和私有 `DEPLOYPOP_ROUTE_SOCKET`。网关内部证书要覆盖应用通配域名和 `gateway.internal`。让 Caddy 和发布器读取同一份 `DEPLOYPOP_GATEWAY_CA`，不要让 Caddy 接触私钥以外的服务凭据或 Docker。
3. 向 API 和 Caddy 提供相同的 API 域名，向 API 和网关提供相同的应用域名后缀。Caddy 只转发 API 的 `/v1/*`，拒绝浏览器 Origin，去掉 Cookie。应用请求保留原 Host，移除外部探测头。私有签发检查端口的 `GET /internal/tls?domain=...` 只放行 API 或具有有效路由的应用。使用 [Caddy 按需 TLS](https://caddyserver.com/docs/caddyfile/options#on-demand-tls) 和 [TLS-ALPN-01](https://letsencrypt.org/docs/challenge-types/)，按主机名申请和自动续期。泛解析本身不能触发签发。监控证书有效期、签发限额、网络、磁盘与隧道。
4. 构建接口与仓库仅绑定回环。跨机使用经过身份校验的私网隧道，分开推送与只读拉取权限。发布器按配置的运行机上下文操作资源。API 进程不能访问 Docker。构建工作根目录保持 0700，内部只读挂载的源文件须能由沙箱用户读取。

## 证书签发检查

Caddy 通过回环地址查询签发策略。按实际部署选择一个端口，使用管理员发布入口时确保它与 [policy_port](../deploy/platform/managed.md) 一致。

| Caddy 环境变量 DEPLOYPOP_TLS_POLICY_PORT | 前置条件 |
| --- | --- |
| 18081（默认） | API 私有工作端口提供签发检查。 |
| 19443 | 网关已配置签名路由公钥、私有缓存目录和 API 域名，设置 `DEPLOYPOP_TLS_POLICY_ADDR` 并将策略端口仅映射到本机回环地址。 |

切换前用已授权和未授权域名向所选端口请求 `GET /internal/tls?domain=HOST`，分别核对 204 和 403。策略不可用时不得自动切换到另一套授权规则。API 域名只接受 `/v1/*`，其他路径返回 404。其他主机名交给私有网关逐请求核对路由。

## 登录和验收

公网模式禁用临时开发邮箱。按[托管注册策略](login.md)配置真实投递和累计限额。入口应覆盖客户端传入的转发地址，保留浏览器的导航头，以便统计应用访问。原单账号本地模式仅供受控运维，避免对普通创作者启用。

发布器先通过内部 TLS 检查候选和切换。托管 CLI 再从调用端独立发起不带凭据的 HTTPS 请求，核对版本和镜像摘要。公网校验未通过时保留服务端发布结果，可用 `deploypop status` 重试。健康检查、内部签发策略和探测密钥不能在公网暴露。另用全新浏览器检查页面、资源及交互。下线时先停止新发布并核对流量，保留现有数据、证书状态和密钥，按域名撤回入口。

## 独立域名入口

确保迁移历史包含 013 且与本版程序一致，更新全部依赖迁移历史的进程、网关和 Caddy 配置。为 API 设置固定的公网入口 IPv4 到 DEPLOYPOP_DOMAIN_IPV4，未设置时关闭独立域名功能。保留私有签发检查、严格 SNI 校验和探针头过滤。Caddy 保留原 Host，网关按完整名称查询已验证的绑定。

网站仅显示 DNS 状态。域名须直连，保留 TXT 和 A，子域名可用 CNAME 替代 A。首次 HTTPS 访问触发按需签发。用受控域名核对证书、版本、暂停和解绑。变更入口 IP 需协调用户修改解析。已有证书命中缓存时仍须逐请求检查路由。
