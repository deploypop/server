# 既有系统的签名升级

**三机模式已完成正式接管和签名升级，跨迁移回退在隔离环境验证。** 仅在获批的维护窗口、目标主机和入口上使用。会停管理服务、网关和官网。先冻结外部写入，确保旧部署脚本、定时任务和其他管理员不会并发操作。保持独立的宿主登录和恢复通道。以下步骤不会替代主机、业务卷、对象、证书及仓库的异机备份。

<a id="go-profile"></a>

## 托管版 Go 代理与签名

- 在打包平台源码时选定构建器模式。自建版保留 `cmd/build-agent/hosted.json` 中的 JSON 布尔值 `false`。托管版仅在 build-agent.zip 的同一路径写入 `true`。每次准备后续托管升级时都要复核该值。缺失文件会使编译失败，非法值会使构建器拒绝启动。
- 审核者检查源码摘要与平台版本、父摘要、迁移历史、配置摘要和角色制品，并用相同工具链独立编译构建器核对摘要。禁止更改签名范围、忽略主机配置漂移或替换已签归档。代理只供应用构建监督进程下载公开模块。平台角色沿用独立的预置依赖，租户编译沙箱仍断网。
- 上线后可用含新公开模块的样例检查下载计数、已缓存模块命中和原址响应。回退会恢复目标版本的构建器及其默认值。回到没有托管默认值的版本后，已有应用镜像可继续运行，重新构建需要预置依赖或合规的代理配置。自动下载缓存不会自动变为离线预置目录。

## 主机要求

- 专用 Linux 主机，Python 3.11 以上、OpenSSL 3、curl、systemd 和本机 Docker。将本目录的运行模块安装在 `/usr/local/lib/deploypop-release`，将 `release_cli.py` 单独安装为 `/usr/local/sbin/deploypop-release`，root 持有，0755，保留隔离解释器启动行。仅为指定管理员授予这一条非交互 sudo 命令。禁止授予 Python、shell 或任意 Docker 命令。演练程序仍限定原来的隔离主机。
- 使用三机配置时，管理机运行 dp-api、dp-publisher、dp-edge、dp-live-gateway、dp-live-postgres 和原官网。原官网只读挂载 /web，网关挂载 /gateway。重启容器后仍须绑定当前文件。保留浏览器检查套接字。构建机独立运行 dp-agent，单独保留原有隧道和回环仓库。运行机继续承载 Swarm 应用。管理机 /opt/deploypop-live/bin 持有 api、publisher、gateway、migrate、invite，允许缺少 prewarm。构建机同一路径持有 build-agent。
- 数据库 URL 从受保护的 common 中一行未加引号的 DEPLOYPOP_DATABASE_URL 读取。支持已固定的回环 TCP 映射或无网络容器的 Unix 套接字。后者形如 `postgres://ROLE@/DB?sslmode=disable&host=/ABSOLUTE/DIR`，绑定到容器 /var/run/postgresql 或 /run/postgresql。API 和发布器必须连同一个库。业务角色须为对象所有者、可查系统标识、可在容器内免交互备份和执行迁移，无须超级用户或建库权限。保留 dplive、原 mail、edge、Caddyfile 和正式鉴权配置。
- 原单机配置沿用本地七个可执行文件、本机构建器和引导程序。两种布局都用现有 PostgreSQL 镜像 ID 启动独立验证容器，禁止拉取、联网和复用主库数据目录。仅在临时容器中创建受限角色。确认可用磁盘足够存储备份、还原副本及制品。
- 仅接管有已验证部署的非空库，从迁移 013 起。独立租户库、导入绑定、已启用的节点池、已交接保护卷和多副本应用均停止自动接管。原有单机 SQLite 核对卷归属，不复制或覆盖业务卷。

在上述配置目录另行提供 root 持有的 0600 文件 `release.json`。以下字段均须按现场独立核对，不提供可直接指向站点的默认配置。

