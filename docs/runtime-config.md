# 应用配置与公网 HTTPS 出口

已在单节点 Docker Swarm 配合 gVisor 实测。无需给用户应用开通业务数据库。现有三个角色 API、Publisher 和 Gateway 维持分工，另运行一个专用出口进程。不得将出口作为公开网站部署。

## 配置导入

1. 迁移 020 只追加 releases 列。管理员通过密钥管理服务生成独立的 32 随机字节密钥，写成 64 个十六进制字符。API 与 Publisher 只读挂载同一密钥文件，限制为运行账户独占，DEPLOYPOP_RUNTIME_KEY_FILE 指向该文件。与数据库、源码和构建机分开保管与备份。切勿直接替换平台主密钥，旧密文仍需原密钥解密。主密钥在线轮换尚未实现。
2. 已登录客户端先 GET /v1/runtime-config 确认服务支持。公开入口须启用 HTTPS 并禁记请求体。POST /v1/apps/{app}/releases 的 runtime_config 只在用户确认后提交，通过独立的登记请求发送，源码另传。base 为当前已验收版本 ID，首次为空。keep 指定沿用名称，set 指定新增或替换值，其他项在新版验收成功后移除。禁止保留名、空值和多行值。旧客户端不能静默清空已配置的应用。
3. 服务端按工作区成员授权并锁定服务。使用标准库 AES-GCM，绑定服务和版本，幂等摘要带密钥。API 返回配置名称和是否受理。构建任务不含值。运行时由 Publisher 将内容经标准输入交给独立 Swarm secret，仅读挂载到候选实例，启动时按单行读取，不执行配置内容。此类应用禁用容器标准输出日志采集，仍有状态、版本和错误代码。能修改应用代码的人也能读取配置，应使用最小权限凭证。
4. 更新失败保持已验收配置。回滚代码时沿用当前配置，不恢复旧密钥。旧版本密文在新版本验收后清除，失败或取消的密文由维护任务清理。退役服务后清理 secret，删除时按服务及操作标签复核。用户轮换第三方凭证后应在来源端撤销旧凭证。

## 出口部署条件

在 Swarm 管理端独立运行名为 dp-egress 的容器。使用受信构建的 cmd/egress 二进制，禁止公开映射端口、宿主网络、Docker 套接字、凭据或宿主目录。单独提供可出网的受限桥接网络，不与管理服务共享。启动前校验容器身份、镜像及网络策略。API 和构建器不使用这个出口。

- DEPLOYPOP_APP_CIDRS 为工作负载专用的私有 IPv4 来源网段。DEPLOYPOP_DENY_CIDRS 至少列出所有平台和管理端公网地址段，两个字段都必须提供，逗号分隔 CIDR。限制对外防火墙只允许受控 DNS 和公开目的的 TCP 443，禁止经 NAT 回流管理面。为出口另设流量预算。独立域名经其他公共 CDN 访问仍需应用自身鉴权。
- Publisher 设置 DEPLOYPOP_HTTPS_EGRESS=1 后，新发布的 Node.js 和 Go 服务自动配置 HTTPS_PROXY，用户不用填写域名白名单。原有服务需重新发布。保持应用只挂内部网络。发布器在每个应用独立的私有 /24 overlay 上固定最后一个可用地址（.254），核对 Docker 实际地址、指定地址和网络 ID，将该地址记入验收记录，端口为 3128。其他掩码、地址占用或漂移均停止新发布。这样无需沙箱访问 Docker 内置 DNS，重启也能保留地址。不要在仍有已启用应用时移除出口。关闭前需在保持出口可用的环境中制定迁移计划。
- 只支持域名 CONNECT 到 443，校验全部 IPv4 结果，连接选定的具体地址。拒绝 IP 字面量、私网、链路本地、保留段和平台网段。TLS 由客户端验证，出口不解密内容。每连接每方向上限 32 MiB，最长 120 秒，全局并发上限 128。无逐租户计量或限速。代理依赖 Node 内置客户端支持 NODE_USE_ENV_PROXY（22.21+ 或 24.5+）或库主动支持代理。Go 默认 HTTP transport 支持 HTTPS_PROXY。直连套接字、IPv6-only、非标准端口、内网 API 需要另行设计。

## 验证与待办

运行 make check 与 make integration。可以额外设置 DEPLOYPOP_TEST_PUBLIC=1 单独运行 go test -count=1 -run LivePublic -v ./internal/egress，对 example.com 发起无凭证 HTTPS 请求。真实 Swarm 验收要检查容器 DNS、运行镜像版本和 CA 信任、配置挂载、旧应用更新、失效回收、跨租户隔离和出口断开。发布器的根路径探测只验版本可达。业务接口失败若不影响应用就绪状态，仍需另测，平台不会代替用户登录。托管版可从签名通过并核对摘要的 publisher 制品构造独立镜像，用参数 https-egress 运行同一出口实现。该进程无法访问发布器使用的配置、目录或套接字。出口容器、独立防火墙和密钥需另行安装和检查，平台切换不会自动更新它们。

## 托管升级

自建源码的 internal/runtimecfg/hosted.json 保持 false。只有受审的托管版 API 和 Publisher 源码包将该项固定为 true。两者都从 /etc/deploypop/runtime/key 读取独立密钥，同时不接受覆盖路径和出口开关。隔离预检的 API 不启用上传。切换前完成独立加密备份和恢复比对。升级管理模块 release_data.py 后，019 记录按 020 默认值比对，已配置记录仍校验密文、名称及绑定。先用副本验证升级和兼容包。

运行中保持出口进程、固定地址和密钥可用。启用后如有新配置写入，退回不识别配置的旧版程序前须冻结发布，保留配置密钥和现役服务，另行核对所有已配置应用。旧版不能处理带配置的更新和回滚。

## 独立测试机上的出口容器

以下命令仅供新的隔离 Linux Swarm 管理机。先在运维环境配置专用来源网段和拒绝网段，确认出网防火墙已生效。镜像构建上下文只有静态二进制和 Dockerfile。启动后将进程接入独立桥接网络，不映射端口。由发布器将其连接到各应用的内部网络。正式环境仍需签名发行和独立验收。

```sh
set -eu
: "${DEPLOYPOP_APP_CIDRS:?missing workload subnets}"
: "${DEPLOYPOP_DENY_CIDRS:?missing platform exclusions}"
stage="$(mktemp -d)"
CGO_ENABLED=0 GOOS=linux go build -trimpath -o "$stage/egress" ./cmd/egress
cp cmd/egress/Dockerfile "$stage/"
docker build -t dp-egress:local-test "$stage"
docker network create dp-egress-uplink
docker run -d --name dp-egress --network dp-egress-uplink --read-only \
  --cap-drop ALL --security-opt no-new-privileges --pids-limit 128 \
  --memory 192m --cpus 1 --restart unless-stopped \
  -e DEPLOYPOP_APP_CIDRS -e DEPLOYPOP_DENY_CIDRS dp-egress:local-test
```
