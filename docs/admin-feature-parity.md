# 管理后台功能覆盖清单

本清单以 Python 版 `static/admin.html`、`static/admin.js` 和
`api/routes/admin.py` 为基线，记录 Go 版后台的功能入口与 API。新版界面采用
本地嵌入的开源 Tabler 1.4 设计系统，不依赖 CDN。

## Token 管理

| 原版功能 | 新版入口 | Go API | 状态 |
|---|---|---|---|
| Token 列表、总数、可用数、积分合计 | Token 管理 | `GET /api/v1/tokens` | 已覆盖 |
| 单个/批量粘贴导入 | 添加 Token | `POST /api/v1/tokens/batch` | 已覆盖 |
| TXT/JSON 多文件导入 | 添加 Token弹窗 | `POST /api/v1/tokens/batch` | 已覆盖 |
| 分页、全选和跨页选择 | Token 表格 | 前端分页 | 已覆盖 |
| 单个启用/停用、删除 | 行操作 | `PUT/DELETE /api/v1/tokens/{id}...` | 已覆盖 |
| 单个立即刷新和自动刷新开关 | 行操作 | `POST /refresh`、`PUT /auto-refresh` | 已覆盖 |
| 单个/批量刷新积分 | 行操作、页工具栏 | `/credits/refresh`、`/credits/refresh-batch` | 已覆盖 |
| 批量删除 | 选择工具栏 | `POST /tokens/delete-batch` | 已覆盖 |
| 导出 Token JSON | 页工具栏、导出弹窗 | `POST /tokens/export` | 已覆盖 |
| 按选中 Token 导出关联 Cookie | 页工具栏、导出弹窗 | `POST /refresh-profiles/export-cookies` | 已覆盖 |
| 状态、有效期、冷却、活动任务和失败信息 | Token 表格、总览 | `GET /api/v1/tokens` | 已覆盖 |

## Cookie 管理

| 原版功能 | 新版入口 | Go API | 状态 |
|---|---|---|---|
| Cookie 档案列表和刷新状态 | Cookie 管理 | `GET /api/v1/refresh-profiles` | 已覆盖 |
| Cookie 字符串导入 | 导入 Cookie | `POST /import-cookie` | 已覆盖 |
| 浏览器 Cookie 数组 JSON 导入 | 导入 Cookie | `POST /import-cookie` | 已覆盖 |
| 原版导出 JSON 回导 | 导入 Cookie | `POST /import-cookie-batch` | 已覆盖 |
| TXT/JSON 多文件和批量导入 | 导入 Cookie | `POST /import-cookie-batch` | 已覆盖 |
| 导入后立即刷新，失败仍保留档案 | 导入流程 | 刷新档案服务 | 已覆盖 |
| 单个立即刷新、启用/停用、删除 | 行操作 | `/refresh-now`、`/enabled`、`DELETE` | 已覆盖 |
| 批量启用、停用和删除 | 选择工具栏 | `/enabled-batch`、`/delete-batch` | 已覆盖 |
| 导出全部或选中 Cookie JSON | 页工具栏、导出弹窗 | `POST /export-cookies` | 已覆盖 |

## 配置与代理

| 原版功能 | 新版入口 | Go API | 状态 |
|---|---|---|---|
| 服务 API Key、管理员账号密码、公共地址 | 接入与安全 | `GET/PUT /api/v1/config` | 已覆盖 |
| Adobe API Key 和提交/上传/蒙版/实体地址 | 接入与安全 | `GET/PUT /api/v1/config` | 已覆盖 |
| 启用代理、代理地址 | 代理与交付 | `GET/PUT /api/v1/config` | 已覆盖 |
| 代理连通测试 | 测试代理 | `POST /api/v1/config/proxy-test` | 已覆盖 |
| 生成超时和轮询间隔 | 代理与交付 | `GET/PUT /api/v1/config` | 已覆盖 |
| 默认及模型独立图片质量 | 代理与交付 | `GET/PUT /api/v1/config` | 已覆盖 |
| 重试开关、次数、退避和错误条件 | 重试与容错 | `GET/PUT /api/v1/config` | 已覆盖 |
| Token 轮换、429/网络/Submit/下载重试 | 重试与容错 | `GET/PUT /api/v1/config` | 已覆盖 |
| 刷新间隔、自动补号 | 存储与日志 | `GET/PUT /api/v1/config` | 已覆盖 |
| 生成文件空间、低水位、TTL 和当前占用 | 存储与日志 | `GET /api/v1/config` | 已覆盖 |
| 日志保留、请求体和单任务内存限制 | 存储与日志 | `GET/PUT /api/v1/config` | 已覆盖 |
| remote/local URL 交付模式 | 代理与交付 | `GET/PUT /api/v1/config` | Go 新增 |

代理默认配置为 `http://127.0.0.1:7890`。Adobe 提交、上传、轮询、图片下载、
Token 刷新和积分查询统一读取动态代理配置。

## 图片任务、日志和运行管理

| 原版功能 | 新版入口 | Go API | 状态 |
|---|---|---|---|
| 图片 Output 阶段、进度、Token、Job ID | 图片任务 | `GET /api/v1/image-queue` | 已覆盖 |
| 自动刷新和手动刷新 | 图片任务 | `GET /api/v1/image-queue` | 已覆盖 |
| 取消本地任务 | 行操作 | `POST /api/v1/runtime/cancel/{id}` | Go 新增 |
| 请求、失败、延迟和图片质量统计 | 请求日志 | `GET /api/v1/logs/stats` | 已覆盖 |
| 运行中任务 | 请求日志 | `GET /api/v1/logs/running` | 已覆盖 |
| 完整提示词搜索、仅错误筛选和分页 | 请求日志 | `GET /api/v1/logs` | 已覆盖 |
| 完整提示词弹窗 | 提示词单元格 | 本地交互 | 已覆盖 |
| 请求/错误详情、缩放和复制 | 日志行操作 | `GET /api/v1/logs/errors/{code}` | 已覆盖 |
| 图片预览、打开原图和下载 | 日志行操作 | 结果 URL | 已覆盖 |
| 清空日志 | 请求日志 | `DELETE /api/v1/logs` | 已覆盖 |
| 排空/恢复、清除 Token 冷却、立即清理存储 | 运行总览 | `/api/v1/runtime/*` | Go 新增 |
| 健康、就绪、Prometheus 和 Ops API | 独立端点 | `/healthz`、`/readyz`、`/metrics`、`/api/v1/ops/*` | Go 新增 |

## 按后续要求移除

- 视频统计、视频模型、视频任务和视频配置不迁移。
- 原版每 Token、每请求、批量导入和线程池并发参数不迁移。Go 服务内部不设
  生成并发配额，每个 Output 立即执行，由调用方或反向代理控制入口并发。
- Token 冷却、重试、超时、单任务文件大小和内存上限继续保留；这些属于错误
  恢复与资源边界，不是并发控制。
