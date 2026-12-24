# DeployPop Server

DeployPop 的 Go 服务端。当前提供 HTTP 健康检查、PostgreSQL 迁移和按工作区授权的应用状态查询。已接入邮箱验证码、个人工作区和设备会话，支持创建应用、登记发布、接收源码和排队。可选 [Build Agent](docs/build.md) 已接通隔离构建、npm 缓存和镜像交付。接入 [Publisher 和 Gateway](docs/publisher.md) 后，可在私有环境首次部署、原址更新、验收和回滚。已接入[运行状态、日志与自动恢复](docs/runtime.md)。[公网 HTTPS](docs/edge.md) 和[真实邮箱邀请](docs/login.md)已进入受控内测。

[登录与发信配置](docs/login.md) · [架构与资源模型](docs/architecture.md) · [OpenAPI 3.1](api/openapi.yaml) · [数据表](internal/postgres/migrations/001_core.sql)

[受邀账号应用限额](docs/architecture.md#受邀用户的应用限额)已在隔离环境验证。静态目录和 Vite 共 10 个，所有 Node.js 应用共 1 个。应用继续公开访问。

## 本地验证

使用 Go 1.26、Make 和支持竞态检测的 C 编译器。集成测试还需要 Bash、Python 3 和 PostgreSQL 16 的本机二进制文件。请以普通用户运行。

```sh
make check
make integration
```

找不到 pg_config 或安装了多个版本时，用 `PG_BIN=/path/to/postgresql/16/bin make integration`。测试在临时目录初始化只监听私有 Unix socket 的数据库，使用独立测试库，不读取应用的连接配置。结束时停库并删除临时目录。测试覆盖并发迁移、失败回滚、跨工作区关联、成员停用、重复发布、失败版本和实际 HTTP 探测。

## 快速启动

运行 `make dev`，自动创建临时数据库、执行迁移并在 127.0.0.1:8080 启动 API。在 [CLI](https://github.com/deploypop/cli) 中执行 `node bin/deploypop.js deploy /path/to/app --local`，从终端提示的本地收件箱获取验证码，不发送外部邮件。按提示确认上传后，CLI 显示版本号和排队状态。按 Ctrl+C 退出时清除本次数据库、邮件和源码。CLI 如需切换到新临时库，先解除旧目录绑定。开发和集成测试先查 PG_BIN，再查 .local/pg/bin 和 pg_config。两种命令都不需要现有数据库账号。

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