| 字段 | 来源与约束 |
| --- | --- |
| mode | 三机使用 managed-three-v1，原单机使用 managed-systemd-v1 |
| worker、worker_context | 三机必填，运行机 Swarm 节点 ID 和管理机已核准的 Docker Context 名。逐项核对服务、网络、镜像、唯一运行任务和资源卷归属 |
| worker_context_user | 三机可选。省略时使用 root 已有的 Context。如果 Context 归原发布账号所有，填写 `dplive`。只允许对指定 Context 查询 Swarm 节点 ID 和检查服务的 dp-assets 卷。查询失败会中止，不切换身份重试 |
| cluster、database_system | Swarm 集群 ID、PostgreSQL 系统标识字符串 |
| postgres、gateway、legacy_web | 三个原容器的完整 ID |
| agent_unit、checks | dp-agent 或 dp-build-agent，浏览器检查服务的 checks- 开头目录名 |
| api、website、suffix、addresses | 当前官网使用的 API 主机、官网主机、应用域名后缀及三个入口共同的完整公网 IP 数组。API 和后缀须符合现有官网的固定目标 |
| canary、canary_app、canary_sha256 | 已授权的静态样例主机名、应用 UUID、期望首页字节的 SHA-256 |
| policy_port | 已有 API 的 18081 或签名网关的 19443，须与已部署的 Caddy 规则匹配 |
| mail_key_sha256 | 获准验收邮箱的规范化地址摘要，保留本地部分大小写，域名小写，UTF-8 无换行，SHA-256 小写十六进制 |

配置摘要绑定主机清单、common、mail、edge、Caddyfile、服务定义、公钥和引导构建器。发生漂移时停止，不能直接改已签文件。配置轮换需单独审查。

## 三机首次安装

1. 审核端独立核对安装包摘要、公钥指纹、Linux 架构、bootstrap 来源及两个版本的依赖。确认构建机 runsc 可用，镜像缓存包含 images.txt 的三个完整引用，回环仓库可推拉。缺镜像须单独安排导入。包内没有正式配置、SSH 身份或审核密钥。
2. 分开预置管理机的 release.json 和 root 独占的 /etc/deploypop/live/build.ssh。别名 dp-release-build 必须锁定构建机身份和已核对的主机公钥，不转发 SSH 身份。主管理机与构建机使用相同的独立审批公钥。构建机只给专用的管理机身份授权执行无参数的 sudo /usr/local/sbin/deploypop-builder，限制 SSH 命令和转发。管理机仅允许发行管理员使用 deploypop-release。运行机不用安装新程序。
3. 仅在获批主机上以 root 将已核验的 kit 和公钥解至受保护的绝对路径，避免保留归档中的个人属主。在构建机按下节选择一种方式，在管理机执行 `bash "$KIT/install-release.sh" manage "$KIT" "$PUBLIC_KEY"`。已有入口、程序目录或状态目录均拒绝覆盖。脚本不会配置 SSH、sudo、镜像源或重启服务。安装前确认 release.json 中的 Context 归属。选择 dplive 时，管理机须有 /usr/sbin/runuser 和 /usr/bin/docker，并由该账号预先配置好 SSH 主机校验。
4. 首次接管记录管理机程序、旧官网只读目录、远端运行中和磁盘上的构建器。旧版缺少 prewarm 时写入签名缺失标志。回到该版本或它的兼容版时只移除本次已签包安装的工具，拒绝覆盖陌生文件。新构建器在构建机再次校验签名及目标摘要后才能替换。切换前先做一次备份、独立还原和迁移验证，停写后再做一次。

### 构建机仓库认证

匿名回环仓库继续使用 `127.0.0.1:5000`。有认证时，在构建机单独准备一个 root 持有、权限 0600 的普通文件，将其绝对路径赋给 `REGISTRY_CONFIG`。文件使用 Docker config.json 格式，auths 下只保留一个 `127.0.0.1:端口` 条目，auth 为 Basic 认证所用的 Base64 编码。严禁将此文件放进安装包或仓库。只传文件路径，不在命令行传凭据。

```sh
# 需要认证时
bash "$KIT/install-release.sh" build "$KIT" "$PUBLIC_KEY" "$REGISTRY_CONFIG"
# 或使用匿名仓库
bash "$KIT/install-release.sh" build "$KIT" "$PUBLIC_KEY"
```

安装器生成独立随机任务令牌。构建入口在受保护的状态目录内使用 agent.json 读取镜像清单，使用 docker/config.json 推拉镜像，二者绑定同一回环仓库和认证值。不会复制其他 Docker 设置、任务令牌或调用外部凭据助手。两份配置不一致时拒绝构建。不得覆盖在用的签名状态或直接重跑首次安装。控制程序不随应用发版自动升级。

