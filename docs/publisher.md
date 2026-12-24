# 在私有环境自动发布

已在三机私有环境验证静态网站、Vite 和 Node.js 服务。平台管理员完成下方配置后，创作者在已有项目目录运行 `deploypop deploy`，按提示登录并确认目标和文件。更新仍用同一条命令。可通过 npm 或源码运行，见 [CLI 用法](https://github.com/deploypop/cli/blob/main/docs/README.zh-CN.md)。默认 `make dev` 只演示上传排队。

## 从镜像到可访问版本

1. [构建](build.md)完成后，API 核对摘要并写入部署任务。Publisher 用短事务领取任务，检查工作区、成员、会话、策略和服务代次。每次租约 150 秒，处理上限 115 秒。过期后可重新领取，最多尝试三次。重领沿用操作 ID，重新校验已有候选的归属、镜像和运行约束。
2. 保留 App、逻辑服务和访问地址。每次操作创建独立 Swarm 服务，按摘要拉取，固定运行节点，挂入该应用的内部 overlay 网络。单副本，UID/GID 1000，只读根，移除全部 capabilities，限制 1 CPU、384 MiB 内存、128 PID，不挂载宿主目录，不映射应用端口。应用在 8080 监听。默认无持久卷。仅允许下方 SQLite 绑定和迁移时预留的附件卷作为可写数据挂载。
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

## Node.js 与 SQLite（单机私有实测）

升级时先停旧发布器，迁移平台库并同步升级各进程。运行节点提前载入 [NodeImage](../internal/build/protocol.go) 指定的镜像摘要，辅助进程禁止拉取镜像。若运行机与管理端不同，由管理员预建受控 Docker context 并在 Publisher 设置 `DEPLOYPOP_WORKER_CONTEXT`。该连接拥有运行机管理权限，节点 ID 必须与 `DEPLOYPOP_RUN_NODE` 一致。跨机挂卷尚未实测。

- 新版 CLI 在上传确认中列出计划，API 仅接受 Node 运行时和受限文件名。逻辑服务预留卷后不可省略或更换文件名。首次创建本地命名卷，验证归属、类型和节点。禁用镜像内容复制。隔离辅助进程只对挂载根调整属主，再以 UID 1000 创建空 SQLite 文件并执行 quick_check。应用自行建表。只为该服务挂载 `/app/data` 并设置 `DATA_DIR=/app/data`。未选择迁移时不上传本地业务库。
- 更新时先将原服务缩到零，等待任务退出并检查卷占用。新服务在同一节点挂载原卷，继续原地址验收。更新、失败恢复及重建期间可能中断。候选失败时在租约内尝试停掉候选、核对原规格与数据库，再恢复原服务。若校验失败、会话或租约失效、节点失联或发布器崩溃，可能需要管理员介入。用 status 同时核对最近尝试、已验收版本和实际运行状态。
- `STORAGE_FAILED` 时核对节点、原卷、标签、文件完整性及辅助镜像，保留原卷。不要清理离线卷或强制启动第二个写入者。该路径未提供备份、自动还原、跨机迁移、磁盘配额或高可用保障。发布前另行备份并确认新旧代码兼容，启动脚本和失败候选均可能修改现有数据。首次导入见下文。

## Node.js 与 MySQL、PostgreSQL（单机私有实测）

同步升级 API、Publisher、Build Agent 和 CLI，先停旧发布器并应用 008 迁移。管理员在运行节点预拉 [database.go](../internal/publisher/database.go) 固定摘要的 MySQL 8.4 和 PostgreSQL 16 镜像。平台 PostgreSQL 和应用实例隔离。沿用上面的运行节点和 Docker context 设置，工作节点必须与绑定一致。

- `deploypop deploy` 仅附加 `database_engine` 枚举，不接受用户指定地址、镜像、密码、网络或 SQL。构建成功后，每个逻辑服务分配一个本地命名卷、一个单副本实例和两份 Swarm secret。实例仅加入应用的内部网络，无发布端口，限制 1 CPU、1 GiB、256 PID。不要对离线卷或 secret 做自动清理。
- 数据库容器使用单独的管理口令。应用只挂入本服务的业务口令，启动时读取并设置环境变量，然后执行 npm start。MySQL 业务用户仅有专用库权限，PostgreSQL 使用普通登录角色和 public schema 建表权限。发布器先验证实例和卷归属，再用业务账号通过 TCP 执行查询，复核网络和内部虚拟地址。管理员口令不交付给 Web 容器。
- 两种引擎都提供 DATABASE_URL、DB_URL、DB_CONNECTION_STRING、DB_HOST、DB_PORT、DB_USER、DB_USERNAME、DB_PASSWORD、DB_PASS、DB_NAME、DB_DATABASE 和 DB_DATABASE_NAME。MySQL 另提供 MYSQL_URL、MYSQL_HOST、MYSQL_PORT、MYSQL_USER、MYSQL_PASSWORD、MYSQL_DATABASE、MYSQL_DB。PostgreSQL 另提供 POSTGRES_URL、POSTGRESQL_URL、POSTGRES_HOST、POSTGRES_PORT、POSTGRES_USER、POSTGRES_PASSWORD、POSTGRES_DB 和 PGHOST、PGPORT、PGUSER、PGPASSWORD、PGDATABASE。所有别名均指向同一个库。应用能读取这些值，请勿将环境打印、写入响应或提交到代码中。
- 未选择迁移时首次数据库为空，应用自行建表。现有实例的绑定、节点、网络、原卷、口令引用或连接校验异常时以 DATABASE_FAILED 停止发布，请恢复原实例再重试。没有独立的应用迁移调度或自动备份。候选和旧版可能同时读写，部署失败或代码回滚均无法撤销写入。首次上线、更新、回滚后请核验数据和表结构。平台持续观测 Web 目标，未持续执行数据库读写检查。
- 只验证了同一节点的容器重建。跨机恢复、外部数据库、自定义连接参数、强制 TLS、口令轮换、磁盘配额和实例回收待接入。内部连接没有配置独立的证书校验，请仅在受控私有测试环境使用。

## 查版本和回滚

`deploypop status` 区分最近尝试和已验收版本。`deploypop history` 最多列出近期 100 次记录。使用 `deploypop rollback 1` 恢复已验收的 v1。服务端核对当前版本、请求键、应用归属及策略，创建新的发布记录，复用历史摘要，执行同一套验收。保留当前配置和数据，数据库迁移及文件变更需要另行管理。需保留历史镜像，镜像丢失时不能靠该命令恢复。

见 [OpenAPI](../api/openapi.yaml) 和 [集成测试](../internal/postgres/publisher_test.go)。


## 首次导入本机数据库和附件

管理员执行 009 迁移。API 和 Publisher 在同一管理机使用相同的私有 `DEPLOYPOP_SOURCE_DIR`，限制目录访问，磁盘加密和容量管理由管理员负责。构建机不挂载该目录。运行节点预置上面的程序和数据库镜像。仅适合受控的私有环境和可信项目，先在独立应用上验证，保留源库和备份。

1. 发布登记选择一个引擎或一个 SQLite 文件，另带迁移包 SHA-256。只有未曾验收、没有原库或卷的服务接受首次迁移。先上传独立的二进制快照，再传源码。API 在传输前后验证身份和状态，核对长度及摘要。专用文件权限 0600，导入完成删除，失败、取消及过期文件随清理任务回收，最长保留约 24 小时。构建接口只返回源码。
2. 快照 v1 使用 UTF-8 JSON，二进制字段用标准 Base64。数据库字段分别来自 sqlite3 备份、mysqldump 单行完整 INSERT 或 pg_dump 自定义格式。SQLite 和附件的 digest 为原始字节 SHA-256 小写十六进制。网络库将每条 CREATE TABLE 首行、INSERT 或 COPY 表头、每条带表头及零字节前缀的 COPY 记录、每条 setval 分别取 SHA-256，按十六进制排序后拼接，再取 SHA-256。物理行顺序不影响结果。重新导出的数据必须匹配。这只核对受支持的逻辑数据，不能证明所有对象、权限、业务关系或启动后的状态一致。
3. 发布器预留一次性导入记录。独立临时容器只使用业务账号，将内容恢复到全新实例。附件只能写入固定卷，支持 SQLite 的 data/files、data/attachments、data/uploads 及一个额外的 uploads、attachments 或 media 卷。无网络的辅助容器以普通用户逐个创建、读回文件并检查摘要，对 SQLite 运行 integrity_check。导入通过才允许启动和原址验收。
4. 遇到 `MIGRATION_FAILED` 先查体积、版本、磁盘、客户端兼容性和业务权限。部分导入会封锁该服务的新发布，保留原数据和失败目标。不要直接重放 SQL、删除卷或手改完成标志。核对后用全新应用重试。已导入成功但应用启动失败可修复代码后继续使用原绑定。更新、重建、回滚不再导入旧快照。

源端需要暂停写入。快照没有跨文件系统和数据库的分布式事务。面向常规 UTF-8 业务表，MySQL 使用 InnoDB，PostgreSQL 使用 public 模式。实例用户、授权、事件、存储过程、特殊扩展、外部表、对象存储、超大字段及跨版本转换不在保证范围。二进制或非标准输出、工具版本或格式差异可能导致校验失败。应用自己的表结构升级和业务验收仍由项目负责。
