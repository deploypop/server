# DeployPop Server 开发约定

- 涉及资源归属、发布或数据表前，阅读 [ADR 002](docs/architecture.md) 和[资源图](docs/resource-model.svg)。变更时同时更新约束、图和测试。
- API 从认证身份检查有效成员权限，禁止仅凭请求中的资源 ID 授权。区分最近发布、已验证版本和实际运行状态。
- 使用 pgx 和显式 SQL。已发布迁移只能追加。测试只操作隔离的临时数据库。
- API 变化同步维护 api/openapi.yaml。提交前执行 make check 和 make integration。
- 本仓库公开。不要提交凭据、连接资料、真实用户数据、内部实验记录或未脱敏的日志。
