# 平台升级控制程序

**既有系统升级请从[正式操作说明](managed.md)开始。** 正式入口为 `deploypop platform live`。本页的节点管理、双管理机切换和[复制卷交接](volumes.md)属于独立工具，安装正式入口不会启用这些能力。

下文的单机和三机适配器仅用于隔离演练。下文先介绍单机入口。固定检查本机标记、集群 ID、Docker 和本地 PostgreSQL 套接字，不读取个人的 Docker Context 和数据库 URL。该适配器使用测试邮箱、回环地址和一次性证书，不能直接用于托管环境。

## 版本与权限

- 租户继续走普通构建队列。管理员以独立进程调用 `build-agent platform ROLE`，用标准输入提供该角色的 ZIP。受信输入应来自审核后的同一源码版本。构建入口只识别官网、API、网关、构建器、发布器、迁移工具、邀请工具及预热工具。后两项随版保存，不自动运行。
- 源码、版本包、公钥、主机设置与持久记录放在受管理的独立目录。构建代理返回插件和镜像摘要，打包程序再保存网页和网关等容器的离线镜像，以及后台程序的可执行文件。签名方须独立核对各个角色的源码摘要、镜像摘要、迁移、父版本、代次和目标架构。签名使用独立的 Ed25519 密钥，运行方只需固定公钥。演练用同机临时密钥模拟签名。
- 主机只按固定模板执行。禁止普通工作区上传授权、改公钥或选择宿主机命令。升级控制程序本身、Docker、PostgreSQL、镜像仓库和证书保管属于独立恢复基础设施。

## 操作流程

首次引导用受信构建器和 bundle.py 准备第一个版本。后续运行 `python3 supervisor.py prepare VERSION` 从 sources/VERSION 读受信 ZIP，用当前构建器产出 bundles/VERSION。迁移集合追加时，自动取回并校验上版源码，仅替换内嵌迁移集合，另建 VERSION-rescue。审核后分别为两份 manifest.json 生成 signature。每次使用新目录和新的代次。

`python3 supervisor.py apply VERSION` 执行交接。新增迁移时追加 `--compatible VERSION-rescue`。没有适配目标迁移历史的签名回退版就停止。存在未完成任务时拒绝切换。控制端独占文件锁，在替换进程前落盘父版、候选版、回退版和阶段。先停止写入进程，保留租户服务，备份平台库并恢复到新库，验证迁移及两版就绪检查。随后迁移原库，启动 API，重接已核验的应用网络，启动官网和后台进程。真实样例完成发布并核对路由后才提交。切换有维护窗口，官网内存会话可能失效。

`python3 supervisor.py watch` 由独立服务管理器守护。它检查本机实际角色、摘要、路由和就绪状态。遇到未提交的交接，按当前数据库历史选择已批准的回退候选。正常运行时先恢复当前版，无法恢复时尝试前版。状态不明时保持维护，不能自动恢复旧数据覆盖新写入。离线恢复可重载签名包内的镜像。仓库不可用时不能完成新的镜像交付。

`check` 单独验收，`recover` 从主机入口恢复，`rollback` 使用已记录的前版。跨主机失联、整盘丢失、数据库损坏、证书托管和流量无损切换尚未覆盖。迁移是否向后兼容还需审核业务读写语义，副本就绪检查只能验证启动和历史。

在本目录执行 `python3 -B -m unittest test_supervisor` 可运行状态机测试。

## 三机控制台

适用于三个专用的 Linux arm64 测试节点和一个独立运维目录。控制端使用 Python 3.11 以上、OpenSSL、tar 和 Lima 生成的本地 SSH 配置。私有目录权限为 0700，包含标记 disposable（内容 isolated-fleet）、nodes.json（manage、build、run 映射到独立本地实例）、l、sources、requests、bundles、reviews 与固定 platform.pub。SSH 身份是整套环境的管理员。签名密钥由审批方保管。节点脚本只启用在带有专用标记与匹配集群的测试机。普通用户的 API 会话无权访问控制端。

