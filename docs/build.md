# 构建代理与镜像交付

[架构图](resource-model.svg) · [发布 API](../api/openapi.yaml) · [CLI](https://github.com/deploypop/cli)

## 创作者会看到什么

在项目目录执行 `deploypop deploy`，按提示登录、核对文件与目标。启用构建接口后，CLI 等待同一版本的构建结果，显示耗时、包缓存命中数、下载数与镜像摘要。中断后用 `deploypop status` 查询，避免重复提交。状态 `built` 表示管理端已从指定仓库读回镜像清单，并登记一个部署任务。只有 [Publisher](publisher.md) 执行并通过版本验收，才能标记 `verified`。

- 静态目录需要 index.html。Vite 项目执行 npm 的 build 脚本，收取 dist，静态服务按文件路径返回资源，暂不提供前端路由回退。
- Node 项目执行可选的 build、移除开发依赖，运行时以 npm start 启动，平台提供 PORT。运行镜像会包含应用源码，不要把秘密写入代码。
- 支持常规 npm 项目，优先使用 package-lock.json 的 packages 表，缺锁时根据依赖字段在临时目录解析。生成的锁不会写回项目，无锁的两次构建可能解析出不同版本。公开 npm 归档要求 SHA-512 完整性。工作区、本地路径、私有源、Git 依赖、非标准锁和联网安装钩子尚未支持。输出只接受普通文件。沙箱将 node_modules 内 .bin 中指向包内普通可执行文件的常见相对链接转换为启动脚本。归档中残留的符号链接仍会被拒绝。
- 构建失败会显示阶段错误码，不回传原始脚本输出。确认替换会取消旧版尚未领取的构建或部署任务。失败不会自动恢复取消的任务，也不会修改已验证版本。

受控应用可开启[静态资源识别、版本清单与回滚](assets.md)。

## 内置构建插件（开发版）

[插件目录](../internal/build/plugins) 的一个 JSON 描述一种类型，同名脚本在断网沙箱执行。注册时对清单、构建及运行镜像摘要与脚本计算 SHA-256。构建器用 X-Deploypop-Plugins 报告可执行的摘要。该值用于派单，不能代替构建器身份验证。项目只能选已注册类型，不接受自带插件或 Dockerfile 指令。

Go 使用单模块，根目录包含 go.mod 与 main.go。多入口项目用 deploypop-go.txt 指向 cmd/api 这样的目录，目录内必须有 main.go。只接受一层命令名。应用需监听所有接口的 PORT。以 Go 1.26、CGO_ENABLED=0、GOWORK=off 和只读模块模式编译，最终镜像仅在 Alpine 基础层上添加 /app/server。暂不提供 Go 的托管数据库绑定。

### Go 依赖自动下载（本地验证）

构建器进程设置 `DEPLOYPOP_GO_PROXY` 后，按 go.mod 的 require 列表取直接和间接依赖。使用运行方信任的单个 HTTPS 模块代理，测试可指定带端口的回环 HTTP 地址。仅允许官方代理向其对象存储跳转一次。不使用开发者 GOPROXY、direct、项目凭据或自动切换源。模块名和版本对代理可见，只使用允许公开的模块。未配置时保留 DEPLOYPOP_BUILD_DIR/go-proxy 的预置文件模式。

- 先运行 go mod tidy 并带上 go.sum。只处理固定版本和完整的模块与 go.mod 校验值。自动模式不接收 replace，私有依赖、CGO 和动态下载工具链暂不支持。
- 每项通过 .mod、.info、.zip 取回。构建器校验版本、模块 ZIP 结构、模块内容与 go.mod 的 h1 后原子写入独立缓存。命中后重新核验，损坏时重新下载。只将当前任务需要的文件只读挂载至断网沙箱。校验值来自项目锁文件，不能证明模块作者可信。
- 每个项目最多 512 个模块、合计 256 MiB，单个 ZIP 上限 128 MiB。缓存目标为 1 GiB。按模块统计下载和命中，缺少必要材料时返回 DEPENDENCY_FAILED，保留已验收的线上版本。

扩展语言时添加受审镜像、清单和脚本，在 CLI 注册识别规则，同步 API 枚举和测试。如需新的依赖格式或输出约束，在监督进程单独实现并验证。运行、验证、切流和回滚继续使用统一流程。

## 运行方配置

默认 `make dev` 只启动临时 API、收件目录、源码目录和数据库。要启用构建，在服务端运行 `make build` 和 `make migrate`，启动 API 与独立的 `bin/build-agent`。使用专用 Linux 构建机，预装 Docker CLI、Docker Engine 和名为 runsc 的 gVisor 运行时。按 [插件镜像表](../internal/build/plugin.go) 和 [Node 摘要](../internal/build/protocol.go) 预拉 Node、Go 和 Alpine 镜像，运行时禁止自动拉取。API 不使用 Docker Socket。

| 配置 | 用途 |
| --- | --- |
| DEPLOYPOP_SOURCE_DIR | API 专用源码目录，参见[启动说明](../README.md)。 |
| DEPLOYPOP_AGENT_ADDR | API 进程监听的独立回环 IP 和端口。Agent 进程填写自身通往该监听器的回环地址。留空时 API 不开放构建接口。 |
| DEPLOYPOP_AGENT_CONFIG | 两端各自的私有 JSON 文件，权限 0600。Token 字段为双方共享的 32 个随机字节的十六进制文本。Registry 为各自的仓库回环 IP 和端口，不含协议。API 端 Authorization 字段为仓库只读授权头值。 |
| DEPLOYPOP_BUILD_DIR | Agent 的私有绝对路径，预建为 0700，一个目录只供一个 Agent 使用。 |
| DOCKER_CONFIG | 构建机专用 Docker 配置，提供镜像推送权限。运行机另配只读身份。 |

跨机器时使用已认证的加密隧道转发回环连接。不要向公网或 CLI 暴露内部监听器，也不要把上述文件放进项目。构建机需要访问公开 npm 和专用镜像仓库。运行时不要向项目容器传递平台配置、宿主目录或 Docker Socket。构建进程需要控制专用 Docker 守护进程，不能与普通应用共享此权限。

## 任务与隔离

1. 独立回环 API 仅接收带 Agent 身份的 POST。/claim 一次分配一个构建任务，租约 60 秒，/renew 每 15 秒续约。/source、/renew、/finish 还要提交当前轮次的随机租约。过期可重新领取，最多三轮。服务端重查账号、成员、会话、服务代次和源码期限。
2. Agent 独立复核源码摘要与 ZIP。缺锁时只向独立解析沙箱提供清单，通过标准输入输出代理公开包元数据。受控下载器只取指定公开源的归档，每次复核哈希并复制到任务目录。只共享公开包，单任务归档合计最多 256 MiB。任务间按文件时间回收到 1 GiB 缓存预算，容量需另留在途包与工作区的余量。
3. 在新的 runsc 容器内断网运行 npm ci 和脚本。使用 UID 1000、只读根、只读输入、临时工作区、移除能力、1.5 CPU、4 GiB 内存和 256 PID。单次 Agent 执行限时 10 分钟。只接受限量文件流，重新生成归档头，合计最多 256 MiB，限制 40,000 项。
4. 受信进程将产物写入未启动的模板容器，封装后按应用路径与发布轮次推送。API 从自身指定的仓库独立读取该标签并核对清单摘要，事务内记录构建结果、事件和部署任务。私有源码进入清理队列。失败不登记部署任务。
5. 当前实现适合受控测试。已接入[运行观测](runtime.md)。还需完善仓库细粒度授权和保留策略、异常退出后的宿主清理与容量告警。缓存命中只计归档，不包括元数据、安装、编译或基础镜像。