## 接管与发布

管理员使用单独的 0600 SSH 配置，固定别名 deploypop-release，核对主机公钥和管理员身份。将 DEPLOYPOP_OPERATOR_SSH_CONFIG 指向该文件的绝对路径。以下以本地 CLI 源码执行。源码目录权限 0700，只允许 api、gateway、website、build-agent、publisher、migrate、invite、prewarm 的八份 ZIP。不得包含部署配置或密钥。013 恢复包必须同时保留独立域名管理、证书准入和完整主机名路由。仅有迁移文件的旧输入会被拒绝。审核时核对原有域名开关 DEPLOYPOP_DOMAIN_IPV4，验证已授权和未授权的域名。三机初版清单的 source_scope 为 reviewed-recovery-inputs-only。Source 仅表示独立审核的恢复源码，sha256 表示现场制品或缺失标志。两者须分别核对。历史源码不完整时需明确审批恢复逻辑、迁移集及其与原功能的差异，禁止声称源码能复现原程序。兼容版仅替换恢复输入的内嵌迁移，未受影响的角色复用捕获制品。

```sh
release_platform() { node "$CLI/bin/deploypop.js" platform live "$@"; }
release_platform stage A "$BASELINE_SOURCES"
release_platform capture A
release_platform review A A.json
# 审核端核对清单后交回签名
release_platform submit A A.sig
release_platform inspect A A.inventory
# 审核端核对数据库、绑定、配置、版本摘要后单独签署现场清单
release_platform attest A A.inventory.sig
release_platform adopt A
release_platform preflight
release_platform stage B "$CANDIDATE_SOURCES"
release_platform prepare B
release_platform review B B.json
# 以下两步仅在 prepare 返回 rescue 摘要时执行
release_platform review B-rescue B-rescue.json
release_platform submit B-rescue B-rescue.sig
release_platform submit B B.sig
release_platform deploy B
release_platform check
```

独立审核端对照受信记录检查目标架构、版本、代次、父摘要、配置、构建器、八份源码和制品、首页、迁移及回退包的 recovery_for。核对兼容版仅变更旧代码内嵌的迁移。审核端可用以下命令对一份已经确认摘要的文件签名。每份文件分别核对，不能从同一个未审核的回执自动提取批准值。

```sh
test "$(openssl dgst -sha256 -r "$DOCUMENT" | cut -d' ' -f1)" = "$APPROVED_SHA256" &&
openssl pkeyutl -sign -rawin -inkey "$OFFLINE_KEY" -in "$DOCUMENT" -out "$SIGNATURE"
```

进入 inspect 或执行 preflight、deploy、check 等动作会访问配置的 DNS、HTTPS 和邮件传输端。按需 TLS 可能触发证书签发，需先获得访问和签发授权。逐地址核对信任链、主机名、剩余有效期超过一天、API 匿名 401 和浏览器跨域 403、官网内容、样例内容与版本及镜像头。核对已授权和未知域名的证书准入。SMTP 仅检查 TLS 和问候语，SES 仅检查服务端 TLS。两者均检查配置及本地额度。transport-only 不代表服务商账号、模板或实际收件成功。

发布后另获发信授权，再用指定邮箱走一次正常登录，15 分钟内运行 `release_platform mail-check`，核对最新提交后已投递并核销的挑战。该命令只读，不触发发信。运营方同时核实实际收件箱和外网访问。全部通过后再开放写入。

<a id="website-only"></a>
## 只发布官网