1. 初始 A 必须已有签名清单、原始八个制品、固定模板和本机恢复包。审核端从受信副本核对原版，并比对现场进程、镜像、数据库系统标识、租户和服务映射。运行 `python3 fleet.py inspect A` 生成待签名的 reviews/A/inventory。已有部署不执行空库初始化。核对清单后用 `python3 fleet.py approve A --key "$KEY" --digest "$REVIEW"` 对指定摘要审批，随后运行 `python3 fleet.py adopt A`。冻结前、停写后和重启后检查清单。接管重复请求仅复检已接管的相同基线。冲突需要重查并另存旧审核记录。失败中断后使用 recover 恢复原服务，重新确认接管。
2. 管理员将受信目标源码快照放在 sources/B，运行 `python3 fleet.py prepare B`。当前 API 核对父版本与角色，当前构建器构建并返回每角色回执。核对 requests/B、源码、manifest.json、构建器与制品。审批方以相同的 approve 命令指定 B 与其清单摘要。控制程序复核签名并将恢复包分发到三个节点。切换时 `python3 fleet.py apply B` 让现役发布器再次核对签名、源摘要、代次和配置。切换有维护窗口。由独立测试入口补充浏览器验收时，在 Fleet.canary 中执行，失败抛出异常。
3. 使用 `python3 fleet.py status` 查看记录，`check` 核对实际状态，`watch` 定期检查，`recover` 按当前库版本恢复，`rollback` 退回已记录的上一版。每台机器保存操作序号、截止时间校验、回执与写入代次。控制端只允许一个私有状态目录，必须保留其锁和代次。单机进程锁保护启用了代次检查的受管写入方，无法隔离另一台拥有有效凭据的旧主机。异机恢复前必须停用原主机和旧通道。
4. 三机版保守限制为迁移历史不变、模板和配置已知、普通无状态应用或受支持的 SQLite 卷。独立租户库与导入绑定拒绝接管。配置或证书轮换、跨架构、任意旧平台导入、自动容灾和真实身份体系不在该适配器范围内。数据库备份仅在隔离副本验证，不自动回灌。外部 HTTP 合约不变。

本地执行 `python3 -B -m unittest test_supervisor test_fleet`，并在仓库根目录执行 `go test ./internal/platform`。

## 节点池管理（隔离开发环境）

管理员使用 `make build` 生成的 `bin/fleet`。仅在隔离管理终端为该进程提供临时的 `DEPLOYPOP_DATABASE_URL`。此工具有数据库管理权限。不要向租户或构建机分发该权限，也不要将控制命令注册到 HTTP。新库先执行 `bin/migrate`。已有库先停写、备份并用副本验证 015 和新旧程序兼容性。升级前关闭所有不认识节点池的旧写入方，确认无在途任务。旧版会严格核对迁移数。

### 登记与健康

下面的变量均由隔离环境提供。首次邀请须含 manage，之后用 invite。命令输出的票据是 JSON 字符串，join 从标准输入读取并返回只应保存在私有目录的 Name 和 Key。票据 5 分钟内有效，只能兑换一次。run 角色需指定真实匹配的 Swarm 集群与节点 ID。管理、构建、运行可任意组合。一个节点的多个角色共用登记容量，构建并发和服务预留分别计数。

```sh
umask 077
mkdir -m 700 identities
bin/fleet init -name first -roles manage,build,run -capacity 4 -cluster "$CLUSTER" -swarm "$NODE" > ticket
bin/fleet join -name first < ticket > identities/first.json
bin/fleet invite -name extra -roles run -capacity 4 -cluster "$CLUSTER" -swarm "$EXTRA_NODE" > second-ticket
bin/fleet join -name extra < second-ticket > identities/extra.json
bin/fleet nodes
```

独立控制台每隔几秒执行 `bin/fleet heartbeat -name first -seq "$SEQ" -free "$FREE"`，标准输入是该节点 Key 的 JSON 字符串。序号单调递增，20 秒未上报视为失联。初始无心跳不能领单。构建器沿用私有 agent 配置，用所属节点的 Key 作为 Token，API 的共享 Token 在节点池模式下无效。构建器可各自领单，租约与节点匹配后才能取源码、续租和完成。排空期间可以交回已有任务。

