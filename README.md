# sub_RAG_goagent

sub_RAG_goagent 是一个基于 Go 和 Vue 的个人知识库助手。它结合向量与关键词检索，能查找资料、阅读原文、创建和修订 Markdown 文档。新会话默认由 Go 进程内的 Agent 运行，旧会话可通过 HTTP 接入 Hexgent。

## 架构

- `cmd/server` 装配 HTTP 服务和后台任务。 `internal/workspace` 处理认证、工作区与文档接口、上传和 Capability。
- `internal/agent` 维护会话、Run、命令与回执，转发 SSE 并在空闲时每 10 秒发送心跳。命令 ACK 确认 Runtime 的接收结果，持久化的 Lifecycle 事件推进 Run 状态。
- `internal/rag` 管理解析、切块、向量索引和混合检索。MySQL 保存业务记录、版本指针和 outbox，MinIO 保存文档版本和索引产物，Redis 提供会话撤销与目录写锁，RabbitMQ 投递上传任务，Qdrant 提供向量检索。
- Capability 从 `agent_run` 读取发起用户、Workspace 和工具范围。 `get_document` 按指定版本主键打开并校验源对象，再使用 Go 解析器分页。 `create_document` 和 `update_document` 共享持久化的 `(runId, callId)` 写入收据。

## 本地启动

需要 Go 1.27.4 和可连接的 MySQL、Redis、MinIO、RabbitMQ。检索还需要 Qdrant 和相应的模型服务，Agent 使用兼容 Chat Completions 的模型服务。通过 Hexgent 执行的会话需要原有 Runtime。

1. 新数据库执行 `docs/devops/mysql/sql/001-init-hex-workspace.sql`。已有数据库按部署版本补齐 `docs/devops/mysql/sql/upgrade/`，先执行 `20261210-agent-run-command.sql` 创建命令收据表，再执行 `20261210-go-harness.sql`。
2. 首次使用时将 `config.example.yaml` 复制为 `config.yaml`，替换所有 `REPLACE_` 占位值，填写模型地址、模型 ID 与密钥。也可通过下表中的环境变量覆盖。仅在接入 Hexgent 时需要配置双方一致的 Integration、Lifecycle 和 Capability Token。
3. 在项目根目录运行 `go run ./cmd/server`。服务默认监听 `127.0.0.1:8098`，健康检查为 `GET /healthz`。
4. 开发前端时，在 `frontend/` 运行 `npm ci` 和 `npm run dev`。Vite 将 `/api` 请求代理到 Go 服务。

首次使用 `docs/devops/docker-compose.yml` 时，将同目录的 `.env.example` 复制为 `.env`，填写 MySQL 和 MinIO 凭据，并保持与服务端配置一致。RabbitMQ 需另行提供。运行应用镜像时，将容器可用的配置文件只读挂载到 `/app/config.yaml`。镜像仅包含示例配置。

请将真实密钥保存在本地 `config.yaml`、`docs/devops/.env` 或部署环境中。提交时只更新不含真实凭据的示例文件。

| 变量 | 用途 |
| --- | --- |
| `HEX_WORKSPACE_CONFIG`、`HEX_WORKSPACE_LISTEN` | 配置文件路径和服务监听地址 |
| `HEX_WORKSPACE_MYSQL_DSN`、`HEX_WORKSPACE_REDIS_ADDR`、`HEX_WORKSPACE_REDIS_PASSWORD` | 数据库和缓存 |
| `HEX_WORKSPACE_MINIO_ENDPOINT`、`HEX_WORKSPACE_MINIO_ACCESS_KEY`、`HEX_WORKSPACE_MINIO_SECRET_KEY`、`HEX_WORKSPACE_MINIO_BUCKET`、`HEX_WORKSPACE_MINIO_TLS` | 对象存储 |
| `HEX_WORKSPACE_RABBITMQ_URL`、`HEX_WORKSPACE_JWT_SECRET` | 上传任务和 JWT 签名 |
| `HEX_WORKSPACE_QDRANT_URL`、`DASHSCOPE_API_KEY`、`DASHSCOPE_RERANK_API_KEY` | 向量检索、嵌入和可选重排 |
| `HEX_WORKSPACE_RAG_PROVIDER`、`SILICONFLOW_API_KEY`、`HEX_WORKSPACE_RERANK_ENABLED` | RAG 默认使用 `dashscope`。选择 `siliconflow` 可使用 `BAAI/bge-m3`（1024 维），并通过重排开关启用 `BAAI/bge-reranker-v2-m3` |
| `HEX_WORKSPACE_RAG_EVALUATION_TOKEN` | 检索评测入口 |
| `HEXGENT_RUNTIME_URL` | Go 访问 Hexgent Runtime 的地址，默认 `http://127.0.0.1:8000` |
| `HEXGENT_WORKSPACE_INTEGRATION_TOKEN` | Go 调用 Runtime 时发送的 Bearer Token |
| `HEXGENT_WORKSPACE_LIFECYCLE_TOKEN` | Hexgent 投递生命周期和权限回调时的 Bearer Token |
| `HEXGENT_WORKSPACE_CAPABILITY_TOKEN` | Hexgent 调用 Workspace Capability 网关时的 Bearer Token |

