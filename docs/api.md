# YZ AI Gateway — 管理 API 契约

所有管理接口在 `/api` 下，JSON 请求 / 响应。认证使用 `Authorization: Bearer <jwt>`。

统一错误格式：`{"error": "message", "code": "snake_case_code"}`，HTTP 状态码 4xx/5xx。

列表接口统一：查询参数 `page`（从 1 开始）、`page_size`（默认 20，最大 200），响应 `{"items": [...], "total": N}`。
时间范围参数 `range`: `24h` | `7d` | `30d` | `custom`（配合 `from`、`to`，RFC3339；`from` 不得晚于 `to` 且跨度不超过 366 天，否则返回 400）。

数据面限速与授权：用户组与 API Key 各有每分钟请求数 / Token 数上限（0 不限），按最近 60 秒统计，请求数在准入时计数、Token 在结束时计数；超出返回 429 `rate_limited` / `token_rate_limited` 并带 `Retry-After`。Key 过期返回 401 `api_key_expired`，Key 白名单外的模型返回 403 `key_model_not_allowed`（模型列表与详情查询同样按 Key 白名单过滤）。所属用户组被停用时返回 403 `group_disabled`（不再回退到默认组）。Web 登录失败触发的用户锁定（`locked`）不影响已签发 API Key 的数据面调用，仅停用用户（`enabled:false`）会拒绝数据面调用。

数据面接口（客户端调用，API Key 认证）：`GET /v1/models`、`GET /v1/models/{id}`、`POST /v1/chat/completions`、`POST /v1/responses`、`POST /v1/messages`、`POST /v1/messages/count_tokens`、`POST /v1/embeddings`、`POST /v1/images/generations`、`POST /v1/images/edits`、`POST /v1/images/variations`、`POST /v1/<自定义路径>`（自定义 JSON 接口账号声明的路径，见下）、`GET` / `DELETE /v1/<异步任务路径>/{id}[/<子路径>]`（异步任务查询、下载与取消，见下）；Google Gemini 原生入口 `GET /v1beta/models`、`GET /v1beta/models/{model}`、`POST /v1beta/models/{model}:generateContent`、`POST /v1beta/models/{model}:streamGenerateContent?alt=sse`、`POST /v1beta/models/{model}:countTokens`（`/v1/models/{model}:generateContent` 等 `/v1` 前缀形式同样接受）。为兼容各种编程客户端：

- 认证头接受 `Authorization: Bearer`、`x-api-key`、`api-key`、`x-goog-api-key` 四种，以及 Gemini REST 风格的 `?key=` 查询参数；路径省略或重复 `/v1` 也接受；仅数据面路由支持 CORS 预检（管理与认证接口 `/api/*` 不输出通配 CORS 头），浏览器内的客户端可直连数据面。
- **模型名解析**：客户端发来的模型名依次按精确、忽略大小写、去掉厂商前缀（`anthropic/`、`openai/`、`models/` 等）、去掉 `-latest`、版本 / 日期后缀容错（`claude-sonnet-4-5-20250929` 命中映射 `claude-sonnet-4-5`，反之亦可；只接受数字或日期形态的后缀，`gpt-5-codex` 不会命中 `gpt-5`）匹配映射；日志与报表记录解析后的名称。**歧义**（多个同长候选，或仅大小写不同的多个映射）返回 400 `model_ambiguous`，不会调用上游，也不会落入透传。
- **透传未映射模型**：账号开启 `passthrough_models` 后，没有映射的模型名原样转发给该账号（按账号类型限定文本 / 向量 / 图像）。显式映射优先；用户组绑定了模型组时不允许透传。
- **图片：文生图、图生图、变体同一账号**：图像类型的账号与它的模型映射同时承接 `POST /v1/images/generations`（文生图）、`POST /v1/images/edits`（图生图 / 局部重绘 / 多图合成）与 `POST /v1/images/variations`（变体），无需为图生图另建账号或映射。`edits` / `variations` 接受 `multipart/form-data`（OpenAI 形态：`image` 或 `image[]` 一张或多张、可选 `mask`、`prompt`、`model`、`n`、`size`、`quality` 等）与 JSON（上游以 URL / base64 传图时）；multipart 由网关解析后**原样重编码**转发到 `<服务地址>/images/edits` 等（每个部分的字段名、文件名、Content-Type、字节不变，只把 `model` 换成映射的上游名，`model` 缺失返回 400 `missing_model`，表单损坏返回 400 `invalid_body`），响应原样回传。请求体总大小受「性能设置 → 最大请求体」限制（默认 20 MB，多图编辑请按需调大，超限 413）。用量：响应 `usage` 里的 `input_tokens` / `output_tokens`（gpt-image 系列，缓存明细取 `input_tokens_details.cached_tokens`）或 `prompt_tokens` / `completion_tokens`（缓存明细取 `prompt_tokens_details.cached_tokens`）计入日志与计价，两套是别名、OpenAI 命名优先、不相加，缓存输入按缓存单价计，没有 `usage` 的图片模型（按张计费）用量为 unknown、成本未定价。
- **自定义 JSON 接口（非对话模型）**：类型为 `custom` 的账号声明自己提供的客户端路径（`endpoints`，写在 `/v1` 之后，如 `/systemone`）。客户端 `POST /v1/<路径>`，请求体必须是 JSON 且带 `model`；网关鉴权、解析模型（映射或透传，类型必须是 `custom`）、按用户组授权、限流、并发与账号健康筛选后，把请求体**原样**转发到 `<账号服务地址>/<路径>`（只改写 `model` 为映射的上游名，注入账号 Key 为 `Authorization: Bearer`，供应商 `auth_header` 为 `x-api-key` 时同时发该头），上游 JSON 响应**原样**回传（正文与 2xx 状态码都按上游的返回，日志记录同一状态码；附带 `X-Upstream-*` 头），不做任何协议转换，不支持流式。只有声明了该路径的账号才是候选，同一模型映射在多个账号上时按优先级 / 权重挑选声明了该路径的那些。用量取响应 `usage` 里的 `prompt_tokens` / `completion_tokens` 或 `input_tokens` / `output_tokens`：两套是别名、**绝不相加**，只要 OpenAI 命名的任一字段存在就用 OpenAI 那套，否则用另一套；存在与否按字段判断，显式的 0 是"已确认的零消耗"（用量状态 confirmed，成功与错误响应、重试链路里的每次尝试都按此计），`usage` 里四个字段都没有才是 unknown（错误响应无 `usage` 时仍按状态码推断）；`total_tokens` 只作参考，计数以分项为准。按模型名走价目表计价。路径规则：以 `/` 开头、无尾部 `/`、无查询串 / 锚点 / 空白 / `..`、≤128 字节、每账号最多 20 条，不能落在内置路由 `/chat`、`/responses`、`/messages`、`/embeddings`、`/images`、`/models` 之下；管理端保存时自动规范化：补前导 `/`，**按路径段**去掉开头的全部 `/v1` 段（`/v1/x`、`/v1/v1/x` 都存为 `/x`，因此端点自身首段不能是 `v1`；`/v1beta/x`、`/v10/x` 是不同的段，原样保留），去尾部 `/`，去重；规范化幂等，把读出的列表原样保存不会再改变路径，去前缀后落在内置路由上的输入首次保存即拒绝。数据面派发时再核对一次内置前缀，直接改库写入的 `/chat/...` 之类路径也不会被服务。未被任何启用账号声明的 `/v1/<路径>` 在通过 Key 认证后返回 404 `not_found`（未认证仍是 401，不泄露路径是否存在）；**未命中任何已声明自定义路径的 404 与路由匹配前的 401/403 不写入 `call_logs`、不计入失败率汇总**（仅在 `YZAPI_LOG_LEVEL=debug` 记录调试日志），与 `/v1/models`、`/v1beta/*` 未知路径行为一致，避免 `deepseek-harness` 试探 `POST /v1/files` 等客户端兼容探测或匿名扫描污染调用日志（已命中有效异步路径但任务不存在 / 跨用户查询的 404 仍正常记入 `call_logs` 并保留完整用户归属）；`custom` 类型模型出现在对话 / 向量 / 图像入口，或其他类型模型出现在自定义路径上，返回 400 `model_type_mismatch`。内置预设 `typesafe`（TypeSafe Jev，服务地址 `https://api.typesafe.ai/v1`，默认路径 `/systemone`）与 `custom-json`（任意 JSON 接口）。自定义接口账号保存与"测试"不做真实调用（显示「未测试」；`volcengine-tasks` 例外，见 `test-model`）。
- **异步任务接口（3D / 视频生成等）**：`custom` 账号的 `async_endpoints` 声明异步任务路径（如火山方舟 `/contents/generations/tasks`），与同步 `endpoints` 显式隔离，**同一路径在全网关只能是一种模式**（同账号或跨账号把一个路径同时声明为同步与异步，保存时返回 400，跨账号为 `endpoint_mode_conflict`；直接改库造成的冲突按异步处理并记告警）。生命周期：
  - **创建** `POST /v1<路径>`：JSON 或 `multipart/form-data`（只改写 `model` 字段，文件原样转发），与同步接口相同的鉴权、模型解析、配额与限流；请求体含非空 `callback_url` / `webhook` / `webhook_url` / `notify_url` 时返回 400 `callback_url_not_supported`（字段名不区分大小写；multipart 检查所有同名部分，包括文件部分）（结果只能经网关查询）；每个用户未结算（`pending`）的任务数受 `max_inflight_async_tasks_per_user` 限制（默认 20），超出返回 429 `async_task_limit_exceeded`。请求已发出后出现网络错误或上游 5xx 时**不切换账号重试**（避免重复下单，返回 502 `upstream_failed`）；401 / 402 / 403 / 404 / 408 / 429 这类明确拒收仍可切换账号。上游 2xx 后按顺序从 `id`、`task_id`、`output.task_id`、`data.task_id`、`data.id`、字符串 `result` 取任务 ID（字符仅限 `[A-Za-z0-9._:@-]`，≤191 字节），**先**把 `(用户, 路径, 任务 ID)` 绑定到创建它的账号、模型、Key 与用户组，再把上游响应原样返回；创建请求本身的用量记为 `none`（创建时已是终态且带 `usage` 的则直接在创建请求记账）。取不到任务 ID 时不绑定，用量为 `unknown`。
  - **查询 / 下载 / 取消** `GET`、`DELETE /v1<路径>/{id}` 与子路径 `/v1<路径>/{id}/<子路径>`（≤4 段，如 `/content`、`/cancel`），以及 `POST /v1<路径>/{id}/<子路径>`（不带子路径的 `POST /v1<路径>/{id}` 返回 404）：只对任务创建者开放（他人的任务与不存在一样返回 404，上游收不到请求），并校验 Key 模型白名单、用户组授权与 RPM 限流；**只转发到创建任务的账号**（`<服务地址><路径>/<id>[<子路径>][?查询串]`，账号停用或移除该路径时返回 503，不会换账号）。转发客户端的 `Content-Type`（有正文时）、`Accept`、`Range`。JSON 响应原样回传（保留状态码）；二进制 / 重定向 / 空响应流式透传 `Content-Type`、`Content-Disposition`、`Content-Length`、`Location`、`Accept-Ranges`、`Content-Range`、`ETag`、`Last-Modified`、`Cache-Control`，不套整体请求超时，只受响应头超时与流式空闲超时约束。上游 4xx（任务不存在、无法取消等）不会冷却账号，网络错误与 5xx 按普通健康策略处理。`POST` 子动作同样拒绝回调字段；除 `/cancel`、`/abort` 外受在途任务上限约束；响应带新任务 ID（如 remix）时自动绑定新任务。不带任务 ID 的 `GET /v1<路径>`（上游任务列表）**不转发**，返回 404。
  - **计费（恰好一次）**：查询响应在 `status`、`task_status`、`output.task_status`、`output.status`、`data.status` 中给出终态（`succeeded` / `completed` / `done` / `success` 或 `failed` / `cancelled` / `canceled` / `expired`）时结算；运行中即使带累计 `usage` 也不结算；没有状态字段时以正数 `usage` 视为完成。用量依次取 `usage`、`output.usage`、`data.usage`，`prompt_tokens` / `completion_tokens` 优先、其次 `input_tokens` / `output_tokens`，只有 `total_tokens` 时记为输出 token（火山方舟返回 `completion_tokens`）。结算由一次原子状态更新抢占（`pending` / `abandoned` → `pending_log`，用量冻结在任务行），胜者写一条 `request_id = "task-<任务行 id>"` 的独立结算日志（`client = async-task`，归属创建时的用户、Key、**用户组**、账号与模型，按上游模型名计价）后置为 `billed`；`call_logs.request_id` 唯一，崩溃后补写不会重复入账，日志已存在时也不重复累加内存配额。触发结算的那次查询自身记 0 token。终态成功但没有 `usage` 的记一条 `unknown` 结算日志；失败 / 取消且无 `usage` 的不记结算日志。
  - **后台补账**：网关每分钟扫描一次：补完停在 `pending_log` 超过 30 秒的结算；对客户端未查询的 `pending` 任务在创建 2 分钟后、之后按 5 / 15 / 30 / 60 分钟退避向原账号查询（多实例用 `poll_attempts` 整数比较交换抢占，只有一个实例发请求），到终态即结算。超过 72 小时、上游返回 404 或账号已删除时标为 `abandoned` 并停止查询（账号停用只退避，不放弃）；`abandoned` 的任务之后被客户端查到终态仍会结算。已结算 / 已放弃的任务绑定在 `max(日志保留天数, 7)` 天后清理，未结算的不清理。
  - 内置预设 `volcengine-tasks`（火山方舟异步任务：3D / 视频，服务地址 `https://ark.cn-beijing.volces.com/api/v3`，异步路径 `/contents/generations/tasks`，默认映射 Seed3D 3.0 `doubao-seed3d-3-0-261128`，创建请求体为 `{"model":"doubao-seed3d-3-0-261128","geometry_quality":"low","content":[{"type":"image_url","image_url":{"url":"…"}}]}`（3.0 必填 `geometry_quality`，`content` 不接受 `text` 项；终态 `usage.completion_tokens` 为几何与纹理 token 之和）；「拉取模型」调用方舟 `GET /models`，只保留 `api_supported` 中 `contents/generations` 为真的模型（3D / 视频等；没有 `api_supported` 字段的按 `domain` 为 `3DGeneration` / `VideoGeneration` 保留，例如 Seed3D 3.0），该列表是 Key 可见的模型而非已开通的模型，因此拉取后再对每个模型并发（≤8）发送 `{"model":…,"content":[]}` 探测开通状态：方舟先查开通再校验参数，404 `ModelNotOpen` 为未开通，404 `*NotFound` 为不可用，其他 4xx 参数错误为已开通，其余为未知；空 `content` 不会创建任务，不产生费用。接口返回 `{models:[...], status:{<模型>: "open"|"not_open"|"not_found"|"unknown"}}`，界面据此标注并让「全选」跳过未开通与不可用的模型（判定依据方舟实际行为而非文档，方舟调整检查顺序时可能变为「未知」）；上线前请在方舟控制台核对模型 ID，接入点 `ep-...` 与 Seedance 模型可开启透传）。异步创建时透传客户端的 `X-DashScope-Async` 头。