**托管版已完成首次独立切换，其他安装需先检查管理端版本。** 官网与同域服务使用 [website 客户端](https://github.com/deploypop/website/blob/main/docs/release.md#官网独立发布)。官网切换和入口配置分别审批。无须发布其他角色，也不会迁移数据库、停写或激活构建器。单容器替换有短暂中断，内存会话可能失效。需要同时部署平台接口时使用完整升级。

1. 仅在已有受管官网镜像、可用源码归档和签名回退版时启用。一次性核对并备份管理机模块、入口及摘要，暂停并发发布。合并现场适配，安装同版 `website_release.py`、`managed_host.py`、`supervisor.py`、`release_cli.py` 到受保护的模块目录，最后同步更新 `/usr/local/sbin/deploypop-release` 的入口副本。核对已有 SSH 和 sudo 限制，按需增加下述固定动作。保留原签名、公钥、状态、配置和权限。不要重新运行首次安装脚本。升级前后执行获批的 `check`，异常时在切换前恢复管理工具备份。
2. `prepare-web VERSION` 从标准输入收一份最多 25 MiB 的官网 ZIP。沿用当前签名链、已有构建器和七个角色的源码与制品。只构建官网，记录首页、手册、镜像、父版本与配置摘要。使用 `review` 审核，离线签名，再以 `submit` 提交。审核材料和签名不要入库。
3. `verify-web VERSION` 通过回环临时端口预览。`deploy-web VERSION` 重新核对签名、代次、配置、数据库历史及其他角色，预览通过后才替换托管官网容器。核对本机、公开首页与 `/deploy`、API、样例和原有入口检查。失败时尝试恢复原官网。已消费代次不可重放。
4. `rollback-web PARENT` 仅回到上一次成功切换的直接父版本。`recover-web` 仅处理切换中断后仍在等待恢复的官网。状态不明先查看回执和现场，禁止用全平台升级重试。首次切换前保留旧工具备份，有未完成操作时先用新版工具完成恢复。

在 `deploy/platform` 运行 `python3 -B -m unittest test_website_release`。测试覆盖真实临时签名和模拟主机，不能替代生产容器、DNS、TLS 与邮件传输验收。

<a id="ingress-change"></a>

## 单独更新官网入口

仅适用于受管主机的 Caddyfile。正常发布继续使用原始完整配置摘要。先安装包含 `approved_profile` 的管理端模块。保留原配置和模块备份，确保独立恢复通道可用。独占维护期间核实没有在途升级。检查站点所有权、证书条件、新旧路由、配置差异和回退影响。

1. 管理端以 `config_inputs()` 取得当前输入。用 `config_digest` 核对原始完整配置。仅将索引 4 的 Caddyfile 摘要替换为已审核的新文件 SHA-256，再计算完整目标配置。仅支持相对于原版的直接变更，不能叠加授权。
2. 对现役和每个需要保留的回退版本分别制作 UTF-8 JSON 文件 `inventory`。字段仅含 `format`（固定为 `deploypop.ingress.v1`）、`version`、`release`（该版签名清单 SHA-256）、`previous_config`（原签名配置摘要）、`config`（目标完整配置摘要）、`previous_caddyfile` 和 `caddyfile`（两份入口文件摘要）。审核者独立核对后用平台审核密钥签名，不能直接签署主机提供的未核验文档。
3. 以 root 在受保护状态目录的 `ingress/<release>/<config>/` 安装该版 `inventory` 和分离的 `signature`。受管程序同时校验原版本、入口变化和签名。不得改写原始清单、历史或发布状态。新版本按实际配置重新打包签名。
4. 持有控制器锁时重新核对代次和文件，验证 Caddy 配置，原子更换并平滑重载。释放锁后执行 check 和 preflight，另验新主机的证书、路由与匿名访问。异常时恢复原入口并重新核对。恢复到不支持新域名的旧网站前应一并恢复原入口。旧容器若已清理，仅跳过该容器的停止动作，Docker 查询失败仍会终止流程。

## 失败和回退

- 只接受最新已审核摘要和代次。准备阶段失败须查明原因，换新版本名。升级前停写，备份还原到随机验证库，在副本上跑候选与兼容版迁移、数据核对、隔离 API 就绪检查。验证库使用临时本地收件目录，禁止向其发送登录请求。只有验证通过才迁移原库。
- 部署没有返回成功时先 `release_platform check`，从独立通道检查 deployment.json、events.jsonl 和 backups 中的恢复凭据。切换异常会按当前迁移历史恢复签名兼容版。若进程中断或已提交版本失效，用 `release_platform recover` 后复查。首次接管中断可能恢复成未接管状态，核对原服务和现场清单后重新接管。
- 需要主动退版时核对 previous 和实际迁移历史，运行 `release_platform rollback B-rescue` 或替换为记录中的准确版本，随后 check。回退保留已经提交的数据；不把旧备份还原到原库。配置不匹配、无安全兼容版、数据或入口异常时保持维护，独立排查。不得清空状态、重放发布或跳过签名。
