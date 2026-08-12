# adobe2api-go

轻量、高并发的 Adobe 图片 API 网关。仅包含图片能力，不包含任何视频模型或视频任务代码。

## 支持的接口

- OpenAI Images：`POST /v1/images/generations`、`POST /v1/images/edits`
- OpenAI Chat 图片：`POST /v1/chat/completions`
- Gemini：`GET /v1beta/models`、`POST ...:generateContent`、`POST ...:streamGenerateContent`
- 原生异步任务：`POST /api/v1/generate`、`GET /api/v1/generate/{task_id}`
- 模型与实体：`GET /v1/models`、`/v1/entities`
- 管理与监控：后台、Token、刷新档案、配置、日志、队列、`/healthz`、`/readyz`、`/metrics`

旧视频模型请求固定返回 `400 unsupported image model`。

## Docker Compose 部署

```powershell
Copy-Item config/config.example.json config/config.json
docker compose up -d --build
```

默认监听 `127.0.0.1:6001`。管理后台为 `http://127.0.0.1:6001/`，首次启动前务必修改 `config/config.json` 中的 API key、管理员密码和 session secret。

配置、Token、刷新档案和日志都位于挂载的 `config/`、`data/` 目录，不需要数据库、Redis 或对象存储。

默认启用 7890 代理，Adobe 提交、上传、轮询、图片下载、积分查询和 Token 刷新请求都会经过该代理。本机二进制使用 `http://127.0.0.1:7890`；Compose 默认通过 `ADOBE2API_PROXY=http://host.docker.internal:7890` 访问宿主机代理。Linux 上的代理程序必须允许 Docker 网桥访问，也可在 `.env` 中把 `ADOBE2API_PROXY` 改成实际可达地址。

## 结果交付

- `image_delivery_mode=remote_url`：默认直接返回 Adobe 临时 URL，不下载、不落盘，延迟与服务器负担最低。
- `image_delivery_mode=local_url`：服务下载到 `data/generated` 并返回 `/generated/...` 稳定地址。
- 请求明确指定 `response_format=b64_json` 或 `base64`：下载并以内联 Base64 返回，优先级高于服务默认值。

本地 URL 和 Base64 下载会立即执行；单个请求由 `image_memory_budget_mb` 内存上限和请求体硬上限保护进程内存。

## 并发模型

服务内部不设置全局、单请求、单 Token 或阶段 Worker 并发上限，也没有 submit/poll/download 有界任务队列。每个请求的所有图片 Output 都会立即启动，轮询等待由单个定时堆调度，不占用工作线程。入口并发、排队和过载保护由反向代理或调用方统一控制。

Token 的 429 冷却、认证/额度状态以及单请求 Base64 内存上限仍然生效；这些是上游错误处理和单任务内存保护，不是任务并发配额。

## 管理后台

后台基于本地嵌入的 Tabler 1.4 构建，包含 Token、Cookie、图片任务、请求日志、
代理与系统配置以及运行管理。Python 原版功能到新版页面和 API 的逐项映射见
[`docs/admin-feature-parity.md`](docs/admin-feature-parity.md)。

## 本地开发

要求 Go 1.23 或更新版本。

```powershell
go mod tidy
go test ./...
go test -race ./...
go run ./cmd/adobe2api
```

## 监控

- `/healthz` 只表示进程存活。
- `/readyz` 在 drain、没有可用 Token 或配置不可读时返回 503。
- `/metrics` 输出 Prometheus 文本格式，不要求部署 Prometheus。
- 管理后台可查看各运行阶段、Token 占用、冷却与日志统计，并执行 drain/resume、取消任务、清冷却和清理存储。

## 迁移

1. 从 Python 项目复制 `config/tokens.json`，并按需导入 Cookie 刷新档案。
2. Go 服务先绑定新端口，使用伪上游测试和少量真实请求确认 payload、TLS 指纹及额度行为。
3. 反向代理分批切流到 Go 服务；URL 返回模式优先灰度。
4. 发生问题时将入口切回 Python 服务。两个项目目录和 Git 历史相互独立。

多实例部署时必须把 Token 池静态分片，避免不同实例同时使用相同 Adobe 账号；本项目不引入跨实例协调组件。