- `POST /v1/messages/count_tokens`：与生成请求走同一前半段（鉴权、正文上限与内存预算、模型解析、用户组与模型组授权、全局 / 组 / Key 并发槽），因此受同样的性能设置约束；有 Anthropic 协议账号可服务该模型时原样转发（改写模型名、透传 `anthropic-beta`），否则按请求体大小估算并带 `X-Token-Count-Estimated: true`。估算只用于上下文辅助，不是计量值，不进入用量账本。
- `GET /v1/models` / `GET /v1/models/{id}` 每项同时带 OpenAI 字段（`object:"model"/created/owned_by`）与 Anthropic ModelInfo 字段（`type:"model"/display_name/created_at`），列表含 `has_more`；网关自身分类放在 `model_type`（text / embedding / image），`kind` 为 model / virtual / group。透传账号可服务的未映射名称在详情查询中同样返回可用。
- 最终失败为 429 时把上游的 `Retry-After` 透传给客户端。
- **客户端识别**：每条日志记录 `client`（从 `User-Agent` 与 `x-app` / `originator` / `X-Title` / `x-client-name` / `Referer` / `HTTP-Referer` 识别的短标签；按整个产品名匹配而不是子串，`Referer` 只看主机名：`claude-code`、`codex`、`gemini-cli`、`opencode`、`cline`、`roo-code`、`cursor`、`kimi-code`、`zcode`、`hermes`、`deepseek-harness`、`anthropic-sdk`、`openai-sdk`、`genai-sdk`、`curl`、`python-http`、`node-http`、`browser`，其余取 User-Agent 第一个产品名，空为 `unknown`）与截断到 200 字符的 `user_agent`。管理端日志可按 `client` 筛选，`GET /api/admin/logs/filters` 返回出现过的 `clients[]`；用量报表（管理端与用户中心）附 `by_client`，它按明细日志统计（只覆盖日志保留期），不来自小时汇总，但使用与汇总相同的小时窗口 `[from 截到整点, to 所在小时末)`，各行之和与顶部汇总一致。
- **Gemini 原生协议**（`gemini-generate`）：模型名取自 URL，流式由 `:streamGenerateContent` 决定（总是以 SSE 回复，`usageMetadata` 随最后一个事件下发）；错误按 Google 的 `{"error":{"code","message","status"}}` 形状返回（`UNAUTHENTICATED` / `PERMISSION_DENIED` / `NOT_FOUND` / `RESOURCE_EXHAUSTED` …）；`countTokens` 与生成请求走同一鉴权 / 模型解析 / 授权检查后本地估算，不打上游。同协议直连到原生 Gemini 账号时请求体原样转发（Gemini 拒绝未知字段，因此不注入 `model`），只发送 `x-goog-api-key`；跨协议时 Gemini ↔ Chat 互转：`systemInstruction` ↔ system、`functionCall` / `functionResponse` ↔ tool_calls / tool（按函数名顺序配对合成调用 ID，连续的工具结果合并进一个 user 轮）、`inlineData` ↔ data URL 图片、`thought` 部分 ↔ reasoning、`thinkingBudget` ↔ `reasoning_effort`、`responseMimeType/responseSchema` ↔ `response_format`、`thoughtsTokenCount` 计入输出 token。

**跨协议转换的能力边界**（客户端协议与上游协议不同时才会发生；同协议直连时只改写模型名，其余字段原样透传）：

| 内容 | Chat ↔ Messages | Responses ↔ Chat | 说明 |
|---|---|---|---|
| 文本、系统提示、多轮消息 | 保留 | 保留 | |
| 工具定义、工具调用、工具结果、调用 ID | 保留 | 保留 | 流式参数分片会重组 |
| 图片（base64 / URL） | 保留 | 保留 | |
| thinking / reasoning 内容 | 保留文本 | 保留摘要 | 供应商签名（`signature`）无法跨协议映射 |
| `cache_control` 提示缓存标记 | 丢失 | 丢失 | 只有同协议直连到 Anthropic 才生效 |
| Responses 有状态字段 `previous_response_id` | 不适用 | 拒绝，400 | 需要原生 Responses 上游 |
| `metadata`、`service_tier`、`prompt_cache_key` 等扩展字段 | 丢失 | 丢失 | 同协议直连保留 |
| usage 计量 | 保留 | 保留 | |

建议：给每个供应商账号开启它原生支持的协议，让客户端命中同协议路径；转换只作为兜底。

## 公共

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | /health/live | `{"status":"ok"}` |
| GET | /health/ready | `{"status":"ok"}` 或 503 `{"status":"not_ready"}` |
| GET | /api/public/info | `{site_name, version, base_url}` |
| GET | /metrics | Prometheus 文本格式指标；设置 `YZAPI_METRICS_TOKEN` 后需 `Authorization: Bearer <token>` |

## 认证

| 方法 | 路径 | 请求 | 响应 |
|---|---|---|---|
| POST | /api/auth/login | `{username, password}` | `{token, user}`；按客户端 IP 限流（20 次/分钟，超限 429 `rate_limited`）；用户被锁定返回 423；密码错误 401 |
| POST | /api/auth/logout | | `{}` |
| GET | /api/auth/me | | `user` |
| POST | /api/auth/change-password | `{old_password, new_password}` | `{}`；成功后旧 token 失效需重新登录 |

`user` 对象：`{id, username, role: "admin"|"user", group_id, group_name, enabled, locked, must_change_password, note, last_login_at, created_at}`。`must_change_password` 为 `true` 时，服务端对全部 `/api/admin/*` 与 `/api/user/*` 接口返回 403 `must_change_password`，必须先调用 `/api/auth/change-password`。

## 管理端 `/api/admin/*`（仅 admin）

### 概览
- `GET /api/admin/overview/live` → `{active_users, streams, inflight, limit, waiting, queue_size, accounts:[{id,name,provider,priority,current,limit,util,health,cooldown_until,last_error}], groups:[{id,name,current,limit,util,tokens_used,token_quota,money_used,money_quota}]}`
- `GET /api/admin/overview/usage?range=24h` → `{tokens:{total,prompt,completion,cached,cache_rate}, requests:{total,success,failed,fail_rate}, active_users, active_keys, trend:[{time, total_tokens, prompt_tokens, completion_tokens, cached_tokens, requests}]}`

### 供应商与模型
- `GET /api/admin/providers` → `[{key,name,base_url,types[],protocols[],account_types:[{key,name,base_url,protocols[]}],auth_header,discover,custom,icon,endpoints[]?,async_endpoints[]?,default_mappings:[{request_model,upstream_model}]?}]`。`endpoints` / `async_endpoints` 与 `default_mappings` 只出现在需要预填的预设上（如 `typesafe`：`/systemone`、`jev → jev-latest`；`volcengine-tasks`：`/contents/generations/tasks`、Seed3D 3.0）：管理界面选中供应商时自动填入，创建账号时未给映射且未开透传则服务端按 `default_mappings` 填入，未给 `endpoints` 则按预设填入。`account_types[].protocols` 存在时表示该入口只讲这些协议（例如 DeepSeek / Kimi / 智谱 / MiniMax / 百炼 的 Anthropic 兼容入口只讲 `anthropic-messages`；Gemini 预设的"原生 Gemini API"入口只讲 `gemini-generate`，"OpenAI 兼容"入口讲 `openai-completions` / `openai-embeddings`），创建账号时协议默认与校验都以它为准，避免把不同协议混在同一个 Base URL 下。`POST /accounts/discover` 可带 `account_type` / `protocols`，原生 Gemini 入口按 `x-goog-api-key` 拉取 `models[].name` 并去掉 `models/` 前缀
- `GET /api/admin/models` → `[{name,type,kind:"model"|"virtual"|"group",provider,accounts,models[]}]`（当前可路由的全部请求模型）

### 账号池 `/api/admin/accounts`
账号对象：
```
{id, name, provider, account_type, type:"text"|"image"|"embedding"|"custom", endpoints:[], async_endpoints:[], base_url, has_key:true, api_key_masked:"sk-ab…yz",
 protocols:["openai-completions",...], mappings:[{id,request_model,upstream_model}], test_model, priority, weight, max_concurrency,
 enabled, health:"available"|"cooling"|"unavailable", cooldown_until, last_error, note, created_at, updated_at}
```
- `GET /api/admin/accounts?provider=&type=&protocol=&enabled=&health=&q=&page=&page_size=`
- `POST /api/admin/accounts` body: `{name, provider, account_type, type, base_url, api_key, protocols[], mappings:[{request_model,upstream_model}], test_model, priority, max_concurrency, enabled, note, skip_test:false}` → 账号对象。保存前会做一次最小调用验证（文本 / 向量），失败返回 400 `{error, code:"validation_failed"}`。
- `GET /api/admin/accounts/:id`
- `PUT /api/admin/accounts/:id` 同 POST；`base_url` 未变更时 `api_key` 为空或 `"******"` 表示沿用，变更 `base_url` 时必须显式提供新 `api_key`（即使 `skip_test:true` 也不允许沿用已存密钥）。`type` 不可修改。
- 调度顺序：先按 `priority` 从小到大分层，同一层内按 `weight`（1–1000，默认 1）加权随机排序，因此权重 5 与 95 并列即 5% 灰度。账号冷却到期后进入半开状态：只放行一个探测请求，成功即恢复，失败则按退避延长冷却，其余请求在探测期间仍视该账号不可用。
- 团队模式下，数据面成功响应带 `X-Upstream-Account` / `X-Upstream-Model` / `X-Upstream-Protocol` 头，指明实际服务的账号、上游模型与协议。
- `DELETE /api/admin/accounts/:id`；被向量服务引用时返回 409。
- `PATCH /api/admin/accounts/:id/enabled` `{enabled}`
- `POST /api/admin/accounts/:id/reset-health` → 清除冷却
- `POST /api/admin/accounts/:id/test-model` `{model}` → `{ok, latency_ms, message, model, skipped}`，用已存凭据探测指定上游模型；`POST /accounts/test` 同样返回 `skipped`。图像账号与普通自定义接口账号不做真实调用，返回 `skipped: true`、`latency_ms: 0`（界面显示「未测试」）；带开通探测的预设（`volcengine-tasks`）发送不会创建任务的空内容请求，已开通返回真实延迟，未开通或不存在返回 `ok: false` 与原因，保存账号时的连接验证同样走这一探测
- 检测连接池满时返回 429 `probe_busy` 并带 `Retry-After: 1`，不会影响数据面请求，稍后重试即可
- `POST /api/admin/accounts/:id/cache-check` `{model}` → `{ok, hit, protocol, model, first:{prompt_tokens,cached_tokens,cache_write_tokens,latency_ms}, second:{...}, message}`：连续发两次约 1.5k Token 相同前缀的请求（Anthropic 协议带 `cache_control`），第二次的缓存字段非零即命中；用于证明提示缓存在该账号与模型上真实生效
- `PUT /api/admin/accounts/:id/mappings` `{mappings:[{request_model,upstream_model}]}` → 账号对象；整体替换映射（1–100 条，请求模型名唯一）
- `POST /api/admin/accounts/discover` `{provider, base_url, api_key, account_id}` → `{models:["..."]}`（`account_id` 提供且 `api_key` 为空 / `"******"` 时用已存 key，要求 `base_url` 与已存账号地址一致）
- `POST /api/admin/accounts/test` 同 POST 账号 body（可带 `account_id`，复用已存 key 时同样要求 `base_url` 与已存地址一致）→ `{ok, latency_ms, message, model}`

### 模型组 `/api/admin/model-groups`
对象：`{id, name, type, models:["a","b"], note, created_at, updated_at, in_use_by_route:bool, route_roles:["simple"|"complex"]}`
- `GET`（支持 `type=`、`q=`）、`POST`、`GET /:id`、`PUT /:id`、`DELETE /:id`（被智能路由引用返回 409）

### 用户 `/api/admin/users`
- `GET ?role=&group_id=&enabled=&q=&page=`；每项为 `user` 对象 + `api_keys_count` + `is_last_admin`（服务端按全部已启用管理员计算，前端据此禁用最后一个管理员的停用 / 降级 / 删除）
- `POST {username, password, group_id, role:"user"|"admin", note, billing_factor?, token_quota?, money_quota?}`
- `PUT /:id {group_id, role, note, billing_factor?, token_quota?, money_quota?}`（计费字段省略则不变；`billing_factor` 为 0 表示跟随用户组，否则 0.01 – 100；`token_quota` / `money_quota` 为 0 表示不限，不能为负）
- 管理端用户对象另带 `billing_factor, token_quota, money_quota, tokens_used_month, money_used_month`（本月数据，金额为计费金额、显示币种）；`/api/auth/me` 不含这些字段
- `DELETE /:id`
- `PATCH /:id/enabled {enabled}`
- `POST /:id/reset-password {password}`
- `POST /:id/unlock`
唯一管理员保护：对最后一个 admin 的禁用 / 降级 / 删除返回 409 `code:"last_admin"`。

### 用户组 `/api/admin/user-groups`
对象：`{id, name, max_concurrency, key_max_concurrency, token_quota, billing_factor, money_quota, is_default, enabled, note, model_group_ids:[...], model_groups:[{id,name}], members_count, tokens_used_month, money_used_month, created_at}`
- `GET`、`POST {name,max_concurrency,key_max_concurrency,token_quota,tokens_per_minute,requests_per_minute,model_group_ids[],enabled,note,billing_factor?,money_quota?}`（`billing_factor` 范围 0.01 – 100，创建时省略为 1、更新时省略不变；`money_quota` 为月度金额额度，显示币种，0 不限）、`PUT /:id`、`DELETE /:id`（有成员 409 `has_members`；默认组 409 `is_default`）、`PATCH /:id/enabled`

### 智能路由 `/api/admin/route`
- 样本：`GET /samples?label=&q=&vectorized=true|false&page=`；对象 `{id,label:"simple"|"complex",text,threshold,note,vector_dim,vectorized:bool,created_at}`
- `POST /samples {label,text,threshold,note,build_vector:true}`；`PUT /samples/:id`（文本变化且 `build_vector` 为 true 时同步重建向量，失败时响应附 `build_error`）；`DELETE /samples/:id`
- `POST /samples/batch {items:[{label,text,note}], build_vector:true}` → `{created:N}`
- `POST /samples/build {ids:[1,2]}` 或 `{all:true}` → `{built:N, failed:N, error}`
- `POST /preview {text}` → `{label, source, confidence, group_id, group_name, models:[...], top_k:[{id,label,text,score}], normalized, latency_ms}`
- 决策日志：`GET /decisions?label=&source=&request_type=&model=&q=&range=&page=`；对象 `{id,request_id,label,source,confidence,selected_model,model_group,normalized_text,top_k:[...],request_type,total_tokens,latency_ms,failed,created_at}`；`GET /decisions/:id`
- `GET /stats?range=24h` → `{decisions, requests, failed, total_tokens, avg_tokens, latency_ms, by_label:[{key,count,tokens}], by_source:[...], by_model:[...], by_token_bucket:[{key,count}]}`