发布器在原有 Swarm 管理环境启动，额外设置 `DEPLOYPOP_FLEET_CONFIG` 指向 0600 文件。Manager 字段放该管理节点 join 返回的对象，Workers 是 Swarm 节点 ID 到管理员预设 Docker context 名的映射，本机 context 可为空。将新运行机加入同一 Swarm，先为所有管理候选原子更新映射，再启用心跳。按 3 秒间隔重读映射，已有 context 改名需重启。管理候选需要相同的集群、镜像、网关和私有数据访问路径。控制表用数据库时钟授予 12 秒任期，每 3 秒续租，失效进程退出，需监督重启。节点心跳、Swarm 可达性、集群多数派与 PostgreSQL 可用性是不同条件。禁止对网络分区两侧分别恢复数据库。

### 存量与缩容

- `bin/fleet bind` 从标准输入读取 JSON，字段为 Service、Generation、Destination、Registry 和 Contexts。分别对应逻辑服务 ID、当前服务代次、登记名、受信回环仓库和管理员的 Workers 映射。只接管能验证的现役服务。拒绝历史不明、任务未完成、节点不符和不支持的存储。核对所有入口后再开放。
- `bin/fleet drain -name extra` 停止新增分配。已有服务仍绑定原机。由持有应用权限的用户先执行暂停并等到 offline。重新读取服务代次，使用相同字段另加 Archive（新的私有备份文件路径）运行 `bin/fleet backup`，Destination 改为目标节点。备份在控制台写入，绑定摘要和目标保存在库中。无状态应用也保留空文件回执。
- 在共享 Swarm 中用相同输入运行 `bin/fleet restore`。仅在旧任务停止、目标可用、新卷为空或逐字节相同、摘要和代次仍有效时更新零副本服务。随后由所有者恢复并验收。仅支持无额外卷的静态服务及最多 48 MiB 的单文件 SQLite。拒绝残留日志、附件、导入、已存在不同内容的目标、托管数据库和静态版本卷。未封存前可用 `bin/fleet resume -name extra` 取消排空。已封存后保留文件和两端卷，按原目标继续，禁止直接启旧副本。
- 全部迁出后 `bin/fleet leave -name extra`，再核实实际 Swarm 任务并由管理员移除机器。离开不会删除卷、备份、镜像或 Swarm 成员。`bin/fleet revoke -name extra` 立即停止身份使用，但不能替代物理隔离或迁移。不要复用已撤销的身份。

### 多机控制台

旧的三机映射仍可运行。新布局由私有 nodes.json 给出登记名到本地 Lima 客机名的映射，layout.json 为同一组登记名到角色数组的映射。每台客机预置 node、相同的角色数组 roles.json、集群标记和离线包。工作机另需 worker-id。可选角色为 api、website、gateway、publisher、build-agent、worker。主官网和 API 同机。工作节点的 Docker 由 Swarm 管理。发布器及核对远端卷的网关使用 state/private/fleet。控制台持有独立的 fleet 二进制、identities 和私有套接字，运行 `python3 pulse.py` 采集 Linux 负载、可用内存、磁盘和 Swarm 身份。未准备好角色网络、回环代理、镜像缓存和可信上下文时不能直接启动。

布局变化后，用 `python3 fleet.py layout VERSION` 核对已签名的现役版及回退版，各自用 `--digest "$HASH" --key "$KEY"` 批准新的主机清单。旧清单不被改写。控制台逐机预载并验签，保留统一停写窗口，逐机启动并检查，最后从入口验收。单台失败时停止后续批次，独立监督程序恢复兼容版本。当前未验证多机 Swarm 的真实切换或跨机存储丢失，管理主机、证书、宿主隔离、受信 Docker 连接及备份介质需另行准备。

## 双管理机隔离演练适配器

