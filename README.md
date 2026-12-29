# DeployPop Server

[简体中文](README.zh-CN.md) · [System overview](https://github.com/deploypop/.github/tree/main/architecture) · [OpenAPI](api/openapi.yaml) · [Migrations](internal/postgres/migrations)

This is the Go backend for DeployPop. It authorizes uploads, queues isolated builds and verifies a new release at the app’s existing URL.

**Want to publish a web app?** Start with the [CLI quickstart](https://github.com/deploypop/cli#quickstart). Verify your email to register for free on the hosted service. Each account can publish 10 static sites and one backend app (Node.js or Go). Only Node.js supports managed databases. For Go projects with external modules, [check the builder’s dependency settings](docs/build.md#go-modules) before uploading. Anyone can visit a deployed app.

## Local development

Use Go 1.26, Make, Bash, Python 3, a C compiler for the race detector and local PostgreSQL 16 binaries. Run as a regular user. If needed, set `PG_BIN` to the directory containing `initdb` and `pg_ctl`.

```sh
make dev
```

This starts a temporary PostgreSQL cluster, applies migrations and runs the API on the loopback interface. In another terminal, check the process and database readiness.

```sh
curl -i http://127.0.0.1:8080/healthz
curl -i http://127.0.0.1:8080/readyz
```

To try an upload, open a test project folder. With Node.js 20+, npm and a system credential store, run the following in a POSIX shell.

```sh
DEPLOYPOP_PROFILE=localdemo npx deploypop deploy --local
```

Read the code from the newest `.eml` in the local inbox printed by `make dev`. No email is sent. Review the files and confirm. **The default demo stops at the build queue.** It does not start workers or issue a public URL.

Ctrl+C removes the temporary database, inbox and uploaded sources. Local CLI bindings survive. Before reusing the test folder with a fresh database, clear its binding with `DEPLOYPOP_PROFILE=localdemo npx deploypop unlink`.

## How a release works

| Component | Responsibility |
| --- | --- |
| [API](docs/login.md) | Authenticate the device, check workspace access and record a release. |
| [Build Agent](docs/build.md) | Build in a sandbox and return the image digest. |
| [Publisher](docs/publisher.md) | Start a candidate, check it and switch the existing route. |
| [Gateway](docs/edge.md) | Route requests by hostname. The CLI checks the public response. |
| [Runtime monitoring](docs/runtime.md) | Track the verified version, logs and recovery separately from new attempts. |

See the [resource model](docs/architecture.md) and [persistent development setup](README.zh-CN.md#使用持久开发库启动-api) in Chinese. The hosted service and the source in this checkout can differ.

## Tests

```sh
make check
make integration
```

The integration suite creates a separate temporary cluster on a private Unix socket. No existing database account is needed.
