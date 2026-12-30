# 官网第三方登录

隔离环境已用模拟授权响应验证。三个渠道各自开关，缺少整组凭据时隐藏该方式。只有一项凭据或来源格式错误时，API 拒绝启动。邮箱验证码保留。

## 申请清单

以下以主站 `https://deploypop.com` 为例。测试与生产使用不同应用和密钥。自建时将主站和对应回调一起替换，来源只含协议和主机，不带结尾斜线。不要填写用户作品域名或 API 地址。

| 渠道 | 创建与配置 | 返回给 API 的配置 |
| --- | --- | --- |
| [Google Auth Platform](https://console.cloud.google.com/auth/clients) | 设置品牌、支持邮箱和外部受众，按控制台要求配置测试用户和公开资料。创建 Web application，在 Authorized redirect URIs 添加 `https://deploypop.com/auth/callback/google`。权限仅 `openid email`。 | `DEPLOYPOP_GOOGLE_CLIENT_ID`、`DEPLOYPOP_GOOGLE_CLIENT_SECRET` |
| [GitHub OAuth App](https://github.com/settings/applications/new) | 使用团队可管理的账号或组织。Homepage URL 填主站，Authorization callback URL 填 `https://deploypop.com/auth/callback/github`。生成 Client secret。只请求 `user:email`，无需仓库权限。 | `DEPLOYPOP_GITHUB_CLIENT_ID`、`DEPLOYPOP_GITHUB_CLIENT_SECRET` |
| [微信开放平台](https://open.weixin.qq.com/) | 确认主体具备网站应用和微信登录资格，按要求完成资质及网站审核。授权回调域填 `deploypop.com`，程序实际使用 `https://deploypop.com/auth/callback/wechat`。这里实现的是网站扫码登录，使用 `snsapi_login`。 | AppID 对应 `DEPLOYPOP_WECHAT_CLIENT_ID`，AppSecret 对应 `DEPLOYPOP_WECHAT_CLIENT_SECRET` |

配置 API 服务的 `DEPLOYPOP_OAUTH_ORIGIN=https://deploypop.com` 和获批渠道的变量。只向 API 的运行时秘密管理系统注入密钥，避免写入浏览器、镜像、命令历史、日志或仓库。原有邮件、授权、配额设置保持不变。变更 Client ID 会改变身份命名空间，先制定迁移方案。轮换密钥可保留原 Client ID。

## 从授权到工作区

```text
原网页保留草稿 → 独立窗口授权 → 对应渠道回调 → 官网校验浏览器及 state
                                                 ↓
平台 API 兑换授权码 → 核对身份 → 已绑定 → 原用户及成员检查 → 会话
                            ↘ 首次授权 → 新建账号、关联原账号或验证邮箱 → 绑定
```

- Google 和 GitHub 使用 S256 PKCE。API 从固定 HTTPS 地址换取访问令牌，直接请求 Google UserInfo 或 GitHub 用户数据。微信从授权码兑换结果读取 OpenID。使用 Google sub、GitHub 数字 ID 或微信 OpenID，连同渠道与 Client ID 定位用户。第三方令牌仅在本次请求中使用。
- 开放注册时，Google 验证过的 Gmail 或 Workspace 邮箱、GitHub 已验证的主邮箱可用于新建个人工作区。普通 Google 登录时，若 Google 确认的 Gmail 或 Workspace 邮箱与原账号一致，且原账号尚未绑定 Google，直接关联原账号并进入原工作区，无需邮箱验证码。GitHub 命中已有邮箱、无法取得可信邮箱、邀请模式首次绑定及主动绑定均需独立验证邮箱。微信首次使用也需验证邮箱。一个渠道不能覆盖已绑定的账号。重复登录只看已绑定身份，第三方变更邮箱不会改变原用户。
- 绑定票据有效十分钟。原邮箱验证码、票据核销、绑定、用户和会话写入同一事务。邀请撤销、账号或成员停用继续生效。声明为独立运维登录的邮箱禁止绑定。用户应用内部的访客登录不受影响。
- 官网与 CLI 共用账号和工作区。浏览器与 CLI 分开签发会话。网站关闭面板或刷新只释放操作上下文。明确退出会注销当前设备。平台限制为闲置七天或累计三十天。官网当前在单进程内保存会话映射，服务重启后须重新登录。

## 联调及发布

1. 按 [平台升级流程](../deploy/platform/managed.md) 验证备份及兼容性，追加迁移 019。API 角色需要读取和新增 `login_identities`，读取、新增和删除 `login_links`，以及既有的用户、成员、会话、邀请和计数权限。不要倒退生产数据库。
2. 按渠道允许 API 出站 HTTPS 到 `oauth2.googleapis.com`、`openidconnect.googleapis.com`、`github.com`、`api.github.com`、`api.weixin.qq.com`。禁记授权回调查询串、微信兑换请求 URL、Cookie、授权头和请求响应正文。配置主站反向代理及新版官网，核对 [website 入口](https://github.com/deploypop/website/tree/main/edge)。单独切换静态官网无法完成接入。
3. 启用一个渠道并重启 API。检查 `GET /v1/auth/providers` 只含预期来源和公开客户端 ID。按产品要求准备真实隐私政策、支持联系方式和必要的域名审核。以获准测试账号分别走新用户、旧用户绑定、回访、撤销、取消授权和退出。验证 Google 首次登录已有邮箱账号时，不再发码，仍能看到原有应用和名额。确认未勾选公开时不上传，核对原应用与名额。线上未验证前不宣称开放。
4. 暂停某个渠道时同时移除它的两项凭据并重启 API。保留绑定记录和邮箱入口。必要时另外撤销相关会话。不要用其他注册应用的凭据替换旧身份。

参考 [Google 创建 Web 客户端](https://developers.google.com/workspace/guides/create-credentials)、[Google 邮箱判断](https://developers.google.com/identity/gsi/web/guides/verify-google-id-token)、[GitHub 授权流程](https://docs.github.com/en/apps/oauth-apps/building-oauth-apps/authorizing-oauth-apps)、[微信网站应用登录指南](https://developers.weixin.qq.com/doc/oplatform/Website_App/WeChat_Login/Wechat_Login.html) 和 [OAuth 安全实践](https://www.rfc-editor.org/rfc/rfc9700.html)。
