# 在私有环境自动发布

已在三机私有环境验证静态网站、Vite 和 Node.js 服务。平台管理员完成下方配置后，创作者在已有项目目录运行 `deploypop deploy`，按提示登录并确认目标和文件。更新仍用同一条命令。CLI 目前从源码运行，见 [CLI 用法](https://github.com/deploypop/cli)。默认 `make dev` 只演示上传排队。

## 从镜像到可访问版本

1. [构建](build.md)完成后，API 核对摘要并写入部署任务。Publisher 用短事务领取任务，检查工作区、成员、会话、策略和服务代次。每次租约 150 秒，处理上限 115 秒。过期后可重新领取，最多尝试三次。重领沿用操作 ID，重新校验已有候选的归属、镜像和运行约束。
2. 保留 App、逻辑服务和访问地址。每次操作创建独立 Swarm 服务，按摘要拉取，固定运行节点，挂入该应用的内部 overlay 网络。单副本，UID/GID 1000，只读根，移除全部 capabilities，限制 1 CPU、384 MiB 内存、128 PID，不挂载宿主目录，不映射应用端口。应用在 8080 监听。当前适合无状态应用。
3. Publisher 核对集群、服务、规格版本、运行任务、镜像和节点。Gateway 按主机名查询路由，只转发到平台登记的私有 IPv4 地址。候选探测密钥不传给应用。响应中的 X-Deploypop-Release、X-Deploypop-Image 由网关根据路由覆盖。
4. 先用候选密钥连续三次请求 HTTPS 根路径，再开放最长 15 秒的试切换。原地址不带密钥连续三次返回 2xx 或 3xx，且版本和摘要一致，再复查任务。探测不跟随重定向。事务依次记录验收证据、标记 verified、更新服务绑定和代次。新版本确认至少 8 秒后才开始回收旧服务。
5. 构建或启动失败不切换。试切换失败清除临时路由，发布器意外中断时临时路由也会到期。此期间访问者可能遇到错误。网关每次请求都依赖 API 路由和平台库。验收只覆盖当时的根路径和版本，业务正确性、持续可用性和长连接排空另需验证。

## 管理端配置

先执行 `make build` 和数据库迁移，按构建文档配置 API、Build Agent 和私有镜像仓库。仅在受控测试环境运行。不要给 API、Gateway 或用户应用挂载 Docker Socket。

| 进程 | 所需配置 |
| --- | --- |
| bin/api | 额外设置 DEPLOYPOP_ROUTE_SOCKET，绝对路径，父目录独占 0700。API 创建 0600 Unix socket。此开关让 CLI 等待发布，不能证明发布器已启动。 |
| bin/gateway | 使用独立非特权容器，同 UID 只读挂载路由目录，设置容器内 DEPLOYPOP_ROUTE_SOCKET。DEPLOYPOP_TLS_CERT、DEPLOYPOP_TLS_KEY 指向只读证书链和私钥。容器监听 8443，宿主只绑定回环。 |
| 两个发布进程 | Gateway 与 Publisher 共用小写 DEPLOYPOP_SITE_SUFFIX，包含必要端口，例如 apps.localhost:8443。证书需覆盖其下的应用子域名。测试客户端须能解析这些名称并信任签发机构。 |
| bin/publisher | 在受信 Swarm 管理端运行，需 Docker CLI 和管理权限。设置 DEPLOYPOP_DATABASE_URL、DEPLOYPOP_CLUSTER（集群 ID）、DEPLOYPOP_RUN_NODE（节点 ID）、DEPLOYPOP_GATEWAY（网关容器名）、DEPLOYPOP_GATEWAY_ADDR（回环地址和端口）、DEPLOYPOP_GATEWAY_CA（CA 文件）、DEPLOYPOP_REGISTRY（与构建端一致的回环仓库地址）。使用单独的 DOCKER_CONFIG，仅提供拉取权限。 |

运行机需能通过相同回环地址访问受控仓库，并由管理员配置和验证默认隔离运行时。实测为 runsc。Publisher 不负责安装运行时或配置网络隧道。应确保网关先就绪，再启动发布器。按[运行观测说明](runtime.md)配置网关自动重启，重建后由观测器重新连接已绑定的内部网络。当前未实现孤立资源巡检或高可用路由，勿直接用于公网托管。

## 查版本和回滚

`deploypop status` 区分最近尝试和已验收版本。`deploypop history` 最多列出近期 100 次记录。使用 `deploypop rollback 1` 恢复已验收的 v1。服务端核对当前版本、请求键、应用归属及策略，创建新的发布记录，复用历史摘要，执行同一套验收。保留当前配置和数据，数据库迁移及文件变更需要另行管理。需保留历史镜像，镜像丢失时不能靠该命令恢复。

见 [OpenAPI](../api/openapi.yaml) 和 [集成测试](../internal/postgres/publisher_test.go)。