仅适用于四台一次性 Lima 客机和单独的本机监督器。切换不改变工作区或服务归属。原有冷切换入口保持兼容。配置为 live 的记录禁止交由普通控制台停服重启。首次设置双机、安装共享存储与更换入口仍需要单独的维护窗口。

1. 对非空 A 完成既有签名接管。管理客机持有 PostgreSQL 主库，另一台用经过 pg_verifybackup 校验的副本启动热备，启用同步回放。独立构建机提供临时共享源码目录。两台管理机均需核对存储挂载、配置摘要、签名和目标镜像。运维方单独签署两台客机的配置清单。
2. live_edge.py 独立监听回环端口与私有 Unix 套接字。新连接使用 traffic.json 同一份持久决定选择官网、API、内部路由、构建队列和网关。数据库主机独立选择。旧连接不重放，停旧容器之前等候连接结束。只支持 HTTP 连接级排空，跨连接的官网内存会话仍可能需要重新登录。
3. LiveFleet 复用 Console 签名验证和在用构建器。仅放行迁移历史完全相同的版本。在影子库验证备份，在另一个管理节点和备用网关启动候选，核验应用网络、目标和原域名，再原子替换入口选择。发布器和构建器分别在确认旧进程退出后交接。候选未通过或监督器被打断时，在同一控制锁内用相同适配器执行 tick，按已提交版本核对并恢复流量。不会自动导入旧备份。维护操作必须串行，切换前后的 idle 检查不能替代数据库写入锁。
4. 通过另一管理机预热当前签名版后，management.Recovery.arm 记录主库身份、时间线、同步回放位置、客机进程和发布代次。独立进程执行 watch。允许在确认写入后用 checkpoint 提高恢复下限。仅在原客机确已关机、进程消失、代次不变、备库同源且接收与重放位置一致时提升。新主独立写入期间不具备第二份同步副本，须尽快重建。禁止直接启动旧数据目录。当前适配器只提供一次 manage 到 spare 的受控接管，未实现任意节点间反复自动选主。

独立入口、运行机、构建机上的共享源码和单一监督器仍各有单点。客机停机证明依赖本机独占管理，不能用于多运维方或云端环境。生产接入需要可信的电源隔离、持久共享存储、入口冗余和可验证的配置清单。不要把本机的信任认证、端口、测试证书或密钥配置迁到正式环境。

### 第二份源码与重复接管

API 启动前可以配置 `DEPLOYPOP_SOURCE_MIRROR`。使用与主目录分离的私有文件系统，预先校验现有排队源码在两端的摘要以及实际挂载。新 ZIP 在两端写入并同步后才提交排队事务。读取先验证租约，再按登记的 SHA-256 检查完整内容。主文件缺失或损坏时读取另一份。两个目录都按同一批数据库引用回收。目录身份变化时拒绝新写入。此选项只保护构建源码，不复制导入文件、业务卷、证书或镜像。底层存储卡住仍可能阻塞，文件系统的持久性与故障域须独立验证。

同一台控制机上的两个 `live_edge.py` 进程通过独占文件锁交接监听。只能容忍进程退出，共用控制机与路由文件。旧连接断开时不重放。管理机适配器从当前主库决定切换方向。接管后旧盘隔离，须从新主重建只读副本、预热已批准的应用版本、核对时间线及同步回放，最后调用 `complete_rejoin` 保存复制下限并归档本轮见证。未完成重建时不放行下一次切换。不得手动清除见证文件。此流程仅在单一可信控制端的隔离演练中使用。

### 017 离线服务部署顺序