### 内容合规 `/api/admin/compliance`
- 策略组 `/policy-groups`：对象 `{id,name,action:"block"|"audit",risk_level:"low"|"medium"|"high",enabled,description,words_count,samples_count,created_at}`；`GET`、`POST`、`PUT /:id`、`DELETE /:id`（被引用 409）、`PATCH /:id/enabled`
- 敏感词 `/words`：对象 `{id,policy_group_id,policy_group:{id,name,action,risk_level},word,note,enabled,created_at}`；`GET ?policy_group_id=&enabled=&q=&page=`、`POST`、`PUT /:id`、`DELETE /:id`、`PATCH /:id/enabled`、`POST /words/batch {policy_group_id, words:["a","b"]}` → `{created}`
- 审核样本 `/samples`：对象 `{id,policy_group_id,policy_group,text,note,enabled,vector_dim,vectorized,created_at}`；`GET`、`POST {policy_group_id,text,note,enabled,build_vector}`、`PUT /:id`、`DELETE /:id`、`POST /samples/build {ids|all}`
- 审核日志 `/audit-logs`：`GET ?action=&risk_level=&detect_method=&policy_group_id=&q=&range=&page=`；对象 `{id,request_id,user_id,username,request_model,protocol,action,risk_level,detect_method,policy_group_id,policy_group,evidence,confidence,status_code,hits:[{method,policy_group,evidence,score,action,risk_level}],snippet,created_at}`；`GET /audit-logs/:id`
- `POST /test {text}` → 判定结果（同 hits 结构 + `hit`, `block`）

### 调用日志 `/api/admin/logs`
- `GET ?user_id=&group_id=&account_id=&provider=&api_type=&result=&status_code=&model=&q=&range=&from=&to=&page=`
- 对象：`{id,request_id,user_id,username,group_id,group_name,api_key_id,api_key_name,account_id,account_name,provider,request_model,upstream_model,model_group,api_type,client_protocol,upstream_protocol,stream,prompt_tokens,completion_tokens,total_tokens,cached_tokens,tokens_known,result:"success"|"client_error"|"upstream_error"|"blocked"|"rate_limited",status_code,latency_ms,upstream_latency_ms,body_read_ms,header_wait_ms,first_byte_ms,first_event_ms,first_content_ms,failure_stage,queue_wait_ms,client_write_ms,client,user_agent,error,attempts:[{account_id,account_name,provider,protocol,model,status_code,latency_ms,error}],route_label,client_ip,created_at}`
- `GET /:id`
- `GET /api/admin/logs/filters`（另返回 `clients[]`：日志里出现过的客户端标签） → `{users:[{id,username}], accounts:[{id,name,provider}], providers:[...], models:[...]}`
- `GET /api/admin/logs/diagnostics` 按当前日志筛选条件统计全部匹配行，忽略分页。`stages` 按中断阶段列出 499 的总耗时分布，分界为 10、55、65、120 秒，左闭右开。`accounts` 按最后尝试的账号列出调用数、499 数、响应头等待至少 60 秒的次数和各时间指标的平均值、有效样本数。未记录的时间不计入平均。旧日志的中断阶段为空，无法从 499 单独断定具体哪一跳关闭了连接。
- 耗时单位为毫秒。`body_read_ms` 是读取请求体的时长，`queue_wait_ms` 是等待网关、用户组和 Key 并发槽的时长。`header_wait_ms` 只计最后一次 HTTP 上游调用到收到响应头的时长。`upstream_latency_ms` 累加各次尝试，包括等待响应头时断开的耗时，也包含流式读取和客户端写入交错的时间。`client_write_ms` 记录写入阻塞时间，数值小也可能存在反向代理缓冲。
- `first_byte_ms`、`first_event_ms`、`first_content_ms` 从请求进入网关起算，分别到最后一次 HTTP 调用的响应头到达（含错误响应，早于 SSE 预读）、首个非空上游 SSE 数据事件或有效 WebSocket 事件、首次成功写出生成内容（正文、思考或工具调用，非流式为响应体）。注释心跳不算数据事件，角色和空增量不算正文。连接接受写入后客户端仍可能尚未收到内容。未到达的时间点为 0。WebSocket 回合不计 HTTP 响应头。
- `failure_stage` 标记上传、JSON 解析、重试、等待响应头、等待首事件、等待正文或传输中断等阶段。请求体提前结束时返回 `400 incomplete_body`，已检测到下游断开时记录 499。完整但格式错误的 JSON 仍返回 `400 invalid_json`。流式写入失败后会取消上游，仅处理解码器已缓冲的事件。用量缺失时保留未知状态，不按估算值扣费。
- 日志对象另含 `usage_status`（`confirmed` 上游返回了完整 usage；`partial` 流中断、只拿到部分 usage；`unknown` 上游处理了请求但未返回 usage；`none` 请求未被任何上游处理）与 `est_prompt_tokens`（非 confirmed 时按请求体字节 / 4 的粗略估算，仅供参考，不是下限；含图片或元数据时偏差大）。`attempts[]` 每次尝试带 `usage_status`、`prompt_tokens`、`completion_tokens`。`usage_corrected` 为 true 表示该请求由旧版本网关写入时只记了最后一次尝试的用量，升级或重建时已按各次尝试记录重新汇总（与当前网关对实时请求的折叠规则相同），原始尝试记录未改动。

### 用量统计 `/api/admin/usage`
- `GET ?user_id=&group_id=&account_id=&provider=&api_type=&model=&api_key_id=&range=&from=&to=&group_by=model|api_key`
- 响应：
```
{summary:{requests,success,failed,prompt_tokens,completion_tokens,total_tokens,cached_tokens},
 trend:[{time, requests, total_tokens, series:{"<model or key name>": tokens}}],
 by_provider:[{key,name,requests,total_tokens,cached_tokens}], by_model:[...], by_model_group:[...],
 by_account:[...], by_group:[...], by_user:[...], by_api_key:[...]}
```
`key` 为 id 或名称，`name` 为显示名；已删除资源 name 追加 `(已删除)`。

### 计量维护 `/api/admin/usage`
- 用量响应的 `summary` 与各分布项含 `unknown_usage`（用量为 partial / unknown 的请求数）；各分布项另含 `attempts`。归属规则：`requests` / 成功失败 / 延迟按最终应答的账号记，Token 按实际消耗它的那次上游尝试的账号与供应商记，因此跨账号重试的一次请求会把 Token 拆到多行，但请求数只计一次；用户、用户组、API Key 的 Token 总量始终等于请求总量。小时表 `usage_hourlies` 同样带 `attempts` 列，常规入库与重建使用同一聚合函数。升级兼容：首次以新版本启动时一次性回填 NULL 的 `attempts`，并把保留期内、明细仍完整的小时按新口径重建（记录在 `metering.attempts_since`）；早于该时间的小时没有记录过尝试次数，`attempts` 为 0 表示"未记录"而非真实零尝试。累加语句对 NULL 兼容。旧版本少计的请求（请求级只有最后一次尝试）在重建或 journal 回放入库时按尝试记录修正并标记 `usage_corrected`，重复处理不会重复计量。请求级 `total_tokens` 超出各次尝试输入 + 输出之和的部分（供应商报告在输入输出之外的 Token，修正时予以保留）记在最终应答账号行的 `total_tokens` 上，不伪装成输入或输出；因此聚合的 `total_tokens` 恒等于请求的 `total_tokens`，对账以此为准。聚合口径变化时升级标记带版本号（当前 3），旧版本标记的库会在启动时把明细仍完整的区间再重建一次；已清理的区间不会被触碰。
- `POST /api/admin/usage/rebuild {from, to}`（RFC3339，最多 92 天；`from` 不得早于调用日志保留期，也不得早于持久化的明细清理边界 `purged_before`，否则 400 `outside_retention`，避免用已清理的明细抹掉历史聚合。调大保留期不会恢复已删除的明细，因此边界只前进不后退。边界读取失败或格式错误时重建直接报错且不改动聚合；边界校验在重建事务内进行，并与清理协程互斥）→ `{hours, rows}`：从原始调用日志重建小时聚合。
- `GET /api/admin/usage/reconcile?range=` → `{consistent, mismatches:[{hour, log_requests, rollup_requests, log_tokens, rollup_tokens}]}`：逐小时对账。
- `GET /api/admin/usage/metering` → `{pending_bytes, overflow_records, dirty, dropped, replayed, write_failures, sync_failures, last_commit_at, purged_before, attempts_since}`：计量 journal 状态。`overflow_records` > 0 或 `dirty` 长期为 true、`sync_failures` 增长，都表示有记录尚未持久化。

计量可靠性（按条件说明，不做无条件承诺）：
- 写入成功：每次调用以直接 write(2) 追加到 `data/journal/calls.jsonl`，无用户态缓冲，`Record` 返回后记录已在内核页缓存，进程崩溃不丢。
- 同步成功：独立的同步协程约每秒 fsync 一次（不与入库、重试退避共用循环）；`YZAPI_JOURNAL_FSYNC=always` 时每条记录返回前 fsync。fsync 失败保留待同步标记并在下一轮重试，计入 `sync_failures`；设备故障时 `always` 也不能保证已到稳定存储。
- 故障降级：journal 不可写时记录只保留在内存溢出区（`overflow_records`），进程退出即丢失；溢出区满后丢弃并计入 `dropped`。
- 入库：后台事务性地写入 `call_logs` 并更新小时聚合，提交后推进检查点；重启回放未提交部分，`request_id` 唯一保证幂等。
- 请求级用量始终由各次上游尝试汇总：已知 Token 累加（含失败尝试与错误响应体报告的用量），任一尝试 unknown 则请求为 unknown，流被截断为 partial，只有未到达任何上游才是 none；客户端取消时按"请求是否已写到上游"区分 none / unknown。

### 设置 `/api/admin/settings`
- `GET` → `{basic, performance, vector, smart_route, compliance, elasticsearch}`（密钥字段脱敏为 `"******"`）
- `PUT /basic {base_url, log_retention_days, protocol_conversion, reasoning_to_content, site_name}`。`reasoning_to_content` 开启后，跨协议转换成 OpenAI Chat 的响应把思考内容以 `<think>…</think>` 放进正文而不是 `reasoning_content`（流式与非流式），同协议直连不受影响
- `PUT /performance {max_concurrency, queue_size, queue_timeout_sec, request_timeout_sec, stream_idle_timeout_sec, max_body_kb, cooldown_sec, max_retries, upstream_connect_timeout_sec, max_body_memory_mb, vector_max_concurrency, vector_timeout_sec, max_inflight_async_tasks_per_user}`；所有字段不得为负（400），`max_retries / max_body_kb / max_body_memory_mb / vector_max_concurrency / vector_timeout_sec / max_inflight_async_tasks_per_user` 传 0 恢复默认值（`max_inflight_async_tasks_per_user` 默认 20：单用户未结算异步任务上限）
- `PUT /vector {account_id, model}`；`POST /vector/test {account_id, model}` → `{ok, dim, latency_ms, message}`
- `PUT /smart_route {enabled, virtual_model, simple_group_id, complex_group_id, threshold, confidence_gap, top_k}`
- `PUT /compliance {enabled, semantic_threshold, check_system_prompt, on_failure:"allow"|"block"}`
- `PUT /elasticsearch {enabled,url,auth_type,api_key,username,password,index_prefix,request_kb,response_kb,retention_days}`；`POST /elasticsearch/test` → `{ok, version, message}`；`GET /elasticsearch/status` → `{configured, queue_count, queue_bytes, dropped, last_success_at, failing_since}`。ES `api_key` / `password` 使用凭据密钥加密落盘（存量明文配置与历史快照在启动时自动迁移加密）；修改 `url`（含从空改为非空）时必须重新提供凭据，不允许沿用 `"******"`；`POST /elasticsearch/test` 复用已存凭据时同样禁止替换 `url`。
- 密钥字段在目标地址未变更时传 `"******"` 表示保持不变。

