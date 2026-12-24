# 构建代理与镜像交付

[架构图](resource-model.svg) · [发布 API](../api/openapi.yaml) · [CLI](https://github.com/deploypop/cli)

## 创作者会看到什么

在项目目录执行 `deploypop deploy`，按提示登录、核对文件与目标。启用构建接口后，CLI 等待同一版本的构建结果，显示耗时、包缓存命中数、下载数与镜像摘要。中断后用 `deploypop status` 查询，避免重复提交。状态 `built` 表示管理端已从指定仓库读回镜像清单，并登记一个部署任务。只有 [Publisher](publisher.md) 执行并通过版本验收，才能标记 `verified`。

- 静态目录需要 index.html。Vite 项目执行 npm 的 build 脚本，收取 dist，静态服务按文件路径返回资源，暂不提供前端路由回退。
- Node 项目执行可选的 build、移除开发依赖，运行时以 npm start 启动，平台提供 PORT。运行镜像会包含应用源码，不要把秘密写入代码。
- 支持常规 npm 项目，优先使用 package-lock.json 的 packages 表，缺锁时根据依赖字段在临时目录解析。生成的锁不会写回项目，无锁的两次构建可能解析出不同版本。公开 npm 归档要求 SHA-512 完整性。工作区、本地路径、私有源、Git 依赖、非标准锁和联网安装钩子尚未支持。输出只接受普通文件，包含符号链接的 Node 产物可能被拒绝。
- 构建失败会显示阶段错误码，不回传原始脚本输出。确认替换会取消旧版尚未领取的构建或部署任务。失败不会自动恢复取消的任务，也不会修改已验证版本。

## 运行方配置

默认 `make dev` 只启动临时 API、收件目录、源码目录和数据库。要启用构建，在服务端运行 `make build` 和 `make migrate`，启动 API 与独立的 `bin/build-agent`。使用专用 Linux amd64 构建机，预装 Docker CLI、Docker Engine 和名为 runsc 的 gVisor 运行时。预拉 [image.go](../internal/agent/image.go) 固定摘要的 Node 22 Alpine 镜像，运行时禁止自动拉取。API 不使用 Docker Socket。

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