1. 先备份并校验管理库，执行 017 迁移，保留 016 的表。单机、多机均为每个网关挂载独立持久目录（0700），设置 `DEPLOYPOP_ROUTE_CACHE` 为目录内的绝对文件路径，`DEPLOYPOP_ROUTE_PUBLIC_KEY` 指向本集群的原始 32 字节 Ed25519 公钥。签发端独占 `DEPLOYPOP_ROUTE_SEED`。按角色清单传入私有 `DEPLOYPOP_ROUTE_SOCKET` 和可选逗号分隔的 `DEPLOYPOP_ROUTE_PEERS`。未启用签名模式的旧网关仍依赖 API。
2. 从独立操作机生成第二对 Ed25519 密钥，私钥权限 0600，绝不复制到管理机或网关。网关的 `DEPLOYPOP_OPERATOR_KEY` 指向对应原始公钥，`DEPLOYPOP_BLOCKLIST` 指向只读挂载目录下的清单。用 `python3 edge_policy.py KEY SUFFIX 1 initial-policy --clear` 初始化。紧急时用更大的全局代次和 `--deny APP_UUID ...` 生成完整名单，解封最后一个应用才用 `--clear`。逐台原子替换同一目录内的输入文件，检查决策接口的 `X-Deploypop-Policy-Generation` 和访问结果，未确认的入口摘流。不得回滚名单或重用代次。
3. 先滚动升级网关，再升级全部签发器。核对新表检查点、域名验证结果及紧急清单，再让新入口接流。应用重启后要有原网络和原服务绑定。替换整个宿主时先对照可信同伴检查点和最新清单。每个入口保留独立证书存储和 DNS 出站能力，在本机设置 `DEPLOYPOP_TLS_POLICY_ADDR`，仅向本机证书服务提供 `127.0.0.1:19443`，按需要设置 `DEPLOYPOP_PUBLIC_API_HOST`。确认本机 `GET /internal/tls?domain=HOST` 为已授权站点返回 204，其他返回 403，再切换 Caddy。自动续期还依赖 CA 可达与域名验证流量到达正确入口。内部 TLS 文件原子更新后发 SIGHUP 或等候一分钟，检查新证书链和有效期。
4. 回退业务版本时使用同迁移集且懂 017 协议的已签版本，不得直接降级到 016 签发器或清空检查点。先逐台摘流并核对最后有效表。若签发端缺少历史，保留原站点，隔离旧主，查明缺失发布及撤销记录，恢复正确 WAL 后再接通。普通停用或删除须核对每个入口均已接收撤销，尤其在释放旧网络地址之前。

## 通过 CLI 发布平台（隔离演练）

将本目录的 operator_cli.py 安装为由 root 持有的 /usr/local/sbin/deploypop-platform，权限 0755。依赖程序及 /opt/test 由 root 管理，禁止应用或普通工作区修改。只给受信演练管理员该入口的非交互 sudo 权限。它复用 LocalHost 和 Supervisor，要求独占的临时管理机、匹配的集群标记和独立签名公钥。SQLite 运行成员由[单写卷清单](volumes.md)决定。

在管理员电脑准备权限 0600 的专用 SSH 配置，使用固定别名 deploypop-operator、独立身份、已核对的主机公钥。将 DEPLOYPOP_OPERATOR_SSH_CONFIG 指向其绝对路径。只使用自己管理的配置，SSH 配置可以执行本机命令。CLI 不读租户令牌，不能通过此入口上传文件或签名。

1. 按上述流程备好签名初版后，执行 `deploypop platform deploy A`，再执行 `deploypop platform check`。对照已审核清单的 SHA-256 与运行版本回执。
2. 将下一版受信源码归档放在管理机 sources/B 下。执行 `deploypop platform prepare B`，当前版本的构建器完成打包。prepared 表示待审核。独立审核并签署清单，只把签名放回 bundles/B/signature。
3. 执行 `deploypop platform deploy B` 和 `deploypop platform check`。检查回执中的版本、代次和摘要。切换有维护窗口。若命令中断，先 check，再按上文从宿主机检查未完成的交接。禁止通过再次执行 deploy 猜测结果。涉及新增迁移的升级仍须使用上文带兼容回退包的宿主机流程。

## 管理员 CLI 接管既有系统

[正式主机适配器和操作步骤](managed.md)适用于单管理机的 systemd 与 Docker 布局。独立安装入口，禁止从演练入口切换配置。已用三台隔离虚拟机验证 SSH、远程构建、非空库升级与回退。正式三机接管、签名升级、公网访问和邮箱登录已验收。跨迁移回退仅在隔离环境验证。