### 配置版本 `/api/admin/config/snapshots`
- 修改账号池、模型组、单价表、设置的任何写接口（探测类除外）执行前自动保存一份快照（若本次写请求因参数校验等返回 4xx 则回滚丢弃该预拍快照，不挤占历史）：账号（含加密密钥，以独立的持久化结构保存）与映射、模型组、用户组的模型组授权、完整单价表（空表也是一种状态）、全部设置节（含加密的 ES 凭据）；载荷带 `version:2` 与 sha256 `checksum`；最多保留 50 份。
- `GET` → `{items:[{id,actor,reason,created_at}], total}`；`POST {reason}` 手动快照；`GET /:id` → 摘要（账号不含密钥、ES 密钥脱敏，带 `version` 与 `corrupt`）；`POST /:id/restore` → `{restored, missing_keys[]}`：先校验 checksum（不符返回 409 `snapshot_corrupt`，不动任何数据），再在一个事务里用快照覆盖当前配置（先自动保存当前状态），随后重载设置、单价、网关快照、路由与合规引擎。1.0.12 早期写入的 v1 快照不含密钥：恢复时沿用同 id 账号当前的密钥；无处可取的账号以停用状态恢复、备注标记并列入 `missing_keys`。用户、用户组、Key、日志不在范围内。 价目表按整套恢复时，每行过与手工新增相同的校验并统一小写，同键多行合并为一行（改过的 > 手工 > 最早），响应另带 `price_rows_skipped[]`（无效行及原因）与 `price_rows_merged`（合并掉的行数），管理界面把两者显示为警告；恢复后会刷新价目、网关、向量、路由、合规全部运行态，任一失败不跳过其余，最后用一个 503 汇总：单个子系统失败时 `code` 为该子系统的码（`price_reload_failed` / `gateway_reload_failed` / `compliance_reload_failed` / `route_reload_failed`），多个时为 `runtime_reload_failed`；正文 `failed[]:{subsystem, code, error}`，并仍带 `restored` / `missing_keys` / `price_rows_*`。
- **运行态刷新的统一语义**：所有先写库再刷新内存副本的管理接口（账号、用户组、模型组、价格、策略组 / 敏感词 / 审计样本、路由样本、向量与合规设置、快照恢复）在刷新失败时返回上述 503，正文说明"数据已写入数据库，但运行态未刷新，请求仍按之前的配置处理"。数据库写入不回滚。503 正文带 `committed:true`；创建类接口还带已创建资源的 `id` 与 `resource`。**不要重复提交创建请求**：恢复动作是 `POST /api/admin/runtime/reload`（「设置 → 配置快照 → 重新加载运行态」，刷新价目、网关、路由、合规全部运行态，失败同样返回上述 503）或重启网关。即便重复提交，创建接口也是幂等的，且幂等键由**数据库唯一索引**强制（升级时在一个事务里（PostgreSQL 下加 advisory lock）自动整理旧数据并在同一事务里建好唯一索引（函数返回时键已生效，不存在"清理完、索引前"的写入窗口）：同名账号改名为 `<名> #<id>`（对照全部已用名称，不重名、UTF-8 边界截断），重复敏感词 / 样本合并为一行——保留带有效状态的那条：向量身份可被当前运行态加载的优先——身份按与运行时完全相同的规则解析（`vector.Identity`：一条 SQL 同时读账号 Base URL、类型、启停、密钥与映射后的上游模型，即 `id|url|upstream`；运行时的向量客户端也只从这一份快照构造，密钥、地址、模型必属同一账号代次）。Base URL 统一去掉首尾空白与尾部斜杠（`vector.NormalizeBaseURL`），客户端、运行态身份与迁移用同一结果。引擎存向量时打的身份是"产生该向量的快照"的身份（嵌入函数随结果一并返回；纯嵌入函数则用调用前读取的身份），配置在请求飞行期间切换不会把旧模型向量标成新身份；每次构建先用一条原子更新把本次构建的 claim 令牌（`build_token`）写到所选样本上，写回是条件更新（`id` + 读取时的 `text_hash` + 本次令牌）并核对影响行数——构建期间被编辑、删除，或已被更晚开始的构建重新领取（无论其身份是否相同、是否已写入）的样本计入 `failed` 且不写入。先后顺序由数据库对领取更新的原子性裁决，跨进程 / 多实例同样成立，可重复出现的模型身份不再参与判序。计数守恒：本次领取到的行数 = `built + failed`，对**每条退出路径**都成立——在领取与按令牌读回之间被更晚的构建抢走的行计入 `failed`（归更晚的构建所有）；上游报错或返回向量数不对时构建即停，当前批与其后已领取、未发送的批全部计入 `failed`（它们仍带本次令牌，下一次构建正常领取）；此前批次已写入的行仍计 `built`；绝不算作静默成功；按 ID 构建时读回也按主键限定，不扫全表；领取不改 `updated_at`，旧的空身份视为兼容；其次任一向量（同分时取最新的一份），再看启动；向量设置不是合法 JSON 或相关查询出错时迁移中止不删任何行。四个唯一索引按数据库目录**逐个按名核对**"确实是 UNIQUE、列正确、没有 WHERE 条件与表达式列、且每个键列用列自身的默认排序规则与升序"（SQLite 用 `PRAGMA index_list` / `index_xinfo` 并要求 `coll = BINARY`、`desc = 0`，PostgreSQL 查 `pg_index` 并限定所属表与当前 schema、要求 `indisvalid` / `indisready`、`indcollation` 等于列的 `attcollation`、`indclass` 为类型默认 operator class、`indoption = 0`，其它方言拒绝启动）——键按精确字符串比较，`NOCASE` / `RTRIM` / `DESC` 之类的同名索引不是它，同表上其它无关索引（表达式、部分、普通）不参与也不受影响，同名但定义不对的旧索引（普通、列错、部分、表达式）在同一事务里删掉重建；启用状态取"任一启用"，向量、非空备注、非零阈值从被删副本合并过来，每条被删行连同其向量身份记入日志）：账号按名称唯一（`uq_accounts_name`），再次创建时比较**全部生效字段**（供应商、账号类型、类型、地址、密钥、协议集合、映射集合、测试模型、优先级、权重、最大并发、透传、启停、备注），完全相同返回既有账号，任一不同返回 409 `account_exists` 并带既有 `id` / `resource`；敏感词按（策略组, 词）唯一，审计样本按（策略组, 文本 SHA-256）、路由样本按（标签, 文本 SHA-256）唯一（`text_hash` 列，摘要碰撞时核对原文），相同即返回既有行，备注 / 启停 / 阈值不同返回 409 `word_exists` / `sample_exists` 并带既有资源；重复样本带 `build_vector:true` 时仍对既有行执行向量构建并按新建同一合同报告（`build_error` / 索引重载 503）。实现是插入先行、由唯一索引裁决，撞键后才读取既有行比较；读取失败返回 500，不会再插入；并发相同创建只留一行。用户组、模型组、策略组本就名称唯一（409）；价格行按唯一键 409。批量导入路由样本（一次最多 2,000 条，超过 400）：批内重复计 `skipped`；键的预查与写入后的核对都按 200 个键一组做集合查询（300 条只有几次 SELECT）；已存在且备注完全相同（与单条创建同一比较）的样本计 `existing`，`build_vector:true` 时与新建行一起构建；备注不同的计 `conflicts` 不动；插入用 `ON CONFLICT DO NOTHING`，`created` 是数据库实际插入数，写入后按全部键核对，被别人抢先插入的行按同一规则归入 `existing`（并进入构建）或 `conflicts`；若写入已提交但核对查询失败，返回 503 `batch_reclassify_failed`（`committed:true`、`created`），不做构建，同一批次可直接重新提交（幂等，会补做核对与构建）。编辑账号名 / 敏感词撞键后读取冲突资源失败返回 500，不伪造 409。批量导入敏感词同样幂等（`ON CONFLICT DO NOTHING`），响应 `created` / `skipped`。编辑账号名或敏感词撞唯一键返回 409 `account_exists` / `word_exists` 并带冲突资源；重复键的识别基于驱动错误码（SQLite 2067 / PostgreSQL 23505，经 gorm `TranslateError`）。
- `POST /api/admin/runtime/reload` 本身不写库：失败返回 503 `runtime_reload_failed`，正文 `committed:false`、`failed[]`，提示可直接重试。
- **智能路由的配置代次**：网关快照保存整份 `SmartRoute` 设置（虚拟模型、启停、分组、阈值、规则参数），数据面与路由引擎只读请求所在快照的那一份；保存设置后快照重建失败（503）时，请求整体沿用旧代次，不会出现"旧快照 + 新分组"的混用，重建成功后整体切换。向量构建接口（路由样本 / 审计样本的新增、修改、批量构建）同样：向量已写库但索引重载失败返回 503（`route_reload_failed` / `compliance_reload_failed`，批量接口正文仍带 `built` / `failed`），向量生成本身失败仍是 200 加 `build_error` / `error`。
- `PUT /api/admin/settings/smart-route` 保存后刷新网关路由快照（整份智能路由设置在快照里），刷新失败返回 503 `gateway_reload_failed`，设置已入库但请求仍按旧快照的整份设置路由。
- **启动时的规则加载**：网关启动会对智能路由与合规引擎各做一次受检查的加载。合规已启用而规则读取失败时拒绝启动；合规未启用时记录警告。合规引擎在第一次成功加载之前处于"未加载"状态，此时若合规启用，所有请求按阻断处理（`DetectMethod:"unavailable"`，`Degraded` 带原因），绝不因规则读不到而放行。
- 创建价格 / 用户组 / 账号 / 策略组 / 敏感词 / 审计样本时带 `enabled:false`：插入与禁用在同一个事务里，第二步失败整体回滚，不会留下已启用的行。价格备注、导入备注按 UTF-8 字符边界截断（255 / 250 字节），不会产生非法 UTF-8。

### 计价 `/api/admin/prices`
- 对象：`{id, pattern, provider, input_per_m, output_per_m, cached_input_per_m, cache_write_per_m, currency:"USD"|"CNY", builtin, enabled, note, source, source_date, edited, updated_at}`（`source` 为空表示内置或手工行；`edited` 在管理员改过后置真），单价均为每百万 Token。`pattern` 精确匹配模型名或作为前缀匹配（分隔符 `-`、`:`、`@`），越长越优先；`provider` 为空表示任意供应商。匹配顺序：账号供应商专属行 → 任意供应商行 → 其他供应商的行（自定义中转站转发的 claude/gpt 模型也能计价）。
- `GET ?q=` → `{items, total, builtin_updated, currency}`；`POST`、`PUT /:id`、`DELETE /:id`；`POST /reset-builtin` 恢复内置参考价（自定义行保留）；`GET /lookup?provider=&model=` → `{found, price}`。
- 内置表随版本更新，启动时只补充缺失的内置行，不覆盖已编辑的行。
- 价目同步分**预览**与**应用**两步，应用只写入预览过的那份内容：
  - `POST /api/admin/prices/import {source:"litellm"|"easycpa"|"url", url?, overwrite_edited, overwrite_currency}`：下载并预览，不写库、不打配置快照。`source` 为 `litellm` 时下载 LiteLLM 的 `model_prices_and_context_window.json`，`easycpa` 时下载 EasyCLIProxyAPI 的 `model_prices.json`（`models` 为以模型名为键的对象，旧的数组形式也接受），`url` 时下载自定义地址（32 MB 上限，60 秒超时，走网关的出站 HTTP 客户端与代理设置）。响应 `{applied:false, plan_id, sha256, origin, options, expires_in, plan}`；`plan_id` 30 分钟内有效、用一次即失效，服务端最多保留 16 份 / 合计 50,000 行待应用的预览（单进程内存；多实例部署需会话亲和）。这两个上限是硬上限：单份目录超过 50,000 行返回 413 `import_too_large`；为新预览腾空间时只淘汰最旧的、未在应用中的预览，全部都在应用中时返回 429 `import_busy`；领取（apply）只清理过期项，不会因为缓存正好满而淘汰有效预览。带 `apply:true` 返回 400。
  - `POST /api/admin/prices/import-file`：multipart 上传同格式文件预览，字段 `file`、`overwrite_edited`、`overwrite_currency`。
  - `POST /api/admin/prices/import/apply {plan_id, sha256?}`：写入该预览解析出的目录（不再下载），应用前先打一份配置快照，事务内按当时的表重新规划，响应里的 `plan` 计数是实际写入的结果。`plan_id` 的领取是原子的：同一 `plan_id` 并发应用只有一个成功，其余 409；快照或写事务失败会释放该 `plan_id` 供重试，写入成功才作废。`plan_id` 过期 / 已用 / 正在应用 / `sha256` 不符返回 409。写库成功但运行态价目重载失败返回 503 `price_reload_failed`（数据库已是新价目，请求仍按旧价目计费，重试或重启网关）。
  - `plan`：`{source, date, total, new, updated, same, kept, skipped, invalid, invalid_rows?[], duplicates, changes:[{action:"new"|"update"|"keep", pattern, provider, old?:[in,out,cached,write], new:[...], old_currency?, new_currency, currency_changed?, reason?:"manual"|"currency"}]}`（`changes` 最多 500 条）。
  - 规则：每一行都过与手工新增相同的校验（名称 1–128 字符、供应商 ≤32、币种 USD/CNY、四个单价 0–1000000 且有限），不合格的计入 `invalid` 并列出原因，不写入；管理员手工新增（`builtin=false` 且 `source=""`）或手工改过（`edited=true`）的行默认保留（`reason:"manual"`），`overwrite_edited=true` 才覆盖；现有行币种与来源不同（典型：国内供应商的人民币内置行对上 LiteLLM 的美元国际价）默认保留（`reason:"currency"`，变化行带新旧币种），`overwrite_currency=true` 才改；其余内置行与之前导入的行原地更新（`builtin` 标记保留，「恢复内置」仍能还原官网参考价）；现表中同一（供应商, 模型）有多行时应用会合并为一行（改过的优先，其次手工行，再取最早的），预览里 `duplicates` 给出数量。LiteLLM 只导入能映射到本网关供应商的条目（openai / anthropic / gemini / xai / deepseek / moonshot / dashscope→aliyun / volcengine / minimax / zhipu / mistral / groq / together / fireworks / cerebras），转售商（bedrock / azure / openrouter 等）跳过，非文本模式跳过，模型名去掉供应商前缀；EasyCLIProxyAPI 的行没有供应商信息，作为通用行导入。导入行 `source` / `source_date` 记录来源，来源单价一律美元。
- 价格行的键 `(provider, pattern)` **唯一**且统一小写存储（唯一索引 `uq_model_prices_key`，升级时先把旧行小写并按上面的优先级去重）；新增 / 修改撞键返回 409 `price_exists`。价格 CRUD 与「恢复内置」在写库后重载运行态失败同样返回 503 `price_reload_failed`。
- `PUT /api/admin/settings/pricing {currency:"CNY"|"USD", usd_to_cny}`：**显示币种**与汇率。账本固定为美元：人民币单价行按汇率折成美元入账，展示时再按显示币种换算；切换显示币种或汇率只改变展示，历史金额随之整体换算，不会被换标签或混币种累加。`GET /api/public/info`、价目表与用量报表都返回当前 `currency`，价目表另带 `ledger:"USD"`。
- 费用在每次尝试结束时按当时单价估算并冻结：`call_logs.cost_micros`（美元账本的百万分之一单位，`cost_ledger:"USD"` 标记该行已按账本记账；无标记的旧行由启动迁移与 journal 回放按库来源逐行判定并各处理一次，判定不了的标为 `"unverified"`：原始数值保留在 `cost_micros`，`cost_known=false`，日志的 `cost` 为 0 且 `cost_unverified=true`，小时汇总不计其金额、只计入 `cost_unverified` 条数，用量报表 `summary.cost_unverified` 与各分布项 `cost_unverified` 给出条数；对账结果 `Mismatch` 增加 `log_cost / rollup_cost / log_unverified / rollup_unverified`）、`cost_known`（任一有 Token 的尝试无单价、或任一尝试用量为 unknown / partial，则为 false：此时金额只是已知部分的下限）；小时聚合 `cost_micros` 按尝试账号归属。管理端日志列表 / 详情与用户日志都带按显示币种换算后的 `cost`；用量报表 `summary.cost`、各分布项 `cost`、趋势点 `cost` 以及 `currency`；概览 `cost.total`。输入 Token 分三段计价：缓存读（`cached_tokens`，缓存价）、缓存写（`cache_write_tokens`，来自 Anthropic `cache_creation_input_tokens`，按 `cache_write_per_m`，该行没填则按输入价）、其余按输入价。单价修改后不回溯历史记录。
- **价格系数与计费金额**：每次调用在记账时把 `bill_micros = round(cost_micros × 系数)` 与当时的系数 `bill_factor` 一起冻结在 `call_logs` 上（之后改系数不影响已记录的调用；异步任务按**创建时**的系数在终态结算；创建时上游就返回终态的任务，其计费金额与任务记录在同一次写入中冻结（任务记录写入失败时创建请求返回 503 `task_store_unavailable`，不返回任务 ID；remix 等派生任务同样处理，应答已是终态时按该次请求日志计费；journal 暂时不可写时新建异步任务与派生任务返回 503 `ledger_unavailable` 且不调用上游；请求已到上游后 journal 与数据库同时失效并在恢复前重启时，该次用量无处持久化，属于已知限制），补记丢失的日志时按冻结金额，不按当时价格重算），小时汇总增加 `bill_micros`。系数取用户的 `billing_factor`（非 0 时），否则取用户组的 `billing_factor`（默认 1，范围 0.01 – 100，保留 4 位小数，可低于 1）。**用户侧只看到计费金额**：`/api/user/logs` 的 `cost`、`/api/user/usage` 的 `summary.cost` / 各分布项与趋势点 `cost`、`/api/user/group` 的金额都是计费金额，不返回成本、系数与毛利；管理端日志额外带 `bill`（显示币种）与 `bill_factor`，管理端用量报表 `summary` 与各分布项带 `bill`、`margin`（计费 − 成本），趋势点带 `bill`，概览 `cost` 带 `bill`、`margin`。升级到 1.0.59 时把旧记录回填为 `bill = cost`、系数 1（币种待核实的旧记录除外）；回填与完成标记在同一事务提交，升级中断后下次启动会继续完成；同一小时里既有旧调用又有已按系数记账的新调用时，把旧调用的成本加到它记账的汇总行上（按时间点而非存储文本匹配小时，混用 UTC 与 +08:00 写入的记录也能对上；已由早期构建完成回填的库，启动时再按保留期内的日志一次性把少记的汇总计费金额补齐，同一小时的多条汇总行按合计比较，只补不减——小时内日志是否完整无法可靠判断，从不按日志下调），其余只含旧调用的小时按 `bill = cost` 回填；升级后回放的旧 journal 记录同样按系数 1 计费。对账结果 `Mismatch` 增加 `log_bill / rollup_bill`，计费金额不一致也会报出。
- **金额额度与 Token 额度双控制**：用户组与单个用户都可设月度 Token 配额（`token_quota`）与金额额度（`money_quota`，按计费金额、以显示币种输入与返回，账本内以美元百万分之一存为 `money_quota_micros`；修改汇率后，以人民币表示的额度会随汇率变化）。四项同时生效、先到先限，按自然月统计：用户 Token 用完 429 `user_quota_exceeded`，用户金额用完 429 `user_money_quota_exceeded`，组 Token 用完 429 `quota_exceeded`，组金额用完 429 `money_quota_exceeded`。`POST /v1<异步任务路径>/{id}/<子操作>`（如 remix）创建新任务时与创建请求相同：检查四项额度与价格、按当时系数计费；查询、下载与取消不受额度限制。用户或其用户组设有金额额度时，不会调用没有配置价格的上游模型（没有可用的有价账号时返回 403 `model_unpriced`），以免产生无法计入额度的消耗。用量在请求结束时记账，并发请求与异步任务（终态才结算）可能让最后一笔略微超出额度。