Hexgent 的 `HEXGENT_WORKSPACE_URL` 指向 Go 服务。 `HEXGENT_WORKSPACE_LIFECYCLE_URL` 和 `HEXGENT_WORKSPACE_PERMISSION_URL` 分别指向 Go 服务的 `/internal/v1/agent-runs/lifecycle` 和 `/internal/v1/agent-runs/permissions`。

SiliconFlow 使用独立的 Qdrant 集合 `hex_workspace_rag_bge_m3`。已有索引的数据库切换模型时，需要更新 MySQL 中的 `knowledge_serving_vector_space` 并用新模型重建文档索引。空数据库会在首个索引任务时登记向量空间。

Runtime 命令超时后，`POST /api/agent-runs/{runId}/reconcile` 从最近的命令收据和生命周期序号开始对账，也支持指定 `?commandId=...`。命令提交状态未知时，发送租约保留 15 秒，待租约到期后才可重发同一个命令 ID。生命周期回放按序执行，任意已完成 Run 的本地终态保持稳定。

## Go Harness

默认为 `--role=all`。拆分部署时，`api` 提供 HTTP 和 SSE，`worker` 处理上传和索引，`agent` 接单并运行模型和 Workspace 工具。各角色使用同一个 MySQL 数据库。

| YAML | 环境变量 | 用途 |
| --- | --- | --- |
| `agent.runtime_mode` | `HEX_WORKSPACE_AGENT_RUNTIME_MODE` | 新会话的运行时，默认 `inprocess`，可选 `remote` |
| `provider.protocol` | `HEX_WORKSPACE_PROVIDER_PROTOCOL` | `chat_completions` (default) or `responses` |
| `agent.chat_endpoint` | `HEX_WORKSPACE_AGENT_CHAT_ENDPOINT` | Full endpoint, e.g. `/v1/chat/completions` or `/v1/responses` |
| `agent.context_window` | `HEX_WORKSPACE_AGENT_CONTEXT_WINDOW` | Estimated context window, default 32768 |
| `agent.output_reserve` | `HEX_WORKSPACE_AGENT_OUTPUT_RESERVE` | Reserved model output tokens, default 4096 |
| `agent.chat_model` | `HEX_WORKSPACE_AGENT_CHAT_MODEL` | 模型 ID |
| `agent.chat_api_key` | `HEX_WORKSPACE_AGENT_CHAT_API_KEY` | 模型服务密钥，通过部署环境注入 |
| `agent.max_workers` | `HEX_WORKSPACE_AGENT_MAX_WORKERS` | 单个 Run 的只读工具并发上限，默认 8 |

相邻只读调用并行执行，写工具等待前一组完成，再独立执行。模型按原始调用顺序接收结果。单个 Run 复用工具名与规范化参数完全相同的只读结果。超过 16 KiB 的结果存入 MinIO，模型接收有字节上限的预览和 `resultRef`。

暂停在模型或工具轮次收束后生效，恢复从原会话接续。引导会结束当前轮次，将持久化的引导消息送入下一次模型请求。进程重启后，执行器接管运行中的 Run。处于 `INCOMPLETE` 的 Run 通过 Continue 校验事件记录后接续。恢复优先使用已落库的工具结果或写入回执，对仍缺结果的意图标注 `not_started`、`safe_to_retry` 或 `verify_before_retry`。已落库的人工作答沿用原审批 ID。

For in-process runs, include `remember`, `supersede_memory`, `invalidate_memory`, and `delete_memory` in the run's `allowedTools` to enable them. Each invocation uses the existing approval flow. Memory is scoped to the initiating user and workspace. Updates and revocations use the `memory_id` and `version` supplied in the active memory context.

The harness rechecks memory versions before each model request. It skips summaries and replay messages derived from revoked memories. Model context advances via compaction checkpoints. Transcript and tool recovery continue reading persisted events.

若要运行 MySQL 控制与重启集成测试，将 `H2_MYSQL_DSN` 指向测试 MySQL。测试自行创建和清理独立 schema。 H3 MySQL integration tests use the same setting.

## 与 Java 版的差异

Go 版保留前端业务路由、Hexgent HTTP 契约和原有业务表，使用 Go HTTP 服务与后台 worker，额外用 `agent_run_command` 保存命令和发送租约。M4 修复了三个并发窗口。

1. 创建 Run 先锁会话，再读取未结束的 Run。并发提交相同的待启动请求复用原 Run 和命令 ID，数据库发送租约串行化该命令的发送。
2. SSE 订阅和移除共用同一把锁，最后一个订阅退出时无法误删刚加入的订阅。Runtime 先关闭流时，Workspace 给随后到达的 Lifecycle 回调留出传输时间。
3. Capability 的写入收据、文档变更预留和上传 outbox 在同一事务提交。重试按收据读取同一个目标版本，参数不一致时返回 `IDEMPOTENCY_CONFLICT`。

## 离线验收

测试使用进程内 HTTP 服务、SQL 模拟和内存对象存储。

```powershell
$go = 'C:\Program Files\Go\bin\go.exe'
$env:GOPROXY = 'off'
& $go build ./...
& $go vet ./...
& $go test -count=1 -v ./...
```
