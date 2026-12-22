# dsh-apihub · 模型枢纽网关

一个轻量的本地 **LLM API 网关**：把多家上游模型收拢成三个常用协议入口，按 **席位令牌** 做模型授权与默认模型，并记录每次调用的用量。

它是 [派塔台（dsh-pi-tower）](https://github.com/chinaantonyfeng/dsh-pi-tower) 里「模型枢纽」页面的后端引擎，也可以独立运行、给任意 OpenAI / Anthropic 兼容的 CLI 或客户端使用。**不依赖 DeepSeek Harness**。

> 这是从作者内部使用的网关中抽出的**网关核心**并做了去机器化：不含 Web 控制台、不含对话台 / CLI 桥接层、不含任何真实密钥或内部部署信息。

## 它做什么

- **三种协议入口**
  - `POST /v1/chat/completions`（OpenAI Chat，兼容旧式 `/v1/completions`）
  - `POST /v1/responses`（OpenAI Responses，Codex 等客户端用）
  - `POST /v1/messages`（Anthropic Messages，Claude Code / Pi 等客户端用）
  - 辅助端点：`POST /v1/messages/count_tokens`（本地粗估）、`GET /v1/models`（按令牌 ACL 过滤、去重、隐藏停用渠道的模型）
- **渠道 / 模型池**：一条渠道 = 协议 + baseURL + 上游 API key（AES 加密存库）+ 优先级 + 启用开关；一个模型 = 渠道 + 上游模型 id + 显示名 + 上下文长度。同一个显示名可以按不同协议登记在多条渠道上，网关按「同协议优先、再按优先级」选路。
- **席位（agent）与令牌**：每个使用方一个 agent、各自独立的 `zh-…` 令牌（库里只存 SHA-256 哈希与尾号，明文只在创建时返回一次）。
- **模型 ACL 与默认模型**：每个 agent 可单独设置「允许哪些模型行」与「默认模型」；请求里省略 `model` 时自动补默认模型；越权模型返回 403 `model_not_allowed`。
- **流式与工具**：同协议 SSE 原样透传；跨协议（Responses / Anthropic ↔ Chat）带**真正的流式翻译**（文本增量、工具调用参数增量、思考/usage/finish 事件），工具调用与工具结果在三种协议间转换。
- **稳定性**：上游 429 / 5xx 自动重试；HTTP 200 空壳（无正文、无工具调用、0 token）不再当成功，重试后仍为空则换渠道或返回 502；上游报错统一成 OpenAI 风格的错误体。
- **用量记账**：每次请求记录 agent、模型、渠道、提示/补全 token、耗时、状态码、错误摘要；`/admin/api/usage` 提供汇总与最近记录。**只记账，不扣费**——没有余额、配额、倍率、分组。

## 不包含什么

- 没有 Web 控制台 / 对话台 / 附件上传 / 终端桥接（这些是作者内部另一套东西，不在本仓库）。所有配置通过下面的 **管理 REST API** 完成，派塔台已经把这些接口封装成了图形界面。
- 不转发 Gemini 原生协议，不支持 embeddings / images / audio / rerank 等非对话端点。
- 不做计费与配额；没有限流与渠道健康探测定时任务。
- 不内置任何上游渠道、模型、令牌或密钥。首次启动是一个空库。

## 构建

需要 **Go 1.27+**（纯 Go 的 SQLite 驱动 `modernc.org/sqlite`，不需要 CGO，也不需要安装 C 编译器）。

```bash
go build -trimpath -o bin/apihub ./cmd/hub
# Windows: bin\apihub.exe；可加 CGO_ENABLED=0
```

跨平台交叉编译示例：`GOOS=windows GOARCH=amd64 go build -trimpath -o apihub.exe ./cmd/hub`。

测试：`go test ./...`；静态检查：`go vet ./...`。

## 运行

```bash
./bin/apihub -addr 127.0.0.1:3111 -db ./data/hub.db -key ./data/hub.key
```

| 参数 | 默认 | 说明 |
|---|---|---|
| `-addr` | `127.0.0.1:3111` | 监听地址。只给本机用就别改成 `0.0.0.0`；要跨机访问请放在带 TLS 与访问控制的反向代理后面 |
| `-db` | `~/.apihub/hub.db` | SQLite 数据库（首次启动自动建表） |
| `-key` | `~/.apihub/hub.key` | 渠道 API key 的 AES 加密密钥文件（首次启动自动生成） |
| `-admin-token` | 空 | 管理令牌。留空时依次读环境变量 `APAPI_ADMIN_TOKEN`、数据目录下的 `hub.tok`（不存在则随机生成并写入，权限 600） |
| `-config` | 空 | JSON 配置文件（命令行显式给出的参数优先） |
| `-log-level` | `info` | 日志级别 |

其他环境变量：

- `APAPI_ADMIN_TOKEN`：管理令牌（等价于 `-admin-token`）。
- `HUB_ADMIN_USER` / `HUB_ADMIN_PASS`：可选，首次启动时创建管理台账号（用于 `/admin/api/login` cookie 会话；只给脚本/派塔台用的话不需要账号，直接 Bearer 管理令牌即可）。`HUB_ADMIN_PASS` 为空时会尝试读数据目录下的 `hub.pw`。

启动后自检：

```bash
curl http://127.0.0.1:3111/healthz
# {"ok":true,"service":"apihub"}

curl -H "Authorization: Bearer $(cat ~/.apihub/hub.tok)" http://127.0.0.1:3111/admin/api/overview
```

> 数据目录里的 `hub.db`、`hub.key`、`hub.tok` 都是敏感文件：`hub.key` 丢了库里的上游 key 解不开，`hub.tok` 泄露等于管理面失守。请限制文件权限并做好备份，不要提交到版本库。

## 管理 API（`/admin/api/*`）

除 `login` / `logout` / `whoami` 外都需要管理令牌：`Authorization: Bearer <admin token>`（也接受 `X-Admin-Token` 或登录后的 `hub_sess` cookie）。

| 路径 | 方法 | 作用 |
|---|---|---|
| `/admin/api/channels` | GET / DELETE `?id=` | 列出 / 删除渠道 |
| `/admin/api/channel` | POST | 新增或更新渠道（`id=0` 新增）：`name`、`protocol`（`openai-chat` / `openai-responses` / `anthropic`）、`base_url`、`api_key`、`enabled`、`priority`、`note` |
| `/admin/api/models` | GET / DELETE `?id=` | 列出（带渠道与协议信息）/ 删除模型 |
| `/admin/api/model` | POST | 新增或更新模型：`channel_id`、`model_id`、`display_name`、`context_len`、`enabled` |
| `/admin/api/agents` | GET / DELETE `?id=` | 列出 / 删除 agent |
| `/admin/api/agent` | POST | 新增或更新 agent：`name`、`note`、`enabled` |
| `/admin/api/tokens` | GET / POST `?agent_id=` / DELETE `?id=` | 列出令牌（只回尾号）/ 为 agent 新建令牌（响应里含**一次性明文** `token`）/ 吊销 |
| `/admin/api/acl` | GET / POST | 读全部授权；POST `{agent_id, model_ids, default_model_id}` 覆盖某 agent 的允许模型与默认模型（会保留/回落默认标记） |
| `/admin/api/usage` | GET | 用量汇总与最近请求 |
| `/admin/api/overview` | GET | 渠道 / 模型 / agent / 令牌计数 |
| `/admin/api/login`、`/logout`、`/whoami`、`/password` | POST/GET | 可选账号会话管理 |

空列表在部分接口里会序列化成 `null`，客户端按空数组处理即可。

### 最小手工示例

```bash
BASE=http://127.0.0.1:3111
ADMIN="Authorization: Bearer $(cat ~/.apihub/hub.tok)"

# 1) 建一条 OpenAI Chat 渠道（上游 key 只经此接口写入，库里加密存储）
curl -sS -H "$ADMIN" -H "Content-Type: application/json" -X POST "$BASE/admin/api/channel" -d '{
  "name": "my-openai-upstream", "protocol": "openai-chat",
  "base_url": "https://api.example.com/v1", "api_key": "UPSTREAM_KEY",
  "enabled": true, "priority": 100
}'

# 2) 在它下面登记模型（channel_id 用上一步返回的 id）
curl -sS -H "$ADMIN" -H "Content-Type: application/json" -X POST "$BASE/admin/api/model" -d '{
  "channel_id": 1, "model_id": "deepseek-v4.1-flash-1214",
  "display_name": "deepseek-v4.1-flash-1214", "context_len": 500000, "enabled": true
}'

# 3) 建席位 agent 与令牌（响应里的 token 只出现这一次，请立即保存）
curl -sS -H "$ADMIN" -H "Content-Type: application/json" -X POST "$BASE/admin/api/agent" -d '{"name":"my-seat","enabled":true}'
curl -sS -H "$ADMIN" -X POST "$BASE/admin/api/tokens?agent_id=1"

# 4) 授权并设默认模型
curl -sS -H "$ADMIN" -H "Content-Type: application/json" -X POST "$BASE/admin/api/acl" -d '{
  "agent_id": 1, "model_ids": [1], "default_model_id": 1
}'

# 5) 用席位令牌调用（省略 model 时用默认模型）
curl -sS -N "$BASE/v1/chat/completions" -H "Authorization: Bearer zh-…" -H "Content-Type: application/json" -d '{
  "messages": [{"role":"user","content":"你好"}], "stream": true
}'
```

## 与派塔台（dsh-pi-tower）一起用

派塔台的「模型枢纽」页会调用本网关的 `/admin/api/*` 与 `/v1/models`：

- 渠道 / 模型池：新增、编辑、删除、启用、优先级；
- 席位分配：为 Claude Code / Codex / Hermes / Pi / OpenClaw / OpenCode 六个席位分别建 agent 与独立令牌、设允许模型 / 默认模型 / 思考档位；
- 「应用并同步六席」：把各席 baseUrl、令牌、默认模型与模型表写进对应 CLI 的配置（写前备份）。

派塔台侧配置（`cordis.patch.yml` 的 `ai-panel.config`）：

```yaml
router:
  baseUrl: 'http://127.0.0.1:3111'
  tokenEnv: LLM_ROUTER_KEY
hubAdminTokenFile: '<数据目录>/hub.tok'   # 或凭据 HUB_ADMIN_TOKEN / router.adminTokenFile
```

网关本身不知道「六个席位」这回事：席位名、分配与令牌同步都在派塔台那边。任何遵守 OpenAI Chat / Responses 或 Anthropic Messages 协议的客户端，只要拿到一个席位令牌，都可以直接连本网关。

## 协议与已知边界

- 上游渠道支持 `openai-chat`、`openai-responses`、`anthropic` 三种。跨协议时：Responses / Anthropic → Chat 有流式翻译；其余组合仍可能走「先收完整响应再合成 SSE」的兜底，工具调用保真度以实际测试为准。
- 不同上游对工具 schema、思考块、缓存控制、模型名（大小写、前缀）的脾气不同，代码里保留了一些兼容清洗（例如只对特定域名做 MiniMax 工具清洗、按渠道协议保留/剥离字段）。接新上游时请先小流量验证流式、工具调用、图片输入与长输出。
- `count_tokens` 是本地按字符数的粗略估算，不是上游精确 tokenizer，只适合给客户端估算上下文占用。
- 管理 API 与数据目录是**本机信任边界**：默认只监听 `127.0.0.1`。如果要暴露到局域网 / 公网，请自行加 TLS、防火墙、反向代理与访问日志，并定期轮换 `hub.tok` 与席位令牌。
- 目前只在 Windows 上做过实际构建与运行验证；代码是纯 Go，理论上可在 Linux / macOS 上构建运行，但未逐一实测。

## 目录

| 路径 | 内容 |
|---|---|
| `cmd/hub/main.go` | 入口：启动 HTTP、网关端点、管理面、令牌文件 |
| `internal/config` | 命令行 / JSON 配置与默认值 |
| `internal/crypto` | 上游 API key 的 AES 加解密与密钥文件 |
| `internal/store` | SQLite schema 与渠道 / 模型 / agent / 令牌 / ACL / 用量 / 会话存储 |
| `internal/proxy` | 三个协议入口、同协议透传、跨协议格式转换与流式翻译、重试与用量记录 |
| `internal/admin` | 管理 REST API（渠道、模型、席位、令牌、ACL、用量）与可选的账号会话 |

## 许可

[MIT](LICENSE) · 与 DeepSeek、Anthropic、OpenAI、MiniMax 等厂商无关联，未获其授权或背书。使用者自行确保上游服务条款允许相应转发方式。