### 备份与还原 `/api/admin/backups`
- 备份包是 tar.gz：`manifest.json`（`format:1`、`app_version`、`created_at`、`db_driver:"sqlite"`、`files` 每个文件的 SHA-256）加 `data/db/yzapi.db`、`data/journal/*`、`data/security/credential.key`（上游 Key 的加密密钥）与 `jwt.key`。一致性：先把 journal 与密钥复制成私有副本（边复制边算校验和），再用 `VACUUM INTO` 对运行中的数据库取快照，归档只写这些副本；计量写入器在每次提交的同一事务里把"journal 代次:已提交偏移"记入数据库（设置表 `journal_state`，不进配置快照），数据库快照因此自带精确的重放边界；包内检查点取快照里的边界（截到副本最后一个完整行），边界之前的记录已在快照里、还原后不重放，之后的记录还原时补回。复制 journal 与读取代次在同一把轮转锁下进行；若代次在复制与快照之间变化，说明副本已被轮转掉（轮转只在全部提交后发生），整份副本按已提交处理。没有记录边界的旧数据库检查点为 `0`，依赖 `request_id` 去重。因此备份开始前已落盘的计量恰好恢复一份，保留期已清理原始明细的历史记录不会被再次计入小时汇总，打包期间的追加、提交、检查点推进与轮转都不影响已归档的字节。**只支持默认路径的内嵌 SQLite**（数据目录下 `data/db/yzapi.db`）：PostgreSQL 或通过 `YZAPI_DB_DSN` 指定了自定义 SQLite 路径时，列表返回 `supported:false` 与 `unsupported_reason`，创建、还原、开启自动备份与命令行还原都返回 400 `backup_unsupported`；请用 `pg_dump` 或自行备份该数据库文件，并单独保存 `data/security`。备份包含全部上游 Key 的解密材料，下载与保管按密钥对待。
- `GET` → `{items:[{name,size,created_at}], pending_restore, db_driver, supported}`（数据目录 `backups/` 下的本地备份，新到旧）；`POST` 立即生成一份 → `{name,size,created_at}`，文件名 `yzapi-backup-<YYYYMMDD-HHMMSS>-<版本>.tar.gz`；`GET /:name/download` 下载（`application/gzip`）；`DELETE /:name`。文件名不合法 400，不存在 404。
- `POST /restore`（multipart 字段 `file`，上传上限 2 GB、解包总量上限 16 GB）：每次上传先解包到自己的私有目录 `data/restore-incoming-*` 并校验（必须有且仅有一份 `manifest.json`、格式版本一致、路径只允许 `data/db/yzapi.db`、`data/journal/*`、`data/security/*` 且禁止路径穿越、manifest 列出的每个文件都在且校验和一致、包里没有 manifest 未列出的文件、必须含数据库与合法格式的 `credential.key`、数据库能只读打开且含 `users` 表并通过 `integrity_check`），任一不满足返回 400 `backup_invalid` 且**不改动任何现有文件**，也不影响已经在等待的还原；校验通过后以一次改名发布为 `data/restore-staging/`，同一时间只允许一份等待中的还原，已有一份时返回 409 `restore_pending`（并发上传只有一份成功，内容不会混合）。校验通过返回 `{staged:true, restart:"scheduled", backup:manifest}`，约 1.5 秒后进程向自己发 SIGTERM 优雅退出，由容器重启策略 / systemd `Restart=always` 拉起；下次启动在打开数据库之前把暂存文件换入，被替换的 `data/db`、`data/journal`、`data/security` 整体移到 `data/pre-restore-<时间>/` 保留。换入可在任意一步中断后续做：对每个目录，暂存里还在就说明未装入（先把现有的移到保留目录再装入），暂存里没有了就说明已装入（不再动它），保留目录名记在暂存区里续用；最后确认数据库与 `credential.key` 都在位才删除等待标记。确认失败时网关拒绝启动并在日志中指出暂存与保留目录，不会在半途状态上初始化空库。还原后的登录密码是备份时的密码。
- 命令行：`yzapi -restore <备份包>` 在停止的实例或新服务器上直接还原并退出（同样的校验与换入），之后正常启动。
- `PUT /api/admin/settings/backup {enabled, hour_local:0-23, keep_count:0-365}`：每日自动备份策略，按服务器本地时间在 `hour_local` 整点生成一份到 `backups/`（该小时内已有备份则跳过，重启不会重复生成），随后只保留最新 `keep_count` 份（0 为全部保留）；PostgreSQL 实例开启返回 400 `backup_unsupported`。`GET /api/admin/settings` 的 `backup` 节返回当前策略。

### 系统
- `GET /api/admin/system/info` → `{version, go_version, db_driver, uptime_sec, started_at, data_dir}`

## 用户中心 `/api/user/*`（任意登录用户）
- 开启 `operation.public_mode` 后，用户中心隐藏组内用量和组配额、成员选路顺序、管理员备注、原始日志报错及路由标签。`operation.show_upstream_info` 默认关闭，开启后可查看供应商、上游模型和模型及协议响应头。公开模式始终隐藏网关账号响应头。上游 HTTP 拒绝响应使用通用提示，按协议保留格式合规的错误类型、错误码和参数路径。显示上游信息不会开启原始 HTTP 错误透传。成功的原生响应和流内事件仍可能包含上游标识。
- 模型目录增加 `protocols`、可选的匿名 Responses 能力组合 `profiles` 和可选的 `rates`。每个组合独立展示。兼容模式不会把默认透传当作能力声明，增量配置只展示显式开启的能力。仅当本实例最近一小时内同一组合的所有候选及其全部密钥都通过相应管理端专项检测，才在 `verified` 标记该能力。重启后清空检测记录。专项检测不能保证实际可用性和模型效果，浏览目录不会触发检测。
- `rates.low` 和 `rates.high` 按输入、输出、缓存读取的顺序给出每百万 Token 的用户标准价格区间，币种为 `rates.currency`。个人计费倍率优先于用户组倍率。动态路由或缺少价格时可能不提供报价。长上下文、服务档位、缓存写入、多次尝试和后台折扣可能改变费用，实际按已记录用量计费。
- 对外运营时 `GET /api/user/group` 返回 `personal_only:true`、个人用量和配额、共享限制提示 `shared_limits`、滚动消费上限和单密钥并发限制。下方完整组视图仅适用于团队模式。
- `GET /api/user/balance/history?kind=credits|spend&page=1&page_size=15` 仅返回本人的明细、总条数和显示币种。入账包括保留的兑换记录和升级后随注册赠额、人工调账同一事务写入的记录。消费包括最近 7 天已结算的预付费扣款，使用负金额并附请求 ID。结算可能稍晚于余额更新。金额按当前显示汇率换算，缺失的历史不会推算补录。
- `GET /api/user/models` → `{base_url, models:[{name,type,kind,provider?,protocols,profiles?,rates?}]}`（仅本人用户组可用的模型）；`custom` 类型的模型另带 `endpoints:[]`（可调用它的 `/v1/<路径>` 列表，取自映射了该模型的启用账号的并集，用户中心接入指引据此生成示例）与 `async_endpoints:[]`（异步任务路径，同样取并集），异步模型另带 `task_kind`：按**上游模型名**判定的请求格式，`"3d"`（Seed3D：图片输入、必填 `geometry_quality`）或 `"video"`（Seedance：文字提示词，可附图片），其他上游不返回该字段；只返回类型，不暴露上游模型名。用户中心接入指引据此按类型给出创建 / 轮询 / 取消示例，用户只有异步模型时不再显示 TypeSafe 示例。
- `GET /api/user/keys` → `[{id,name,prefix,suffix,masked:"sk-abcd…wxyz",enabled,last_used_at,created_at}]`
- `POST /api/user/keys {name, expires_at?, allowed_models?[], tokens_per_minute?, requests_per_minute?}` → `{key:"sk-完整明文（仅此一次）", item:{...}}`。`expires_at` 为 null 表示永不过期；`allowed_models` 只能是本人可见的模型或模型组名，空表示继承用户组；每分钟上限 0 表示不限制，按最近 60 秒统计。Key 对象另含 `expires_at, expired, allowed_models, tokens_per_minute, requests_per_minute`
- `PUT /api/user/keys/:id` 同 POST 字段；`PATCH /api/user/keys/:id/enabled {enabled}`；`DELETE /api/user/keys/:id`
- `GET /api/user/usage?api_key_id=&model=&api_type=&range=&from=&to=&group_by=` → 同管理端用量结构（仅含 by_model / by_api_key / by_provider）
- `GET /api/user/logs?api_key_id=&model=&result=&range=&q=&page=` → 同调用日志对象（脱敏，不含账号信息）
- `GET /api/user/group` → `{id,name,max_concurrency,key_max_concurrency,token_quota,tokens_used_month,money_quota,money_used_month,user_token_quota,user_tokens_used_month,user_money_quota,user_money_used_month,currency,model_groups:[{id,name,models[]}]}`（金额均为计费金额、显示币种；`user_*` 为本人的额度与本月用量）
- `GET /api/user/balance` → `{balance_enabled, balance, balance_micros, currency}`（当前预付费余额；余额账本暂时不可读时返回 `503 balance_unavailable`）
- `POST /api/user/redeem {code}` → `{credited, balance?, currency, balance_unavailable?}`（使用兑换码充值，每人每码限一次；入账成功但余额账本暂不可读时返回 `balance_unavailable:true` 且不返回旧 `balance`）
- `GET /api/user/announcements` → `{items:[{id,title,content,level,group_id,enabled,pinned,created_at}]}`（当前用户可见的已启用公告）

## 对外运营、身份认证扩展与精细化治理（v1.0.62+）

### 自助注册、OAuth2 / OIDC SSO 与 TOTP MFA
- `POST /api/auth/register {username, email?, password, invite_code?}` → `{token, user}`：仅在 `operation.public_mode && operation.allow_registration` 开启时开放；支持邮箱黑名单（自动归一化 Gmail 点号与 `+` 后缀）、规范化邮箱数据库部分唯一索引防刷（`canonical_email`，同时保留用户原始邮箱）、邀请码校验与初始余额赠送（配置 `initial_balance_micros > 0` 时邮箱必填）。
- `GET /api/auth/oauth/start` / `GET /api/auth/oauth/callback`：通用 OAuth2 / OIDC 授权码登录（兼容 GitHub、Google 与企业 OIDC SSO），状态校验使用 HMAC 签名 + HttpOnly Cookie；仅在 `operation.allow_registration` 开启时自动建号（内部模式关掉注册后陌生账号返回 403 `registration_disabled`）；若用户已开启 MFA，回调重定向至 `/login#mfa_token=...`（而非直接签发会话）。
- `POST /api/auth/oauth/mfa {mfa_token, totp_code}` → `{token, user}`：完成已开启 MFA 用户的 OAuth 登录。
- `POST /api/auth/totp/setup` → `{secret, otpauth_uri}`：生成待绑定 TOTP 密钥（存入 `totp_pending_secret_enc`，未验证不生效；已启用 MFA 时返回 400 `totp_already_enabled`）。
- `POST /api/auth/totp/enable {code}` → `{totp_enabled:true}`：校验 6 位动态码后原子提升密钥并启用 MFA。
- `POST /api/auth/totp/disable {code?, password?}` → `{totp_enabled:false, token}`：验证动态码或当前密码后关闭 MFA 并递增 `session_version`。
- 登录 MFA 防护：错误的 `totp_code` 计入 `failed_logins` 并在达到阈值后锁定账号（423），同一 30 秒时间步验证码单次有效（防 90 秒内重放）。

### 只读管理员角色 (`readonly_admin`)
- 可创建 `role:"readonly_admin"` 管理员：仅允许访问非敏感管理端 `GET` 接口，所有写操作返回 403 `read_only_admin`。
- 敏感只读接口（`/api/admin/backups*` 全部接口及 `GET /api/admin/logs/:id/body`）对 `readonly_admin` 一律返回 403；账号列表与详情中的 `proxy_url` 自动脱敏代理认证凭据。

