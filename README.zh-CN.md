# DeployPop Server

[English](README.md) · [系统总图](https://github.com/deploypop/.github/blob/main/architecture/README.zh-CN.md) · [资源模型](docs/architecture.md) · [OpenAPI](api/openapi.yaml) · [数据库迁移](internal/postgres/migrations)

DeployPop 的 Go 服务端负责校验工作区权限、接收源码、调度隔离构建，并在原网址验收新版本。

**想发布自己的应用？** 直接看 [CLI 上手指南](https://github.com/deploypop/cli/blob/main/docs/README.zh-CN.md)。首次验证邮箱即可免费注册，应用公开访问。托管服务与仓库源码的版本可能不同。

[每个账号的免费名额](docs/architecture.md#托管账号的应用限额)包括 10 个静态网页（含 Vite）和 1 个后端应用（Node.js 或 Go）。只有 Node.js 可绑定托管数据库。使用 Gin 等外部模块前，请核对[构建器的依赖来源](docs/build.md#go-modules)。

## 本地启动

准备 Go 1.26、Make、Bash、Python 3、支持竞态检测的 C 编译器和 PostgreSQL 16 本机二进制文件。请以普通用户运行。脚本依次检查 `PG_BIN`、`.local/pg/bin` 和 `pg_config`。有多个版本时，把 `PG_BIN` 指向 PostgreSQL 16 的 bin 目录。

```sh
make dev
```

服务会创建临时 PostgreSQL 集群、执行迁移并启动 API。另开终端检查进程和数据库就绪状态。

```sh
curl -i http://127.0.0.1:8080/healthz
curl -i http://127.0.0.1:8080/readyz
```

如需试传，准备 Node.js 20 或以上版本、npm 和系统凭据库。进入单独的测试项目目录，用以下命令连接本机服务。

```sh
DEPLOYPOP_PROFILE=localdemo npx deploypop deploy --local
```

从 `make dev` 提示的本地收件目录里打开最新的 `.eml`，输入验证码。开发模式不会对外发信。核对清单并确认后，**默认流程到源码排队为止**，不会启动构建机或生成公网链接。

按 Ctrl+C 退出会清理本次数据库、邮件和源码。CLI 仍保留本机绑定。若要在新临时库中复用这个测试目录，先在该目录运行 `DEPLOYPOP_PROFILE=localdemo npx deploypop unlink`。

## 一次发布经过哪些组件

| 组件 | 职责 |
| --- | --- |
| [API](docs/login.md) | 登录、工作区授权和发布登记 |
| [Build Agent](docs/build.md) | 隔离构建、缓存依赖和交付镜像摘要 |
| [Publisher](docs/publisher.md) | 启动候选版本、原址验收和回滚 |
| [Gateway](docs/edge.md) | 按域名转发请求，CLI 另行核对公网响应 |
| [运行观测](docs/runtime.md) | 记录已验收版本的状态、日志和恢复情况 |

## 本地验证

```sh
make check
make integration
```

集成测试只使用临时集群和私有 Unix socket，结束时清理，不需要已有数据库账号。测试覆盖并发迁移、失败回滚、跨工作区关联、成员停用、重复发布、失败版本和 HTTP 探测。

## 使用持久开发库启动 API

先准备独立的 PostgreSQL 16 空库，按[登录说明](docs/login.md)配置校验密钥和 SMTP。为当前终端设置 `DEPLOYPOP_DATABASE_URL`，可使用本机 socket 连接和现有的本地认证。以下命令假设当前用户有本地建库权限。

```sh
createdb deploypop_dev
export DEPLOYPOP_DATABASE_URL='dbname=deploypop_dev'
make migrate
make run
```

另开终端验证服务。

```sh
curl -i http://127.0.0.1:8080/healthz
curl -i http://127.0.0.1:8080/readyz
```

| 配置 | 用途 |
| --- | --- |
| DEPLOYPOP_DATABASE_URL | 必填，pgx 连接 URL 或键值配置。按进程注入。避免写入 Git、命令参数和日志。 |
| DEPLOYPOP_SOURCE_DIR | 可选。专供此数据库和单个 API 实例使用的私有绝对路径，预先创建并设置权限 0700。未设置时不注册应用和源码接口。清理器会删除其中无引用的自动命名 ZIP，禁止指向已有资料目录。 |
| DEPLOYPOP_LISTEN_ADDR | 默认 127.0.0.1:8080，可指定 IP 和端口。 |

`/healthz` 只检查进程。数据库不可达、缺少迁移、迁移历史未知或校验不一致时，`/readyz` 返回 503。检查不扫描表内容。API 不自动执行迁移。非开发环境为迁移工具单独授予建表权限，当前 API 的健康检查仅需连接、schema 使用权和迁移记录读取权。不要复用业务数据库或面板数据库。

`make build` 输出 `bin/api`、`bin/build-agent`、`bin/publisher`、`bin/gateway` 和 `bin/migrate`。迁移文件按三位编号依次追加，发布后不可改写。每次执行在同一事务里取得锁、核对历史并应用待执行 SQL。失败整批回滚，已提交的结构变更需通过后续迁移处理。生产变更前应独立备份和验证恢复。