### 账号池、日志、定价与分组扩展
- 账号池：支持 `extra_api_keys`（多 Key 轮询与按 Key 哈希独立冷却；传 `[]` 清空）与 `proxy_url`（单账号独立 `http/https/socks5` 代理，同步转发、异步任务轮询、模型发现与连接测试均生效）；新增 `GET /api/admin/accounts/:id/errors`（近期上游错误历史）与 `POST /api/admin/accounts/:id/test-model {model, protocol?, key_index?}`。
- 调用日志：新增 `client_ip`、`api_key_id`、`sort`（`id_desc|created_asc|latency_desc|tokens_desc|cost_desc`）查询参数，以及 `GET /api/admin/logs/:id/body`（仅完整管理员可访问，从 Elasticsearch 按需读取完整请求/响应正文）。
- 精细化定价：`ModelPrice` 新增 `cache_write_1h_per_m`、`long_context_threshold`、`long_context_multiplier`、`fast_multiplier`、`ultrafast_multiplier`、`flex_multiplier`（跨协议流式/非流式均保留 `service_tier` 与 1h 缓存写倍率）。
- 用户组推理强度上限：`max_reasoning_effort`（`none|minimal|low|medium|high|xhigh|max|persistent`）与 `reasoning_effort_action`（`downgrade|reject`），同时覆盖 OpenAI `reasoning_effort` / `reasoning.effort`、Anthropic `output_config.effort` / `thinking.budget_tokens` / `thinking.type:"adaptive"` 与 Gemini `generationConfig.thinkingConfig`。
- 性能与高可用设置（`PUT /api/admin/settings/performance`）：新增 `sse_keepalive_sec`、`retry_backoff_ms`、`disable_upstream_retry`、`upstream_gzip_hosts`、`upstream_gzip_min_kb`。
- `pre_header_keepalive` 默认关闭。开启后在流式 HTTP 调用等待上游响应头期间按 `sse_keepalive_sec` 发送临时 HTTP 103，不提前提交 200。间隔为 0 时两种保活均关闭。请先验证客户端和反代兼容性，103 不保证重置反代超时。仅在存在后备候选时预读 SSE，最多等待 1 秒。

### 运营配置、余额与公告管理
- `PUT /api/admin/settings/operation`：配置 `public_mode`、`allow_registration`、`require_invite_code`、`balance_enabled`、`initial_balance_micros`、`window_5h_money_micros`、`window_24h_money_micros`、`default_group_id`、`email_blacklist` 及 OAuth2/OIDC 参数。
- `POST /api/admin/users/:id/balance {amount}`：手动充值或扣减用户余额（显示币种）；入账成功但实时余额暂不可查时返回 HTTP 200 `{user_id, adjusted:true, balance_unavailable:true}`（不含旧余额）。
- 预付费准入错误码：余额耗尽返回 `402 insufficient_balance`；余额账本临时不可读无法核实余额时按 fail-closed 原则返回 `503 balance_unavailable`。
- 兑换码 `/api/admin/redemption-codes`：`GET`、`POST {count, amount, max_uses, expires_at?, note?}`、`DELETE /:id`。
- 邀请码 `/api/admin/invite-codes`：`GET`、`POST {code?, max_uses, expires_at?, note?}`、`DELETE /:id`。
- 公告 `/api/admin/announcements`：`GET`、`POST {title, content, level, group_id?, enabled?, pinned?}`、`PUT /:id`、`DELETE /:id`。
- **持久化与多实例说明**：预付费扣费在调用结束时随 `call_logs`（`prepaid_debit=true`）立即写入本地 journal（`data/journal/calls.jsonl`），并批量落盘至 `balance_debits` 幂等账本表（按 `request_id` 唯一）后原子结算到 `users.balance_micros`；即使遭遇 `SIGKILL` 或账本写入失败，重启重放 journal 后仍会自动恢复并精确补扣一次（持久性边界与 `logstore` 一致，即依赖内核页缓存；已结算超过 7 天的账本行会自动清理）。5h / 24h 消费窗口在启动时从 `call_logs` 最近 24 小时明细自动恢复。余额准入检查按 `> 0` 放行，极端高并发下同用户并行请求可能轻微透支最后一笔；多实例共享数据库时，内存余额缓存与窗口计数各自独立，强一致并发限额需在网关前做按用户粘滞或单实例部署。

## Agent 图片上传

网关按请求协议处理图片。请先确认实际路由到的模型支持看图，并在客户端开启图片输入。[ZCode](https://zcode.z.ai/cn/docs/configuration) 在「编辑模型配置 → 输入类型」勾选「图片」。OpenCode 自定义模型可设置 `"attachment":true` 并在 `modalities.input` 中包含 `"image"`。[Pi](https://docs.pi.dev/latest/models) 自定义模型可设置 `"input":["text","image"]`。如果客户端在发出请求前已移除附件，网关无法恢复。

Chat Completions 的 `image_url`、Responses 的 `input_image`、Messages 的 `image` 和 Gemini 的 `inlineData` 均可直接传多张图片，无需先调用 Files。协议转换时兼容 Gemini 的 `inline_data`、`mime_type` 和 URL 安全的 Base64。工具截图应放在结构化内容块中，例如 Messages 的 `tool_result.content`、Responses 的 `function_call_output.output` 或 Gemini 的 `functionResponse.parts`。目标协议无法直接携带工具图片时，会将截图放入工具回复后的用户消息。工具输出中的纯文本不会被解析成图片。

DeepSeek Harness 和使用 [Anthropic Files](https://platform.claude.com/docs/en/build-with-claude/files) 格式的客户端可以向 `POST /v1/files` 提交单个 `file`，无需 `purpose`。网关按文件头识别 PNG、JPEG、GIF 和 WebP。上传和文件管理请求建议携带 `anthropic-version: 2023-06-01` 与 `anthropic-beta: files-api-2025-04-14`。Messages 上传连续 10 秒无数据会返回 408。只要数据持续传入，上传总时间可以超过 10 秒。未传完整的文件不会保存。

- 在 `/v1/messages` 的用户消息或工具结果中使用 `{"type":"image","source":{"type":"file","file_id":"<id>"}}`。网关把图片内联后再转发，实际模型须支持图片输入。计数接口也会展开图片。调用审计保留原始图片引用。
- OpenAI 格式的图片上传可用 `purpose=vision` 或 `assistants`。使用 `purpose=user_data` 时优先保留原生 Files 路由，无对应路由时暂存图片。可用 `X-YZ-Model` 指定模型。Responses 支持 `{"type":"input_image","file_id":"<id>"}`，Chat 支持 `{"type":"file","file":{"file_id":"<id>"}}`。自定义 `/files` 路由仍优先。
- Gemini 的 `contents[].parts[]` 可用 `{"fileData":{"fileUri":"<id>"}}` 引用同一密钥通过 `/v1/files` 暂存的图片。这是网关扩展，仅解析本地图片 ID。网关不会下载外部地址，也不提供 Google 原生的分块续传接口。
- 暂存图片仅限当前用户和密钥访问。支持列表、详情、内容下载和删除。Messages 列表用 `after_id` 翻页，OpenAI 列表先返回原生文件，后返回暂存图片，使用 `after` 翻页。上传默认保留 1 小时。无 `purpose` 的 Anthropic 图片上传可用 `expires_in_seconds`，OpenAI 格式用 `expires_after[anchor]=created_at` 和 `expires_after[seconds]`。两种有效期格式不可混用，取值均为 1 到 2592000 秒。
- 新上传的暂存图片默认写入数据目录下的 `data/image-files`，保留原始图像和归属元数据。同一实例使用原数据目录重启会恢复未过期文件。请限制目录访问和备份范围。多实例请按密钥保持路由一致，避免多个进程共用一个图片目录。
- 在性能设置中使用 `image_storage=memory` 可让新图片仅存内存，重启后需重新上传。切换模式不会迁移或删除已有磁盘文件。默认磁盘容量 2048 MiB、内存缓存 32 MiB、有效期 3600 秒，分别由 `image_disk_mb`、`image_cache_mb`、`image_ttl_seconds` 控制。默认同时处理的图片数据上限为请求体内存预算的一半，最多 512 MiB，可用 `image_inflight_mb` 调整。文件总数最多 8192 个，单用户最多 128 MiB、1024 个文件。单用户的磁盘文件和仅内存文件分别最多占对应容量的 25%。例如，仅内存模式配置 32 MiB 时，每位用户最多存放 8 MiB。同一用户的所有密钥共用额度。磁盘文件的热点缓存不占用个人的仅内存文件额度。调低配额时保留有效图片，超额用户释放空间后才能继续上传。
- 图片原文未加密。删除用户或密钥不会同步删除暂存文件，文件仍按上传时的有效期清理。重启时会清理已确认头部损坏或长度不符的暂存文件。生产环境应给每个实例分配独立、受限的持久卷，并为文件头、文件系统与网关日志预留空间。磁盘模式下可设 `image_cache_mb=0` 关闭热点缓存。图片失效后立即禁止新访问，每 5 分钟清理一次，空间不足时也会尝试回收。
- 上传仍使用有上限的请求体缓冲。纯内联 Base64 请求沿用通用请求体预算及排队机制，无需额外申请图片暂存预算。引用图片在发往上游时流式编码，展开后的大小仍受接口上限约束。并发预算按估算开销计权，包含在请求体总预算内，不能视为进程内存上限。超出图片预算或存储容量时返回 503 和 `Retry-After`。性能页及 `yzapi_image_*` 指标展示单实例用量、缓存命中、拒绝和存储错误。
- 日志保留文件操作。默认用量报表排除无用量、无费用的文件操作，可选「文件操作」或传入 `api_type=files` 单独查询。历史日志不重新分类。

## GPT-6.3 Astra 与原生 Responses

### 升级和启用

1. 更新前备份数据库。启动时自动为用户组、单价和任务表增加字段。内置价仅补缺，已存在的同供应商同模型行不会自动覆盖。检查实际映射到的上游模型名称、单价和币种。
2. 在账号池为支持原生 Responses 的文本上游开启该协议并映射 `gpt-6.3-astra`。在模型映射弹窗点击「检测 Responses」，会用主密钥发出一次可能计费的工具请求。仅当返回已完成的 `yz_probe` 函数调用才算通过。该检测不修改健康状态，也不能证明文件、视频或持续推理可用。
3. 基础设置 `native_responses_models` 默认为 `gpt-6.3-astra`，接受英文逗号分隔的模型名，匹配请求名、候选名及上游名。保护的 Responses 请求不会转成 Chat、Anthropic 或 Gemini。没有可用原生上游时返回错误。名单外的无状态请求沿用协议转换，目标协议不支持的工具和媒体可能丢失。上下文压缩、后台任务及已绑定资源需原生协议。Chat-only 无法保留 `previous_response_id`，仍返回 400。
4. 性能设置 `native_body_kb` 单独控制 Responses 和文件请求体，0 沿用通用上限（默认 20480 KiB），两种配置下均不超过 128 MiB。按需要预留 multipart 或 base64 开销，同时检查反向代理、上游和总内存预算。文件需整包缓冲，网关不把上传内容写入外部请求体审计。
5. 用户组 `allow_persistent` 默认关闭。开启后可设置 `persistent_max_tokens`（0 到 128000）。非零时每次持续推理必须提交不超过此值的 `max_output_tokens`。此项独立于固定推理强度，只限制单次输出。计费按上游最终报告的用量结算，不会预先冻结任务费用。按用户限制未结算任务数，沿用 `max_inflight_async_tasks_per_user`。

### 调用示例

使用同一个网关 API Key 和请求模型。`BASE` 为包含 `/v1` 的网关地址。

```sh
curl "$BASE/responses" -H "Authorization: Bearer $KEY" -H "Content-Type: application/json" -d '{
  "model":"gpt-6.3-astra","input":"检查测试失败的原因并提出修复方案",
  "background":true,"max_output_tokens":4096,"tools":[{"type":"clock"}],
  "reasoning":{"experimental":{"persistent":{"deadline":"24h"}}}
}'
curl "$BASE/responses/$RESPONSE_ID" -H "Authorization: Bearer $KEY"
curl -X POST "$BASE/responses/$RESPONSE_ID/cancel" -H "Authorization: Bearer $KEY"
```

持续推理在本网关要求后台模式，须省略 `reasoning.effort`。普通固定强度请求可用 `low`、`medium`、`high`、`xhigh`、`max`。后台模式即使设置 `store:false` 也需要上游暂存结果。查询、取消和流式恢复均绑定原账号和原密钥。`GET /responses/{id}?stream=true&starting_after=N` 用于恢复上游支持的流。也支持 `GET /responses/{id}/input_items`、已结算后的 `DELETE /responses/{id}`、同步 `POST /responses/compact`。后台补查与客户端查询竞争同一结算记录。上游未返回有效 ID 或最终用量时，仍需运营侧核对。网关不会执行客户端工具。

```sh
curl "$BASE/files" -H "Authorization: Bearer $KEY" -F purpose=user_data -F file=@clip.mp4
curl "$BASE/responses" -H "Authorization: Bearer $KEY" -H "Content-Type: application/json" -d '{
  "model":"gpt-6.3-astra","tools":[{"type":"video_read","execution":"server"}],
  "input":[{"role":"user","content":[{"type":"input_video_reference","execution":"server","file_id":"file-REPLACE"},{"type":"input_text","text":"列出镜头切换时间"}]}]
}'
```

文件上传从允许的原生模型中优先选择保护名单内的模型。可用 `X-YZ-Model` 指定路由。原有自定义 `/files` 端点优先。原生文件仅接受 `user_data`。`GET /files` 返回当前密钥上传时记录的元数据，实时状态用 `GET /files/{id}` 获取，内容用 `GET /files/{id}/content` 下载，用完调用 `DELETE /files/{id}`。音频可用 `input_audio` 携带 `file_id` 或内联 `audio_url`。文件和已登记的 `previous_response_id` 只允许同用户同密钥引用，可切换到同上游账号和密钥支持的其他授权模型。未登记的旧对话 ID 仅允许在保护名单外向原生上游透传。同步绑定失败时仍返回正文并计费，后续查询和续接可能不可用。多文件引用须位于同一上游账号和密钥。上游自动过期的文件可能保留在本地列表，删除时上游返回 404 也会清理本地记录。

### 单价

每百万 Token 美元价为输入 8、缓存读取 0.4、30 分钟写入 10、12 小时写入 20、输出 40。输入超过 272000 后，整次请求的输入及缓存倍率为 2，输出倍率为 1.5。`long_output_multiplier` 为 0 时沿用长上下文输入倍率。Fast 按上游返回的实际层级再乘 2。混用时按 `cache_write_tokens_details` 中的 `ttl_30m_tokens` 与 `ttl_12h_tokens` 分别计价。缺少明细时仅在确定全部为 12h 时按长时长计价，否则按 30m 估算。符合条件的标准后台非流式请求设置 `background_options.completion_window` 为 `2h` 或 `8h` 时，分别按 7 折或 6 折计价。网关按 Token 计费，工具调用、存储等额外费用需单独核对。

参考 [模型与价格](https://developers.openai.com/api/docs/models/gpt-6.3-astra)、[持续推理](https://developers.openai.com/api/docs/guides/persistent-reasoning)、[缓存](https://developers.openai.com/api/docs/guides/prompt-caching)、[音频](https://developers.openai.com/api/docs/guides/audio-understanding) 和 [视频](https://developers.openai.com/api/docs/guides/tools-video-understanding)。

### 思考等级与 Codex 模式

支持模型发现的 OpenAI Chat 和 Responses 文本账号会在后台读取上游 `GET /models` 和 `GET /models?client_version=0.177.1`，合并普通和 Codex 目录。Magpie 还会查询 `GET /codex/models`，匹配 `codex/` 前缀。多 Key 账号取共同声明的档位。保存配置后会唤醒刷新。成功获取的目录（含无档位的空结果）缓存 3 小时，失败后 15 分钟重试，旧结果最长保留 6 小时。推理请求不等待刷新。自定义 JSON、异步任务、图片与向量接口不参与。

`POST /api/admin/accounts/discover` 可传 `type`、`protocols`、`responses_mode` 及已有的 `account_id`。响应保留 `models`，有档位或能力声明时附带按上游模型名索引的 `reasoning`。账号详情的 `discovered_reasoning` 只列出当前映射的结果。多 Key 账号手动发现与后台刷新均读取所有 Key 的共同声明。每个条目可含 `levels`、`default`、`ultra_effort`、`multi_agent_version`、`persistent` 和 `responses_features`。目录是上游声明，未执行生成测试。

已有账号的手动发现与后台刷新共用数据库缓存，保存的是模型标识和允许的结构化声明，不保存原始响应、提示词或密钥。启用账号的 `catalog_status.state` 包括 `pending`、`refreshing`、`ready`、`undeclared` 和 `failed`。`fetched_at` 表示上次成功获取的时间，失败不会延长有效期。上游成功返回空声明时会撤销自动项。

- 升级时自动建表。重启后立即恢复有效结果，启用账号新增映射会触发补查，已有映射仍可使用。更换服务地址、代理、供应商、账号类型、协议、密钥池或切换 Magpie 目录模式会使旧结果失效。新建账号和未保存的连接配置只供预览，保存后按实际配置重新发现。仅启用且有显式映射的账号参与后台发现。
- 停用账号仍可在编辑页点击「发现模型」，也可在账号池点击模型数量，手动检测推理强度和模型能力。使用已保存的连接时，成功发现的声明自动保存，关闭编辑页或重启网关后仍可查看。手动检测会实际请求上游，可能产生费用，近期验证标记仅在当前进程保留 1 小时。
- 停用账号尚未发现时显示 `manual`。最后成功的声明超过 6 小时会标记为 `expired`，仅供管理员查看。停用期间不自动请求上游，不参与用户调度，也不向用户提供模型。重新启用后会自动刷新，过期声明不会用于转发。
- [Anthropic Messages](https://platform.claude.com/docs/en/api/models/list) 读取 `capabilities`，包含明确支持的 `effort` 档位、思考与输入能力。[Gemini](https://ai.google.dev/api/models) 读取 `thinking` 和 `supportedGenerationMethods`。只有兼容目录明确枚举 `supportedThinkingLevels` 或 `thinkingLevels` 时才提供具体档位。两个原生目录均支持分页。混合 OpenAI 账号沿用原查询方式，读取主目录中按模型内联的原生声明。不会根据名称猜测档位。
- 管理端在 `discovered_reasoning[模型名].native` 查看原生声明，用户端 `native_profiles` 按协议取可用线路的共同声明，档位受用户组上限约束。在线体验可发送非流式原生文本，分别使用 `output_config.effort` 和 `generationConfig.thinkingConfig.thinkingLevel`。带 `Anthropic-Version` 的模型列表和详情、Gemini 原生模型目录也返回可用思考信息。原生声明不参与 OpenAI 档位限制、Ultra 或 Persistent 授权。

#### 兼容目录与主动检测

MiniMax 和自定义 Anthropic 文本账号也可使用「发现模型」。Messages 目录先请求 `<Base URL>/models`。若返回 404 或 405，且基址未以 `/v1` 结尾，再尝试 `<Base URL>/v1/models`。上游可能只开放生成接口。目录不可用时仍可手动映射。

- **上游声明**。同一模型的 `discovered_reasoning[模型名].declarations` 按 `openai-completions`、`openai-responses`、`anthropic-messages`、`gemini-generate` 分开保存，保留旧字段 `native`。兼容中转可在模型条目的 `protocol_capabilities` 中按上述协议提供声明，例如 `{"protocol_capabilities":{"openai-completions":{"levels":["low"]},"openai-responses":{"levels":["high"]}}}`。兼容解析也识别 [OpenRouter](https://openrouter.ai/docs/api/api-reference/models/get-models) 的 `architecture.input_modalities`、`supported_parameters` 及 [LiteLLM](https://docs.litellm.ai/docs/proxy/model_cost_map_fields) 的 `model_info`、`reasoning_effort_levels` 等字段。只有明确列出的档位才会展示。文件输入不代表可调用 Files，通用思考标志不会自动开启 Ultra 或 Persistent。
- **近期验证**。在账号池打开已保存的模型映射，选择「检测推理强度」，确认协议、固定档位、密钥数和请求上限后开始。每个密钥每档最多发出两次真实请求，可能产生上游费用。后台刷新不会触发生成。检测要求随机短答正确、实际回报档位一致，且同一密钥明确拒绝无效档位。仅接受参数、未回报档位时单列提示。限流、异常响应和对照失败均无法确认。检测只验证参数行为，无法证明模型内部思考量。
- **手动配置**。检测不改写映射、权限或路由，不测试 Ultra 和 Persistent。全密钥通过后，该协议的验证标记在当前进程内有效 1 小时，重启清除。此标记与持久化的自动发现结果独立。用户模型接口 `GET /api/user/models` 通过 `protocol_declarations`、`native_profiles` 和 `verified_efforts` 返回按协议汇总的共同结果，并应用映射和用户组限制。

写权限管理员可调用 `POST /api/admin/accounts/:id/test-effort`，每次指定一个 `mapping_id`、`protocol`、`level` 和从 0 开始的 `key_index`。后续请求带回首个响应的 `revision`。配置变动后需重新检测。

#### 发现状态与验证边界

- 未保存连接的手动发现可返回 `catalog_status.state=preview`。多密钥预览仅供选取模型名，保存后再按完整密钥池确认声明。已被新请求或配置取代的发现结果返回 409 `stale_discovery`，刷新账号后重试。目录缓存清理失败不会阻止删除账号或更换密钥。
- 主目录格式无效或返回错误体时，手动发现返回 502。原生目录后续分页失败时返回已完整读取的模型名，并标记 `catalog_status.state=failed`。原生首页只返回 `{}` 时，模型名为空且标记失败。两种情况都保留有效的旧声明。可选补充目录临时失败时，仍可选择主目录中的模型名，状态显示刷新失败，保留有效旧声明。上游明确返回空列表则撤销对应声明。重复分页游标会终止读取。
- 自动模式优先使用所选协议的 `protocol_capabilities`，显式空对象也会隐藏共享档位。人工覆盖和用户组上限照常生效。管理端用 `pool_levels=incomplete` 标记部分密钥未声明，用 `disjoint` 标记密钥声明没有交集。两种情况下都保留旧版的固定档位限制。所有密钥均未声明固定档位时，沿用原转发策略。
- Anthropic 模型列表和详情只在所有可用原生线路均明确提供必填能力字段时返回 `capabilities`，避免把未声明的图片输入等能力标为不支持。
- 若同一模型或模型组可回退到协议转换线路，转换可能丢弃原生思考参数。用户端和客户端目录只展示所有可用线路都能承接的原生声明。该规则不改变实际选路。Gemini 返回的 `supportedThinkingLevels` 是兼容扩展，客户端可忽略。
- Chat、Messages、Gemini 以及部分中转的响应可能没有结构化档位字段。正确短答且无效对照值被明确拒绝时，缺少档位回报只会得到 `accepted`。回报与请求一致且通过对照才会得到 `verified`。拒绝原因不明确时显示 `unknown`。回显参数不能证明实际思考量，主动检测也不会修改映射。

#### 映射与客户端

管理员可以在账号编辑或快捷映射中单独覆盖 `mappings[].reasoning_levels`。

- 省略字段会保留同名映射的原配置，`[]` 恢复自动。上游未声明固定档位（包括仅声明 `persistent`）时保留原有转发行为，不按模型名称推断档位。多 Key 账号只要有 Key 声明了固定档位，自动模式就只接受所有 Key 共有的固定档位。切换到非 OpenAI 协议时会清空原档位覆盖。
- 示例 `["low","medium","high","xhigh","max","ultra"]` 限定可显式指定的档位并启用 Ultra。固定档位还可选 `none`、`minimal`。`["off"]` 禁止显式固定档位和 Ultra。未指定档位的请求继续沿用上游默认行为。
- Chat 传 `"reasoning_effort":"high"`，Responses 传 `"reasoning":{"effort":"high"}`。明确指定固定档位时，排除已声明档位且缺少目标档位的映射。保留账号优先级和会话粘性，同级其余候选优先使用已声明支持的映射。手动限制仅作用于对应映射。用户组上限继续生效。

模型广场按匿名路由分别显示档位。在线体验按所选协议提供选项。`GET /v1/models` 及 `GET /v1/models/:id` 在有档位时返回 `reasoning_levels` 和 `default_reasoning_level`。带 `client_version` 时另附 Codex 的 `models` 目录，保留原有 `data`。

- **Ultra** 需要至少一个固定档位。网关将 `ultra` 解析为该映射的 `multi_agent_reasoning_effort`，没有可用指定值时取已选最高档。在线体验和 API 只调用一次模型，多智能体编排由 Codex 完成。
- **Codex Persistent** 使用独立的映射能力 `codex_persistent` 和用户组授权。目录声明可自动启用映射，用户组权限仍需管理员授予。客户端负责计时和持续执行，体验页只测试请求参数。官方后台持续推理仍使用 `clock` 和 `deadline`，不指定固定档位。

在「推理强度」中展开查看 Codex Persistent 的两项状态。「上游已声明支持」表示模型目录列出了该模式，「映射已启用」表示当前映射允许转发。所有密钥共同声明支持时，继承预设的映射会显示「自动启用」。可在「模型能力」中手动关闭 `codex_persistent`，不要把 `persistent` 写入 `reasoning_levels`。若只有预设启用、目录未声明，请先验证上游支持，再在映射中显式开启，用户目录才会展示。仍需用户组授权，并将持续推理单次输出上限设为 0。

普通 Chat 和非订阅 Responses 可以使用 `disabled` 关闭思考。订阅型 Responses 将其视作 Codex Persistent 的传输值，仍检查权限。历史 `configuration_update` 只能调整固定档位，不能启用持续推理。

调用日志及 ES 正文归档记录 `requested_effort` 和 `effective_effort`，管理员可按这两个字段筛选。覆盖 Chat、Responses、Messages 的 `output_config.effort` 和 Gemini 的 `generationConfig.thinkingConfig.thinkingLevel`。原生枚举统一小写，按尝试记录降级后的值。仅传思考预算时不推断固定档位，转换未携带档位时不虚填。记录反映网关收到和转发的档位，不能证明上游内部执行了哪种推理。Codex 可能在发送前已把 Ultra 转为固定档位。

### Magpie、CPA 与官方 API

账号池 → 编辑账号 → 协议配置中，启用 OpenAI Responses 后选择「Responses 能力预设」。保留原有服务地址和密钥。代理的订阅池与 API 池请分别建账号，同一账号的所有密钥应具备相同能力。网关按每条模型映射筛选，不会猜测 URL 背后的订阅权限。

| `responses_mode` | 默认能力与范围 |
| --- | --- |
| 省略或 `legacy` | 旧账号沿用原有 HTTP 路由。未收到目录声明且未手动启用时不提供 WebSocket 或 Codex Persistent。更新旧账号时省略模式保留已有配置，显式传 `legacy` 可切回兼容模式。 |
| `openai` | 官方 API 通道。可选文件、后台、存储、缓存写入、压缩、音频、视频和 WebSocket。只勾选实际可用的能力。 |
| `magpie` / `cpa` | 默认启用 WebSocket、压缩、音频和 Codex Persistent。其他能力跟随目录声明或手动设置。未开启存储时普通同步请求不写任务表。 |
| `custom` | 其他上游。没有目录声明或手动设置时仅提供基础 Responses。 |

所有预设均可使用相同的模型能力和专项检测。展开「模型映射 → 模型能力」，每项可选自动、手动开启或手动关闭。勾选「单独配置此映射」可固定完整清单。切换预设保留自定义映射。升级时无需重新配置账号。若要移除旧账号级覆盖，在账号编辑页勾选「清除旧账号能力设置，恢复当前预设」并保存。已单独配置的映射不变。

- 仅对支持 Responses 的文本模型映射自动启用能力。手动增减项优先，其次沿用已有完整清单，否则按同一上游模型在所有密钥的共同声明启用，其余能力沿用预设。目录刷新不会改写数据库、发起生成测试或修改用户组授权。兼容模式允许透传的选项不会因此出现在模型广场。已绑定的文件和任务仍通过原账号和密钥处理。
- 模型目录可用 `responses_features` 数组声明下列能力。也识别 `supports_websockets` 或 `prefer_websockets`、`supports_compact`、`supports_audio_input`、`supports_video_read`、`supports_server_video_read`、`supports_response_storage`、`supports_files`、`supports_prompt_cache_write`、`supports_background`、`supports_persistent` 的布尔真值。输入模态中的 `audio` 和推理档位中的 `persistent` 也有效。视频输入或客户端视频工具不会自动开启服务端读帧。用户目录的 `profiles[].automatic` 仅返回已授权的自动能力，`verified` 表示近期通过专项验证。
- 管理 API 的 `mappings[].responses_features` 支持完整白名单和增量设置。普通名称列表表示完整白名单。增量设置如 `["+websocket","-video"]` 只修改这两项，其他项继续继承。两种格式不能混用，增量设置只用于映射。`["basic"]` 仅保留基础请求，`[]` 恢复继承。更新同名映射时省略该字段会保留原值。未覆盖的映射和透传模型沿用旧账号的 `responses_features`，账号也未配置时，映射自动跟随目录和预设，透传名称沿用预设。
- 可选项为 `websocket`、`compact`、`audio`、`video`、`server_video`、`storage`、`files`、`cache`、`background` 和 `codex_persistent`。原有 `video` 保留原生视频工具的转发逻辑。`server_video` 仅适用于具体映射，兼容旧名 `cpa_video`。二者可同时勾选。
- 例如 Magpie 和 CPA 都映射 `gpt-6.3-astra`，Magpie 优先级数字更小。Magpie 没有文件上传或视频暂存能力，CPA 该映射自动启用服务端读帧或手动设置 `["+server_video"]` 时，MP4 上传选 CPA。两边都启用时，按原有优先级、权重和会话规则在符合条件的账号中选择。普通请求继续使用原有策略。模型组先展开候选模型，再按各自映射检查能力和资源归属。没有可用候选时返回 `503 no_available_upstream`。

- Codex 持续推理由用户组 `allow_codex_persistent` 独立授权，默认关闭。请求时使用 `reasoning.effort="persistent"`，在混合账号池中明确选择支持该能力的订阅通道。网关选路后将其转换为 `"disabled"`。禁用后台模式，不能混用官方持续推理字段。若配置了非零 `persistent_max_tokens`，订阅代理无法保证执行限额，网关会拒绝此次请求。
- `GET /v1/codex/models` 和 `GET /backend-api/codex/models` 返回按组和 Key 过滤的显式模型映射、推理档位及输入能力。两个目录入口使用相同的跨域策略。按账号优先级选择能力，允许 Codex 持续推理且未设置输出上限时，优先选首个支持该能力的账号。目录综合网关配置和上游声明，不能证明某个订阅实际有权使用。模型组和仅透传的名称不会列入。
- `GET /v1/responses` 使用 WebSocket Upgrade 与 Bearer 鉴权。每轮发送完整的 `{"type":"response.create","model":"gpt-6.3-astra","input":"hello","store":false}`。每条连接串行执行，一次一个生成任务，后续可带上一轮返回的 `previous_response_id`。每轮重新授权、限流、审查和计费，连接固定到原上游账号与密钥。可发送 `response.cancel` 取消当前生成，实际取消取决于上游。断开后不自动重发，订阅通道跨连接请重传上下文。反向代理须允许 WebSocket 升级。官方后台任务请用 HTTP 和 SSE 续流。
- 上游握手失败时按重试设置和账号优先级尝试其他可用账号。全部握手失败时返回 `ws_upgrade_failed`。上游握手故障和生成中断触发冷却，客户端断开不惩罚上游。生成请求发出后不会自动重放。`response.canceled` 和 `response.cancelled` 都按终态用量结算。
- 单实例最多同时保持 512 条 WebSocket 连接，每用户 16 条、每个 Key 8 条，空闲连接也计入。全局、组和 Key 的并发设置若更低，优先使用更低值。每分钟最多允许每个 Key 60 次、每组 600 次握手，配置了更低的 RPM 时按低值执行。连接和生成分别计数，超过限制在升级前返回 HTTP 429。浏览器握手保留同源检查。
- 启用 ES 正文归档时，按回合保存上游响应帧，以换行分隔，沿用现有响应字节上限及截断标记。
- 启用 Responses 的文本账号都支持专项检测。写入管理员可调用 `POST /api/admin/accounts/:id/test-model`，传入上游 `model`、`native_probe:true` 和 `probe_kind`。除下述 `server_video` 外，可选 `function`、`audio`、`video` 或 `codex_persistent`。专项检测使用主密钥，可能产生费用。函数、音频和客户端视频使用下表的验证方式。持续推理专项检测仅检查携带该参数的函数调用能否完成，不能确认中转是否保留参数或实际推理时长。检测不自动更改配置。

价格规则参考 [OpenAI 定价](https://developers.openai.com/api/docs/pricing)、[缓存写入明细](https://developers.openai.com/api/docs/guides/prompt-caching)和[后台模式](https://developers.openai.com/api/docs/guides/background)。订阅通道按网关单价估算的金额不代表实际订阅账单。

### 一键检测并配置

写入管理员在「账号池 → 模型数量 → 一键检测并配置」选择一条已保存的映射。仅启用了 Responses 的文本账号提供此入口。检测直接使用该账号的上游模型、代理和各个 Key，不经过下游的模型组、鉴权配额、计费或健康调度。自定义 JSON、火山方舟异步任务、图像、向量和仅 Chat 账号不会参与。此处无法验证中转内部轮换的每个订阅，也不能代替客户端到网关的反代测试。

可选单项。默认每个 Key 顺序执行基础函数调用、10 项能力检测和 3 项观察性检测。部分项目会多次调用模型、上传合成文件、存储响应或创建后台任务，可能产生上游费用。网关会尝试清理已获得有效 ID 的临时资源，清理异常会显示提示。停止检测不会撤销已经发出的请求。

| 项目 | 通过依据 |
|---|---|
| Responses 与压缩 | 指定函数准确回传随机口令。压缩结果须包含加密压缩项，续接后能复述原口令。若原口令仍以明文保留，结果为无法确认 |
| WebSocket 与存储续接 | 分别在同一连接完成两轮口令复述，或保存、查询并引用响应 ID 复述口令 |
| 音频与文件 | 识别随机五位语音数字。文件需通过上传、元数据查询、下载比对及模型读取随机文本。若上游明确禁止下载 `user_data` 原件，模型读取成功会单独标注下载受限，不默认勾选 |
| 视频 | 客户端工具发送视频引用，检查读帧调用的 `video_id` 是否一致，无法证明画面理解。服务端视频要求完成读帧且颜色顺序正确 |
| 缓存写入与后台任务 | 检查 30 分钟写入明细和重复请求的缓存命中。后台任务需从排队或执行中轮询至完成并匹配内容 |
| Codex 持续推理 | 仅接受参数仍为「无法确认」，可另行实测。目录声明与检测结论独立展示 |

只有全部 Key 验证通过且没有已知限制的新增能力才默认勾选。全部明确拒绝的能力可手动勾选关闭。超时、限流、缺少证据或各 Key 结论不一致时保留现状。自动模式仅记录确认的增减项。已有完整清单继续按清单处理。手动关闭的能力不会自动勾选。只检测或关闭窗口不会改配置。原「专项检测」仍可用于单项快速检查，结果不会用于一键应用。

- `POST /api/admin/accounts/:id/test-capability` 发送 `{mapping_id,kind,key_index,revision}`，`kind` 可选 `function`、上述 10 个能力名或 `image`、`cache_read`、`persistent_turns`，Key 序号从 0 开始。首次不传 `revision`，后续沿用返回值。响应包含 `revision`、`enabled`、`listed`、`key_count`、`latency_ms` 及 `result`。`enabled` 表示按配置与上游声明启用的能力，`listed` 表示可在目录中展示的能力，排除兼容模式下仅为透传而放行的默认值。两者均不代表检测通过，用户实际可用范围还受临时暂停与用户组权限约束。状态为 `verified`、`unsupported` 或 `unknown`，尚未检测的项目在界面标为未检测。
- `PATCH /api/admin/accounts/:id/mapping-capabilities` 发送 `{mapping_id,revision,changes,proofs}`。`changes` 按能力名指定布尔值，`proofs` 按能力名提供所有 Key 的 `result.proof` 数组，顺序与 Key 序号一致。结果有效期 1 小时，账号或映射变化、结果缺失或过期返回 409，需要重新检测。手动配置仍可使用已有的映射编辑接口。

### 检测证据与临时纠错

- 推理检测分别显示目标请求、档位回报和无效值对照。每次请求的输出上限为 256 Token。上游明确报告触及上限时，结果保留为无法确认，附带 `output_limit: true`，不会自动追加付费请求。取消或超时不会延长或清空已有的档位验证。如果无效值也能生成正确短答，或对照遇到普通参数错误、限流、网络异常，结果仍为无法确认。即使参数验证通过，也无法据此确定实际推理量。
- `image` 验证随机六格图片的颜色顺序。`cache_read` 比较两次相同输入的缓存命中量，单独展示，不能证明支持指定时长写入。`persistent_turns` 用订阅协议和一次随机工具输出验证两轮调用，不能据此确认持续推理时长。三项均不生成配置凭据。
- 检测记录包含阶段、HTTP 状态和结论。用 `GET /api/admin/accounts/:id/probe-history?mapping_id=...` 查询近 30 天最近 200 条。写入管理员用 `POST /api/admin/accounts/:id/probe-history/:probe/retry?mapping_id=...` 重试清理，每条最多 5 次。目标加密保存，绑定原账号、模型、连接和密钥。无法取得 ID 时不能代为清理。历史记录不能用于重新授权。只读管理员可以查看记录，不能重试清理。删除账号时也清理对应记录。
- 同一映射同一 Key 在 15 分钟内两次明确拒绝能力、缺少对应文件、存储或压缩接口（404/405），或 WS 握手返回 400/404/405/426，会暂停相应的自动能力 15 分钟。验证通过可提前恢复。该状态在当前进程生效，保留手动配置和用户组权限。修改一条映射的目标或能力只重置该映射的暂停状态，切换账号预设或凭据会重置整个账号的暂停状态。
- 新建且未绑定的 WS 连接在同一候选模型内，按现有优先级、健康状态及重试预算先尝试可用的原生 WS。没有可用原生连接时，自动 WS 才可通过 HTTP Responses 流返回事件。因上述握手状态回退时沿用该次握手的账号和 Key。仅适用于可独立执行的完整输入。已发送生成请求、连接相关续接、预热、Persistent 或手动指定 WS 均不会触发重放。含文件引用的请求需要原生 WS。客户端收到 `previous_response_not_found` 后应重新提供完整上下文。HTTP 回退会识别 SSE 心跳。若上游仅返回单个 JSON 响应，正文上限为 8 MiB。主动取消回退请求的错误码为 `response_cancelled`。
- Chat 或 Responses 只上报输入、输出其中一项且数量为正时，网关标为 `partial`，按已知部分计费。缺失部分不推算。两项均提供且其中一项为 0 时，按上游明确报告的数值处理。

### 可选网关兼容功能

仅限文本模型的 Responses 映射。默认关闭。管理员在「模型能力」开启相应选项，下游向 `POST /v1/responses` 发送同名 `X-YZ-Mode` 请求头。两种模式均用字符串 `input`，不组合使用附件、工具、后台任务或 Persistent。模型广场、接入指引和在线体验按实际映射展示。请求仍受授权、并发、请求体上限及计费规则约束。

- `local_frames` 需要支持图片的上游，网关主机需安装 ffmpeg 和 ffprobe。请求体增加 `yz_video`，值为 Base64 编码的 H.264 或 HEVC MP4（最多 12 MiB、120 秒）。源视频宽、高各不超过 4096 像素，像素总数不超过 4096 × 2160。编码后完整 JSON 请求体最多 17 MiB，网关或反代设置了更小上限时以较小值为准。网关使用临时文件抽取最多 6 张按时间排列的 JPEG，向上游发送图片和提示词。图片最长边不超过 640 像素，不放大小视频。可传 `instructions` 和 `max_output_tokens`。成功响应头 `X-YZ-Sampled-Frames` 标明张数。没有声音，短暂画面可能遗漏。每个进程同时解码一段。
  网关已有排队请求时会返回 `503 video_busy`，稍后重试即可，不会占用正在执行的普通请求配额。
- `local_history` 仅支持同步文本，必须省略 `store`，显式传入 `true` 或 `false` 均返回 400。向上游发送 `store:false`。前 15 轮成功保存时返回响应头 `X-YZ-Continuation: local; ttl=900` 和 `resp_yzlocal_` 开头的 ID，下一轮在同一模式下以 `previous_response_id` 引用。每轮向原上游重新发送历史并计费。每个 ID 的文本副本在当前实例内存保留 15 分钟，最多 16 轮、256 KiB，每用户 32 条，全局 256 条。重启后失效，多实例需要会话粘性。第 16 轮正常返回结果，响应头为 `X-YZ-Continuation: limit`，不再签发续接 ID。缓存不可用时保留原结果并返回 `X-YZ-Continuation: unavailable`。同用户同 Key 可以 `DELETE /v1/responses/:id` 删除指定副本，其他轮次已保存的副本独立过期。另行配置的审计留存策略仍生效。

### 服务端视频读帧

`server_video` 用于没有完整 Files 接口的受限中转。使用官方 OpenAI API 时保留原有「文件」和原生视频工具设置即可。完整 Files 和受限暂存共同参与正常选路，按候选顺序、优先级和健康状态选择。**同一映射同时勾选两项时，完整 Files 优先**，保留上游支持的流式请求和文件下载。以下限制只适用于受限暂存。

该接口适合单独的 API 请求。Codex 常规对话通常携带多个工具或开启流式输出，不能直接使用受限暂存。`input` 只接受 `user` 消息，不能混入 `system` 或 `developer` 消息。网关不会移除或改写这些提示词。

1. 上游需支持同一套 `/files` 上传、`/responses` 服务端读帧和文件删除接口。以 CPA 为例，使用包含 [Codex 视频支持](https://github.com/router-for-me/CLIProxyAPI/blob/88bc4f757c09e2604cd84a1215f2c0dc0d5ff461/docs/codex-video.md) 的 CPA，启用 `multimedia.codex-video: true`。需要可用的直连 Codex OAuth 模型和 Video Understanding 应用权限。多实例部署应固定到同一实例，各上游密钥应具备相同能力。
2. 在目标账号的模型映射中选择「专项检测 → 服务端视频读帧」。该检测会上传内置的 6 秒合成视频，验证 `video_read_call` 和颜色顺序，最后尝试删除暂存文件。可能产生费用。检测通过后，在对应映射手动启用 `server_video`，无需开启通用文件能力。
3. 使用上面的 MP4 示例。`POST /v1/files` 上传单个 MP4，`purpose=user_data`，不带 `expires_after`。建议带 `X-YZ-Model: gpt-6.3-astra` 限定候选范围。省略时按允许的模型自动选择。超过 32 MiB 或带 `expires_after` 时跳过受限暂存，仍可使用符合条件的完整 Files。网关与反代的请求体上限仍然生效。上传 32 MiB 文件时需为表单留出余量，例如将网关的 `native_body_kb` 设为 `33792`。已声明的自定义 `/files` 路由仍优先。
4. 用相同网关 Key 调用非流式 `POST /v1/responses`，只发送用户文本、一个 `input_video_reference` 和一个 `video_read` 工具，后两者均指定 `execution:"server"`。省略 `store` 或设为 `false`，不要带 `tool_choice`、其他工具、历史响应 ID、后台或缓存写入选项。仅分析画面。网关保留上游返回的正文，按上报的汇总用量计费。未确认读帧时只记录 `missing_video_read` 告警，拒答、追问或 `incomplete` 不因此触发重试。管理后台专项检测仍要求完成读帧并正确识别颜色。
5. 上传被明确拒绝时可尝试下一个符合条件的上游。上传结果不确定时不重放。上传成功后文件绑定原账号和上游密钥，不跨账号切换。有效期由上游决定，CPA 约 15 分钟，重启可能提前失效。列表保留上传记录，单文件 GET 仅返回本地元数据，不能下载。用完调用 `DELETE /v1/files/{id}` 清理暂存，已发往上游的内容不受影响。
