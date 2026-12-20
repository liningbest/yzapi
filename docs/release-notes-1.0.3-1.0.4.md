# 1.0.3 / 1.0.4 变更说明与验收要点

> 文中提到的验收报告、变更说明与复现材料（`docs/acceptance-review-*`、`docs/changes-*`、`docs/review-repros/*` 等）是开发期间的内部过程记录，不随仓库公开。

基线：1.0.2 = `9f80afa`。发布包为桌面 `yzapi-release.tar.gz`（`VERSION` 文件标明版本），镜像标签 `yzapi/gateway:<版本>`。

## 1.0.3（`238f713`、`e4495ba`）：后台管理复核 A01–A08 修复

对应 `docs/admin-review-9f80afa-2026-09-09.md`，评审方 7 个独立用例已收入仓库 `internal/api/review_admin_test.go`。

| 编号 | 问题 | 修改 | 验收方式 |
|---|---|---|---|
| A01 P1 | 退出后旧查询回填缓存，作废 token 再次获准 | 后台用户缓存加失效代次：回源前记录、回填前比对，失效期间开始的查询不写回；退出 / 禁用 / 改密共用 | `TestAuditLogoutCacheRefill`；手工：退出后用旧 token 调 `/api/auth/me` 必须 401 |
| A02 P1 | 两个管理员并发互禁，最终无管理员 | 禁用 / 降级 / 删除管理员在 `adminMu` + 事务内重新计数再写入 | `TestAuditConcurrentLastAdmin`：恰好一个 409，至少保留一名管理员 |
| A03 P1 | 并发登录失败丢计数，不锁定 | 失败计数改数据库原子递增，锁定基于递增后的值 | `TestAuditConcurrentFailedLogins`：3 次历史 + 2 次并发 → 锁定 |
| A04 P1 | 改账号地址后旧冷却仍阻断 | 更新前快照"地址是否变化"，事务成功后重置健康 | `TestAuditBaseURLChangeResetsCooldown`：只改地址、Key 不变，下一次请求直达新上游 |
| A05 P1 | 模型组删除部分提交 | 新增 `settings.Store.WithTx` / `SaveIn`：分组、关联表、智能路由引用同一事务并持设置写锁 | `TestAuditDeleteModelGroupSettingFailure`：设置写入失败时分组与引用全部保持原状 |
| A06 P2 | 编辑路由样本不重建向量 | 更新前快照"文本是否变化"；构建失败经 `build_error` 返回 | `TestAuditRouteSampleEditBuild` |
| A07 P2 | 空向量配置被"模型必填"阻止 | 模型必填依赖是否选账号；账号为空时选择框显示占位符而非 "0" | 浏览器：向量账号未配置、模型为空时点保存成功 |
| A08 P2 | 三个性能参数允许负数 | `max_body_memory_mb`、`vector_max_concurrency`、`vector_timeout_sec` 非负校验 | `TestAuditNegativeNewPerformanceFields`：传 -1 返回 400 |

接口变化：`PUT /api/admin/route/samples/:id` 响应可含 `build_error`；`PUT /api/admin/settings/performance` 全字段拒绝负数。

## 1.0.4（`4ce187c`）：多客户端兼容层

目标：Codex、OpenCode、Claude Code、Cline、DeepSeek / MiniMax 等客户端不做逐个适配即可接入。规则和转换边界见 `docs/api.md` 数据面一节。

### 行为变化

| 变化 | 说明 | 验收方式 |
|---|---|---|
| 模型名容错解析 | 依次：精确 → 忽略大小写 → 去厂商前缀（`anthropic/`、`openai/`、`models/` 等）→ 去 `-latest` → 版本 / 日期后缀（`claude-sonnet-4-5-20250929` ↔ `claude-sonnet-4-5`，仅数字或日期形态，`gpt-5-codex` 不命中 `gpt-5`，同长多候选视为歧义）。日志与报表记录解析后的名称 | `TestCompatModelNameResolution`；手工：用 `Claude-Sonnet-4-5`、`anthropic/claude-sonnet-4-5` 调用均命中同一映射；`claude` 单词 404 |
| 账号"透传未映射模型" | 账号新增 `passthrough_models`（UI 开关）。开启后无映射的模型名原样转发到该账号，按账号类型限定；显式映射优先；用户组绑定模型组时不允许透传；此类账号允许没有映射，保存时无测试模型则跳过连接验证 | `TestCompatPassthroughAccount`；api-crud 兼容项 |
| `POST /v1/messages/count_tokens` | 有 Anthropic 协议账号可服务该模型时原样转发（改模型名、透传 `anthropic-beta`），否则按请求体估算并带 `X-Token-Count-Estimated: true` | `TestCompatCountTokens` |
| `GET /v1/models/{id}`；模型列表字段 | 列表每项同时含 OpenAI（`object/created/owned_by`）与 Anthropic（`display_name/created_at`）字段，含 `has_more` | `TestCompatModelsCorsApiKey` |
| CORS、`api-key` 头 | `/v1/*` 支持预检；认证头新增 `api-key` | 同上；api-crud 兼容项 |
| `Retry-After` 透传 | 最终 429 时携带上游的 `Retry-After` | `TestCompatRetryAfterPropagated` |
| Responses 有状态字段 | `previous_response_id` 且上游非原生 Responses 时返回 400 并说明，不再静默丢弃 | `TestCompatCodexConversionLimits` |

### 客户端样本（`internal/gateway/compat_test.go`）

- Claude Code：Messages 请求含 `cache_control` 系统块、thinking + `signature`、`tool_use` / `tool_result`、`metadata`、`thinking` 参数、未知扩展字段、`anthropic-beta` 头；同协议直连时上游收到的正文除模型名外逐字段相同，头部与路径正确。
- Codex：Responses 请求含 `instructions`、`function_call` / `function_call_output`、`reasoning`、`store:false`、`prompt_cache_key`、`include`、`text.verbosity`；原生 Responses 上游逐字段相同；转到 Chat 上游时无状态请求可转换，有状态请求 400。
- OpenCode / Cline：Chat 工具调用往返转到 Anthropic 上游，`tool_use` / `tool_result` 与调用 ID 保留，厂商前缀模型名被解析。
- Anthropic 流式透传：`ping` 事件、注释行、300 KB 单行工具参数不截断、不乱序，用量正确入账。

### 已知边界（写入 `docs/api.md`）

跨协议转换会丢失 `cache_control`、供应商 thinking 签名、`metadata` / `service_tier` / `prompt_cache_key` 等扩展字段。建议每个供应商账号开启原生协议让客户端走同协议路径，转换只做兜底。

## 两个版本共同的验证结果

`go test -race -count=1 ./...` 通过；`bash scripts/smoke.sh` 47 项；`python3 scripts/api-crud.py` 84 项；`pnpm typecheck && pnpm build` 通过；评审方 7 个 `TestAudit*` 用例通过。

## 升级

镜像标签改为 `1.0.4` 重建即可。数据库自动迁移新增 `accounts.passthrough_models` 列（默认关闭），无需人工操作。

## 1.0.5：复核 `docs/release-review-1.0.3-1.0.4-2026-09-09.md` 的 G01–G07

| 编号 | 修改 | 验收 |
|---|---|---|
| G01 P1 | 缓存条目记录读取时的失效代次，命中时校验；退出后即使旧查询写回也不会被采信。保留代次检查，增加测试钩子 `authBeforeStoreHook` | `TestReview104LogoutAfterGenerationCheck`（钩子在比较通过与写回之间插入退出） |
| G02 P1 | `guardedAdminWrite` 内重新读取目标用户，按当前角色 / 启用状态判断；禁用、降级、删除共用；会话版本以数据库当前值递增 | `TestReview104AdminRoleSnapshot`（提升 B、降级 A 交错于禁用 B 之间，最终仍有管理员） |
| G03 P1 | `count_tokens` 改走生成请求同一前半段：正文上限（413）、内存预算、模型解析、授权、全局 / 组 / Key 并发槽，失败不调上游、资源归还 | `TestReview104CountTokensLimits`（1 KB 上限 → 413；全局并发占满 → 不到上游） |
| G04 P2 | 授权规则与生成路径共用，模型组名称在展开前即获准 | `TestReview104CountTokensAuthorizedGroup` |
| G05 P2 | 模型项 `type` 固定为 `"model"`（Anthropic ModelInfo 契约），网关分类移至 `model_type` | `TestReview104ModelMetadataType` |
| G06 P2 | 无类型的详情查询按 text / embedding / image 顺序查找透传账号 | `TestReview104PassthroughModelLookup` |
| G07 P2 | 解析结果区分"未匹配"与"歧义"：歧义（同长多候选、仅大小写不同的多映射）返回 400 `model_ambiguous`，不进透传、不调上游 | `TestReview104AmbiguousNameWithPassthrough` |

评审方 7 个用例已收入仓库（`internal/api/review104_test.go`、`internal/gateway/review104_test.go`），并用评审方自己的 overlay 脚本复跑通过。第 3 节的口径说明已采纳：请求样本测试不等同于真实客户端接入验收；SSE 注释行由网关消费不透传，仅事件透传；`count_tokens` 估算不进入用量账本。

## 1.0.6：复核 `docs/release-review-1.0.5-2026-09-09.md` 的 H01、H02

| 编号 | 修改 | 验收 |
|---|---|---|
| H01 P1 | `count_tokens` 选定上游后领取与生成请求相同的账号并发槽（`max_concurrency`），已满账号跳过、不发请求；正常、失败、换账号都释放 | `TestReview105CountTokensAccountLimit`（账号上限 1 且已占满 → 上游收到 0 个请求） |
| H02 P2 | 版本 / 日期后缀匹配阶段把代表多个大小写变体的候选直接视为歧义，返回 400 `model_ambiguous`，不调上游、不进透传 | `TestReview105CaseCollisionWithVersionSuffix` |

评审方 3 个 `TestReview105*` 用例收入仓库（`internal/gateway/review105_test.go`），含取消后资源归还与计数不进用量账本的通过项。

## 1.0.7：复核 `docs/release-review-1.0.6-2026-09-09.md` 的 H02 遗留

| 表现 | 修改 | 验收 |
|---|---|---|
| `demo`、`demo-1`、`DEMO-1` 下请求 `Demo-1-20260101` 选中了 `demo` | 后缀匹配先按最长候选决定；最长候选若代表多个大小写变体则歧义，不再回落到更短候选 | `TestReview106ResolutionComposition/duplicate_longer_candidate` |
| `demo`、`DEMO` 开透传时请求 `demo-coder` 被误判歧义 | 只有多出的段像版本 / 日期时才参与歧义判断；`coder` 不是版本，视为未匹配，按透传转发原名 | `TestReview106ResolutionComposition/non_version_variant_passthrough` |

评审方 `TestReview106*` 三个用例（含账号槽位在 200 / 404 / 500 后释放、取消释放）收入仓库 `internal/gateway/review106_test.go`。

## 1.0.9：流式转发排查手段（未证实为根因）

| 修改 | 说明 |
|---|---|
| 流式上游请求声明 `Accept-Encoding: identity` | 事件流压缩无收益，压缩端不及时刷新时会延迟送达；这是合理默认，但**尚未证实**是本次 tok/s 差距的原因 |
| `YZAPI_UPSTREAM_HTTP2=0` | 排查用开关，强制对上游只用 HTTP/1.1；默认仍允许 HTTP/2，不因单次测试结果固化 |

回归：`TestCompatStreamRequestsRefuseCompression`。与 1Panel 网关的 tok/s 差距根因未定，正确的对比方法见 1.0.10。

## 1.0.10：把"时间花在哪一段"变成可测

| 修改 | 说明 |
|---|---|
| 调用日志新增 `client_write_ms` | 流式转发时向客户端写入与刷新被阻塞的时间；`upstream_latency_ms − client_write_ms` 约等于纯上游等待。此前 `upstream_latency_ms` 在转发结束后记录，包含交错的客户端写入，不能当作模型生成耗时 |
| `scripts/stream-timeline.py` | 对任一 Base URL 发一条流式请求，打印响应头、首 token、总耗时、chunk 间隔分位数和"成批到达"比例。配合固定节奏的 mock 上游（`tools/mockupstream -delay 50ms` 作为账号），分别打服务端口与域名反代，可以直接看出延迟出现在哪一段 |

对比方法：固定账号、协议、请求参数与 `max_tokens`，新旧版本或不同开关交替执行、每组不少于 10 次，同时比较首字、完成时间、出字间隔与输出量；单看 tok/s 会被首字时刻的变化误导。

## 1.0.11：供应商预设扩充与 Anthropic 兼容入口

| 修改 | 说明 |
|---|---|
| 账号类型可带独立协议集 | DeepSeek、Kimi、智谱、MiniMax、阿里云百炼各新增"Anthropic 兼容（Claude Code）"账号类型，Base URL 指向各家的 `/anthropic` 入口、只讲 `anthropic-messages`；此前这些预设把 OpenAI 与 Anthropic 协议混在同一个 `/v1` 下，Claude Code 同协议直连会打到不存在的 `/v1/messages` |
| 创建 / 编辑账号按账号类型校验协议 | 选择 Anthropic 兼容入口时协议默认且只能为 `anthropic-messages`，前端切换账号类型自动刷新协议与地址 |
| 新增 9 个预设 | 阶跃星辰、百度千帆、Groq、Mistral、Together AI、Fireworks AI、Cerebras、LM Studio、自定义 (Anthropic 兼容)，共 26 家 |

回归：`TestRegistryConsistency`（预设一致性、Anthropic 入口不得复用 `/v1`）、`TestAccountTypeNarrowsProtocols`。

## 1.0.12：同类工具考察后的十项补充

对应 `docs/competitive-survey-2026-09.md` 第 3 节的 1–10 项。没有引入配额预占，也没有内置订阅账号 OAuth 池。

| 项 | 修改 | 说明 | 验收方式 |
|---|---|---|---|
| 1 成本估算 | 内置参考价目表（按模型、USD / CNY、每百万 token，标注 `2026-06` 版本），首次启动写入、可在"设置 → 计价"逐条改价或一键恢复内置；网关按每次尝试计价（缓存 token 按答复尝试计），折算成本记入日志、小时汇总、报表、总览与用户中心；`settings.pricing` 设基准币种与汇率 | 价格查找顺序：同供应商 → 通用 → 其他供应商；精确 > 最长前缀，容忍厂商前缀与版本后缀。任一尝试无价时 `cost_known=false` | `internal/pricing` 单测、`TestCostPerAttemptAndRollup` / `TestCostUnknownWhenUnpriced`、api-crud 计价用例；后台改价后新日志的 `cost` 立即变化 |
| 2 缓存自检 | 账号"映射"弹层的"缓存自检"按钮：用同一段 ~1.5k token 前缀连打两次，展示两次的 prompt / cached / cache_write 与延迟，判定第二次是否命中 | 支持 Anthropic（`cache_control`）、OpenAI Chat / Responses（自动前缀缓存）、Gemini（隐式缓存 `cachedContentTokenCount`） | `POST /api/admin/accounts/{id}/cache-check`；对真实供应商第二次 `cached>0` |
| 3 Key 级限制 | API Key 可设有效期、模型白名单（只能是自己可见的模型）、每分钟请求 / token 上限；用户组也可设每分钟请求 / token 上限 | 数据面：过期 401 `api_key_expired`，白名单外 403 `key_model_not_allowed`，超限 429 `rate_limited` / `token_rate_limited` 带 `Retry-After: 5`；按最近 60 秒滚动统计，请求在准入计数、token 在结束计数 | `TestKeyRestrictionsAndGroupLimits`、api-crud 用例；用户中心新建 / 编辑 Key 的表单 |
| 4 Gemini 原生协议 | 新协议 `gemini-generate`：客户端入口 `/v1beta/models/{model}:generateContent`、`:streamGenerateContent?alt=sse`、`:countTokens`、`GET /v1beta/models[/{model}]`，认证支持 `x-goog-api-key` 与 `?key=`；错误按 Google 形状返回。上游侧 Gemini 预设拆成"原生 Gemini API（Gemini CLI）"与"OpenAI 兼容"两种账号类型，自定义 / New API 预设也可勾选该协议；账号探测、发现模型、缓存自检都支持原生入口 | 四种客户端协议与四种上游协议两两互转：Gemini ↔ Chat 直接转换，Gemini ↔ Anthropic / Responses 经 Chat 分片串联；工具调用、图片、思考部分、`thinkingBudget`、JSON 输出模式都有映射；同协议直连时请求体原样转发、只发 `x-goog-api-key`（Google 会校验多余的 Bearer 头） | `internal/gateway/convert/gemini_test.go`（5 个）、`internal/gateway/gemini_test.go`（5 个端到端：Gemini CLI 形态直连、Gemini 客户端 → OpenAI 上游、OpenAI 客户端 → Gemini 上游、Claude Code → Gemini 上游流式、模型列表与错误形状）、smoke 新增 9 项（56）、mock 上游新增 Gemini 端点 |
| 5 思考转正文 | "设置 → 基础"开关：跨协议转换时把 thinking / reasoning 以 `<think>…</think>` 放进正文，供不认识 `reasoning_content` 的客户端显示；`thinking.budget_tokens` ↔ `reasoning_effort` 双向映射 | 只影响转换路径，同协议直连不动 | `TestReasoningToContentMode`；开关打开后 Chat 客户端调 Anthropic 上游能在正文看到思考 |
| 6 解析可见性 | 每个响应带 `X-Upstream-Account`、`X-Upstream-Model`、`X-Upstream-Protocol` | 便于在客户端侧核对"打到了哪个账号 / 模型 / 协议" | `TestCompatUpstreamHeaders`；curl -i 查看 |
| 7 熔断探测 | 账号冷却到期后只放一个探测请求（半开），成功即恢复、失败则重新冷却；探测超时 30 秒自动释放 | 避免冷却结束后一批请求同时撞上仍在故障的上游 | `TestHealthHalfOpenProbe`；smoke 的 failover 段 |
| 8 组级限速 | 见第 3 项：用户组每分钟请求 / token 上限 | | 同上 |
| 9 配置版本 | 账号、模型组、价目、设置的每次改动前自动快照；"设置 → 配置版本"可查看、手工打点、一键回滚（事务内整体恢复，快照里没有的设置段回到默认） | `GET/POST /api/admin/config/snapshots`、`POST /{id}/restore` | `TestConfigSnapshotAndRestore`、api-crud 用例 |
| 10 加权灰度 | 账号增加权重：同一优先级内按权重随机排序，优先级仍是硬序 | 权重 0 视为 1；用于新供应商小流量灰度 | `TestOrderUpstreamsWeighted`（分布检验） |

验证：`go test -race ./...` 全绿；`scripts/smoke.sh` 56 项；`scripts/api-crud.py` 90 项。登录页与 README 已把 Gemini CLI 列入适配客户端。

同版本附带一个修正：此前 `HTTP_PROXY` / `HTTPS_PROXY` 被当作显式代理地址读入，`NO_PROXY` 不生效，连回环地址的上游也会绕代理（本机压测因此每请求多 4 ms、封顶约 250 req/s）。现在只有 `YZAPI_HTTP_PROXY` 是强制代理，其余情况遵循标准环境变量语义。性能对比（零延迟 mock，清掉代理后）：1.0.12 相对十项之前单请求多约 10 µs，16 并发吞吐 1.4–1.7 万 req/s 对 2 万 req/s，只在机器打满时可见。

用户中心（`56a3d28`）：用量统计新增估算费用统计卡与分项费用列，调用日志新增费用列与详情项，未计价显示虚线短横并有提示。

验收清单：`docs/acceptance-1.0.11-1.0.12.md`。

升级：直接替换镜像；首次启动写入内置价目表与 `usage_hourlies.cost_micros` 等新列，不重算历史成本（历史日志 `cost_known=false`）。

## 1.0.13：独立验收复核 R112-01…05（`docs/acceptance-review-1.0.12-2026-09-11.md`）

| 编号 | 问题 | 修改 | 验收方式 |
|---|---|---|---|
| R112-01 P1 | 配置回滚清空账号密钥（`Account.APIKeyEnc` 是 `json:"-"`，快照根本没存） | 快照改用独立持久化结构 `snapshotAccount`（公共 Account 不变，浏览器摘要仍不含密钥）；载荷 `version:2` + sha256 校验，校验不符 409 且不动数据；v1 旧快照恢复时沿用同 id 账号当前密钥，无处可取的账号停用恢复并在 `missing_keys` / 界面提示中列出 | `TestR112RestoreKeepsCredential`（含网关看到解密后的 key）、`TestR112RestoreV1SnapshotWithoutKeys`、`TestR112RestoreRejectsCorruptSnapshot`；api-crud 恢复后真实探测 |
| R112-02 P1 | 切换币种给历史金额换标签、混币种累加 | 账本固定美元：计价时把人民币单价折成美元入账，展示时按显示币种换算；`cost_micros` 语义改为美元微单位，所有出口经 `Display` 换算；管理端日志新增换算后的 `cost`；升级时一次性把早期构建的金额折成美元（`cost_ledger` 标记） | `TestR112CurrencyDoesNotRelabelHistory`（1 USD → 7.2 CNY，新旧行同口径求和）、`TestCostAndCurrency`；api-crud 币种切换用例 |
| R112-03 P1 | 缓存写入单价未参与计算 | `convert.Usage` 新增内部字段 `CacheWriteTokens`，Anthropic 非流式 / 流式 / 直连 / 转换 / 串联流全部保留；尝试记录与日志新增 `cache_write_tokens`；`Cost` 增加 cacheWrite 参数，按 `cache_write_per_m` 计价（未填按输入价），读 / 写 / 普通输入互不重叠 | `TestCacheWritePricing`、`TestR112CacheWritePricing`（五条路径均为 3750 微美元） |
| R112-04 P2 | 未知用量尝试被忽略仍标"费用已知" | 任一尝试 usage 为 unknown / partial 即 `cost_known=false`，金额保留为已知部分 | `TestR112UnknownAttemptCost` |
| R112-05 P2 | 空价目表不能正确回滚 | 快照 `prices` 改为指针：字段存在即整体恢复（空集合也恢复为空），只有 v1 快照缺字段才不动 | `TestR112RestoreEmptyPrices`；api-crud 空价目表恢复用例 |

评审方 `docs/review-repros/accept112/run.py` 六个断言全部通过（`TestReview112SnapshotContainsEncryptedKey` 的夹具因持久化结构改名改为经 `captureConfig` 断言）。全量 race、smoke 56 项、api-crud 90 项通过。「设置 → 计价」的文案改为"显示币种"，并说明账本固定为美元。

## 1.0.14：第二轮复核 R113-01…03 与并行评审意见（`docs/acceptance-review-1.0.13-2026-09-11.md`）

| 编号 | 问题 | 修改 | 验收方式 |
|---|---|---|---|
| R113-01 P1 | 账本迁移遗漏尝试记录内的金额，重建聚合回到旧币种数值 | 迁移逐行处理 `call_logs`：请求金额与 `attempts[].cost_micros` 一起折算并打 `cost_ledger="USD"`；标记升为 `usd-v2`，已跑过 1.0.13 第一版迁移（标记 `usd`）的库只补转尝试金额 | `TestR113MigrationRollupConsistency`（迁移后 `logstore.Aggregate` 与请求金额一致）、`TestLedgerV1Upgrade` |
| R113-02 P1 | 迁移与标记不在同一事务，失败重试重复折算 | 整个迁移在一个事务内：先占位标记（并发实例只有一个成功）、再改数据、最后写版本；读标记只把 RecordNotFound 当"未迁移"；逐行标记使重复运行天然幂等。迁移移到 journal 写入线程启动之前，旧二进制留下的 journal 记录在提交时经 `LegacyCostFixer` 转换一次 | `TestR113MigrationRetryAtomic`（触发器注入失败，回滚后重试只除一次）、`TestLedgerUSDDisplayStampsOnly`、`TestLegacyCostFixer`、`TestCostFixerAppliedOnCommit` |
| R113-03 P2 | 快照恢复把禁用的价格变成启用 | 恢复价目在 Create 前记下 Enabled，Create 后显式写回 false | `TestR113RestoreDisabledPrice`（禁用行保持禁用、启用行恢复启用、禁用行不参与计价） |
| 并行评审 | Anthropic → Chat → Responses 串联流偶发丢缓存写 | `chainStream` 等第一段 goroutine 结束再合并用量（第二段看到终止事件时第一段可能尚未写入） | `TestR112CacheWritePricing` 第五条路径在 `-race` 下稳定 |
| 并行评审 | 部分已知费用显示成"未计价" | 四处日志视图：`cost_known=false` 且金额 >0 显示 "≥ 金额" 并提示"部分计价"，金额为 0 才显示"未计价" | 人工：让一次尝试 500 无 usage 后成功，日志费用显示 ≥ |
| 并行评审 | Postgres 恢复后不重置序列 | 恢复事务末尾按方言对 accounts / model_mappings / model_groups / model_prices 执行 `setval` | 代码审查；SQLite 不受影响 |

两轮评审的 `docs/review-repros/accept112/run.py`、`accept113/run.py` 全部通过；全量 `go test -race`、smoke 56、api-crud 90 通过。真实客户端与真实供应商的端到端验收仍未执行。

## 1.0.15：第三轮复核 R114-01/02（`docs/acceptance-review-1.0.14-2026-09-11.md`）

| 编号 | 问题 | 修改 | 验收方式 |
|---|---|---|---|
| R114-01 P1 | `logstore.New` 内部已同步回放 journal，之后才装费用修正函数，旧记录原样入库且永远不再被改 | 修正函数改为构造参数 `logstore.WithCostFixer`，在打开 journal、首次 drain、后台协程之前安装；`SetCostFixer` 删除，不再存在与后台提交并发的 setter | `TestR114StartupReplay`（按主程序顺序：迁移 → 带修正函数构造 → 关闭，journal 里的 720 万微人民币入库为 100 万微美元并打标记）、`TestCostFixerAppliedOnCommit`（启动回放与后续提交都经过修正函数） |
| R114-02 P1 | 1.0.13 期间新产生的美元记录（两边都是美元、无逐行标记）被当作旧人民币尝试再除一次 | 迁移记录库的来源版本（`cost_ledger_origin`），对无标记行按证据逐行判定：尝试之和远大于请求金额的是 1.0.13 迁移过的旧行，按比例把尝试缩放到请求金额上（不依赖当时汇率）；两边一致且早于 1.0.13 迁移时刻的是回放进来的 1.0.12 记录，两边折算；其余只打标记。早期 1.0.14 库里无法判定的行标 `unverified` 并告警，不折算。journal 修正函数按同一来源规则，只对来自 1.0.12 的库、且早于迁移时刻的记录折算 | `TestLedgerV1Upgrade`（三类行各自结果）、`TestR114V113NewUSDRecords`（评审形状）、`TestLedgerV2UnverifiedRows`、`TestLegacyCostFixer`（来源 v0 折算、v1 不折算、迁移后创建的不折算） |

三轮评审的 `run.py` 全部通过（第三轮夹具里 `SetCostFixer` 改为构造参数写法，语义不变）。全量 `go test -race`、smoke 56、api-crud 90 通过。真实客户端、Postgres 多实例仍未实测。

## 1.0.16：第四轮复核 R115-01/02（`docs/acceptance-review-1.0.15-2026-09-11.md`）

| 编号 | 问题 | 修改 | 验收方式 |
|---|---|---|---|
| R115-01 P1 | 标了 `unverified` 的行仍按美元进入聚合与展示 | 状态贯穿全链路：`UsageHourly` 新增 `cost_unverified` 计数，`Aggregate` 对 unverified 行不累加任何金额、只计数（重建同样生效）；迁移把 1.0.14 回放时按美元记入小时汇总的金额按同一归属扣回并计数，同时置 `cost_known=false`；管理端 / 用户端日志 `cost=0`、`cost_unverified=true`，报表 `summary.cost_unverified` 与各分布项计数；四处日志视图显示"币种待核实"，用量页费用卡提示待核实条数 | `TestR115UnverifiedCostNotReported`（报表 cost=0、计数 1，管理端列表 / 详情与用户日志一致）、`TestLedgerV2UnverifiedRows`（小时汇总扣回、`Aggregate` 不计）、`TestAggregateUnverifiedCost` |
| R115-02 P1 | 来源不明的 journal 记录被直接标成 USD | 修正函数与库内迁移共用一套判定：v0 来源且早于迁移时刻的记录折算；v1 来源（1.0.13 自己的美元记录）标 USD；其余来源有金额的记录标 `unverified` 且 `cost_known=false`，无金额的标 USD | `TestR115UncertainJournal`、`TestLegacyCostFixer` |
| 并行评审 | 汇率 ≤ 3 时"尝试 / 请求 > 3"的判定不可靠 | 汇率小于 4 时，v1 来源早于迁移时刻且带尝试金额的行不再套用比例规则，直接标 `unverified` | 代码审查（现实汇率不会低于 4，作为保护） |

四轮评审的 `run.py`（6 + 3 + 2 + 2）全部通过；全量 `go test -race`、smoke 56、api-crud 90 通过。已被早期 1.0.15 回放错误标成 USD 的行（只可能存在于跑过 1.0.15 的库，实际只有本地演示库，其 journal 为空）没有可靠证据可追溯，不做猜测性补救。

## 1.0.17：第五轮复核 R116-01/02（`docs/acceptance-review-1.0.16-2026-09-11.md`）

| 编号 | 问题 | 修改 | 验收方式 |
|---|---|---|---|
| R116-01 P1 | 1.0.15 已标 `unverified` 的行，其金额仍留在小时汇总里；1.0.16 沿用 `usd-v3` 标记而直接跳过 | 标记升为 `usd-v4`；看到 `usd-v3` 时在同一事务里扫描所有 `unverified` 行，按当时入账的归属从小时汇总扣回并置 `cost_known=false`，随后推进标记；失败整体回滚，重启不重复扣回 | `TestR116UpgradeAlreadyUnverified`（触发器注入失败 → 回滚；重试 → 同一小时内已确认的 500 微美元保留、待核实计数 1；二次启动无变化；`Reconcile` 日志与汇总一致） |
| R116-02 P1 | 低汇率保护把 1.0.13 旧行标为待核实后，用仍是人民币的尝试金额从美元小时汇总里扣，出现负数 | 扣回改为"当时实际记入的金额"：来自 1.0.13 的库用按请求金额缩放后的尝试金额（小时汇总已随请求一起折成美元），其余来源用原始尝试金额；跨账号按各自尝试归属扣 | `TestR116V1UnbookUsesLedgerCurrency`（汇率 2、两账号尝试 50 万 / 150 万人民币、请求 100 万微美元：账号 1 扣 25 万、账号 2 扣 75 万，同小时另一笔 300 微美元保留，无负数） |
| 补充 | 对账只核对请求数与 Token | `Reconcile` 同时核对费用（美元账本，待核实行不计）与待核实条数 | `TestR116UpgradeAlreadyUnverified` 末尾 |

五轮评审的 `run.py`（6 + 3 + 2 + 2 + 2）全部通过；全量 `go test -race`、smoke 56、api-crud 90 通过。说明：1.0.16 也写 `usd-v3` 标记但已做扣回，若某库确实跑过 1.0.16（实际只有本地演示库，且没有 unverified 行），v4 步骤会再扣一次；1.0.16 未发布，故不为它单独区分。

## 1.0.18：第六轮复核 R117-01 与升级边界（`docs/acceptance-review-1.0.17-2026-09-11.md`）

| 编号 | 问题 | 修改 | 验收方式 |
|---|---|---|---|
| R117-01 P1 | 修理 v3 时读回 origin=v0，把已经是美元的小时汇总再除一次汇率 | 小时汇总整表折算只在库完全没有标记的第一次迁移执行（`!found`），任何后续步骤都不再碰；修理时若还有无标记行，不按来源猜测，一律标待核实 | `TestR117V3OriginV0MustNotRedivideHourly`（小时表保持 100 万微美元；无标记行标待核实） |
| 边界 | 跑过 1.0.16（已扣回）的库再升级会重复扣回 | 以 `cost_known` 作为逐行证据：只扣 `cost_known=true` 的待核实行（1.0.15 状态），1.0.16 处理过的行（已置 false）不再扣；1.0.15 期间本就是 false 且有金额的行没有证据，不动、日志报数，建议用保留期重建结算 | `TestR117V3AlreadyUnbookedMustNotSubtractAgain`、`TestR116UpgradeAlreadyUnverified` |
| 建议 | | 升级过 1.0.15 / 1.0.16 的库在升级后跑一次「计量维护 → 对账」，对账已核对费用与待核实条数，有差异按保留期重建 | 手工 |

六轮评审的 `run.py`（6 + 3 + 2 + 2 + 2 + 4）全部通过；全量 `go test -race`、smoke 56、api-crud 90 通过。

## 1.0.19：第七轮复核 R118-01（`docs/acceptance-review-1.0.18-canvas-chat.md`、`docs/acceptance-review-1.0.18-2026-09-11.md`）

两份复核都关闭了费用数据路径上的 R117 与"已扣回再扣"边界。剩余一条 P2：v3 修理成功后仍打"未剔除、请重建"告警，因为计数发生在把 `cost_known` 置 false 之后。现在在修理前计数，本趟结算的行不再被报；告警措辞改为"没有证据，先对账，有差异再重建"。回归：`TestR118RepairMustNotWarnAsUnsettled`（1.0.15 主路径静默、无证据行报数）。七轮评审的 `run.py`（6 + 3 + 2 + 2 + 2 + 4 + 2）全部通过；全量 `go test -race`、smoke 56、api-crud 90 通过。

复核结果（`docs/acceptance-review-1.0.19-canvas-chat.md`、`docs/acceptance-review-1.0.19-2026-09-11.md`）：R118-01 关闭，无新增阻断项；发布包 1.0.19 对应提交 `1c0dd0a` 的业务代码，本节之后只有文档变更。

## 1.0.20：Coding 场景性能——先补观测，不改热路径（`docs/coding-performance-changes-2026-09-11.md`）

| 修改 | 说明 | 验收方式 |
|---|---|---|
| 日志新增 `queue_wait_ms` | 等待网关 / 用户组 / Key 并发槽的时间；在取槽前后计时，失败也记录 | `TestTimingsRecorded` |
| 日志新增 `first_content_ms` | 首个带生成内容（正文、思考或工具调用增量）的事件写向客户端的时刻；按客户端协议判定，角色事件、空增量、心跳、仅 usage 不算；非流式为正文写出时刻；找到后不再解析事件 | `TestEventHasContentPerProtocol`（四协议 16 例）、`TestFirstContentWriterFiresOnce`（事件跨 Write 分片）、`TestTimingsRecorded`（同协议流、转换流、非流式） |
| `first_byte_ms` 改名展示 | 管理端与用户中心改为"上游响应头到达"并带说明，不再叫"首字节" | 界面 |
| 「最大重试次数」改为「最多尝试次数」 | 说明它是含首次的总次数 | 界面 |
| 文档 | `docs/coding-performance.md` 按评审修订；`docs/api.md` 补耗时口径 | |

实测（同协议 Anthropic 流式，零延迟 mock）：网关在 4 KB / 200 KB / 1 MB 请求体上分别多出约 0.3 / 2.9 / 12.9 ms 首字节时间，故本轮不改热路径。

## 1.0.21：Coding 性能观测的验收修正（`docs/coding-performance-acceptance-bd68104.md`、`docs/acceptance-review-coding-perf-canvas-chat.md`）

三个 P2 与材料缺口全部处理：首内容判定读取实际字段（空增量、签名、`null` 不算）；观测器只挂 SSE 分支，流式与非流式统一为"Write 成功返回之后"打点；`docs/api.md` 区分时间点与时长并收紧差值的解释；识别 CRLF 分隔；基准脚本 `scripts/bench-bigbody.sh` 与原始结果 `docs/perf/bigbody-2026-09-11.txt` 入库，含观测器开关前后对比（差异在噪声内）。评审夹具 `perf-bd68104/run.py` 通过。详见 `docs/coding-performance-changes-2026-09-11.md` 第 7 节。

## 1.0.22：Coding 性能观测第三版（`docs/coding-performance-acceptance-298cdd9.md`）

失败的 Write（含部分写入后出错）不再记录首内容；Responses 对象形 `delta` 也能判定；基准脚本记录二进制哈希、剔除非 200 样本、可记逐次样本；新增观测器微基准（首内容前每个非内容事件约 1.5 µs，之后直通 0 分配）；报告首段、第 5 节与第 3 节结论按验收收窄。详见 `docs/coding-performance-changes-2026-09-11.md` 第 8 节。

## 1.0.23：Coding 性能观测第四版（`docs/coding-performance-acceptance-d199ab8.md`）

工具调用名称事件计入首内容：Anthropic `content_block_start`（`tool_use` 且有 `name`）、Responses `response.output_item.added`（`function_call` 且有 `name`）；对象形 `delta` 递归检查非空字符串。新增端到端 `TestToolNameIsFirstContent`。详见 `docs/coding-performance-changes-2026-09-11.md` 第 9 节。

## 1.0.24：Coding 性能观测第五版（`docs/coding-performance-acceptance-5f8236e.md`）

对象形 Responses `delta` 只按载荷字段（`text` / `delta` / `arguments` / `partial_json` / `refusal` / `value` / `content`）判定，元数据字符串、数字、布尔不算；成对正反用例入库。详见 `docs/coding-performance-changes-2026-09-11.md` 第 10 节。

## 1.0.25：内置价目表按 2026-09-12 官网复核

原表停留在 2026-06，主力型号（GPT-6 Astra、GPT-5.6 Sol / Terra / Luna、GPT-5.5、Claude Fable 5.1 / Opus 5 / Sonnet 5、Gemini 3.x、Grok 4.6、DeepSeek V4、Kimi K3、GLM-5.x、Qwen 3.8、豆包 2.x 等）全部缺失。现按各供应商官网价格页逐家抓取重写，来源与抓取方式记在 `docs/pricing-sources-2026-09.md`；分档计价取最低档并在备注写明其他档，促销价与牌价在备注区分，官网不再列出的旧行保留并标"未复核"。`BuiltinUpdated` 改为 `2026-09`。

已部署实例：首次启动只补缺失的行，已有行（含你改过的）不动；要整体换成新表用「设置 → 计价 → 恢复内置」，它会重建全部内置行、保留自定义行。费用按上游模型名匹配，最长前缀优先（`gpt-5.5-pro` 命中自己的行而不是 `gpt-5.5`）。

## 1.0.26：客户端识别、接入指引、价目表同步（`docs/changes-2026-09-12-client-guide-priceimport.md`）

- 日志记录客户端标签（从 User-Agent 与识别头判断：claude-code、codex、gemini-cli、opencode、cline …）与 User-Agent；管理端日志可按客户端筛选，详情显示；用量报表新增按客户端分布（按明细日志统计，保留期内）。
- 用户中心新页「接入指引」：Claude Code / Codex / OpenCode / Gemini CLI / Cline / SDK 的可复制配置。
- 「设置 → 计价 → 同步价目」：从 LiteLLM、EasyCLIProxyAPI、自定义 URL 或上传文件导入，先预览后应用，手工行默认保留，内置行可恢复；价目行带来源与"已改"标记。

## 1.0.27：1.0.26 验收修复（`docs/changes-2026-09-12-client-guide-priceimport.md` 第 7 节）

- 价目同步改为「预览取得 plan_id → 应用只写预览过的内容」；EasyCLIProxyAPI 真实文件（对象形 `models`）可解析；每行过与手工新增相同的校验，无效行列出不写入；预览不再消耗配置快照；币种不同的行默认保留并在预览标出币种，勾选后才改；写库后运行态重载失败返回 503。
- 价格行 `(provider, pattern)` 唯一（小写存储，启动时去重并建唯一索引），新增 / 修改撞键 409。
- 客户端识别按整个产品名与 Referer 主机名匹配，不再用子串；`by_client` 与用量汇总使用同一小时窗口。
- 接入指引 OpenCode 示例改用 `{env:YZAPI_API_KEY}`。

## 1.0.28：1.0.27 验收修复（`docs/changes-2026-09-12-client-guide-priceimport.md` 第 8 节）

- 价目同步的 `plan_id` 原子领取（并发应用只有一个成功，失败可重试）；预览缓存加行数预算。
- 升级前的配置快照恢复价目时统一小写、按规则合并同键行、跳过并报告无效行；恢复后价目重载失败返回 503。
- 创建价目 / 用户组 / 账号 / 策略组 / 敏感词 / 审计样本时 `enabled:false` 真正生效。
- 目录解析里无效条目不再遮蔽同键的有效条目；PostgreSQL 上唯一索引迁移加 advisory lock。
- 接入指引：OpenCode V1/V2 结构说明、Gemini CLI 仅 HTTPS 说明。

## 1.0.29：1.0.28 验收修复（`docs/changes-2026-09-12-client-guide-priceimport.md` 第 9 节）

- 创建时 `enabled:false` 的插入与禁用在同一事务，失败整体回滚。
- 预览缓存的份数与行数改为硬上限（413 / 429），领取不再淘汰有效预览。
- 配置快照恢复：界面显示价目被跳过 / 合并的报告；恢复先刷新全部运行态再报告价目重载失败。
- 备注与 User-Agent 按 UTF-8 字符边界截断。

## 1.0.30：1.0.29 验收修复（`docs/changes-2026-09-12-client-guide-priceimport.md` 第 10 节）

- 所有"先写库再刷新运行态"的管理接口统一：运行态刷新失败返回 503 并列出失败子系统，不再静默返回 200；快照恢复刷新全部运行态后汇总报告。
- User-Agent 截断含省略号不超过 200 字节。

## 1.0.31：1.0.30 验收修复（`docs/changes-2026-09-12-client-guide-priceimport.md` 第 11 节）

- 路由 / 合规向量构建：向量已写库但索引重载失败返回 503，不再报成功；审计样本编辑报告构建失败。
- 合规引擎在首次成功加载规则前一律阻断（不再空规则放行）；启动时合规启用而规则读取失败则拒绝启动。
- 配置页在恢复返回 503 时仍显示价目跳过 / 合并报告。

## 1.0.32：1.0.31 验收修复（`docs/changes-2026-09-12-client-guide-priceimport.md` 第 12 节）

- 智能路由设置保存后检查网关快照重载，失败返回 503。
- 新增路由样本报告 `failed>0` 的向量构建失败。
- 配置页恢复：成功后关闭抽屉并刷新缓存（修复 1.0.31 的回归）；503 正文的恢复报告可读并展示。

## 1.0.33：1.0.32 验收修复（`docs/changes-2026-09-12-client-guide-priceimport.md` 第 13 节）

- 智能路由设置整份固化在网关快照代次里，重建失败时请求整体沿用旧设置。
- 写库成功但运行态刷新失败的 503 带 `committed` 与已创建资源；新增「重新加载运行态」接口与按钮；创建接口幂等（相同重试不再建重复账号 / 词 / 样本）。

## 1.0.34：1.0.33 验收修复（`docs/changes-2026-09-12-client-guide-priceimport.md` 第 14 节）

- 创建幂等键由数据库唯一索引强制：账号名、（策略组, 敏感词）、（策略组, 样本文本摘要）、（标签, 样本文本摘要）；升级时同名账号改名、重复词 / 样本保留最早一条。
- 账号重试比较全部生效字段，不同即 409；查询出错不再插入；命中既有样本仍执行请求的向量构建。
- 手动「重新加载运行态」失败的响应不再声称已写库，可直接重试。

## 1.0.35：1.0.34 验收修复（`docs/changes-2026-09-12-client-guide-priceimport.md` 第 15 节）

- 幂等键升级迁移：单事务 + PostgreSQL advisory lock；同名账号改名不再可能重名；重复敏感词 / 样本合并为带有效状态的一行（启用、向量、备注、阈值都不丢），被删行记日志。
- 批量导入路由样本会把既有样本一并构建向量；批量导入敏感词对既有与并发冲突幂等。
- 编辑账号名 / 敏感词撞唯一键返回 409；重复键识别基于驱动错误码。

## 1.0.36：1.0.35 验收修复（`docs/changes-2026-09-12-client-guide-priceimport.md` 第 16 节）

- 幂等键迁移在同一事务里建好唯一索引；重复样本按配置的向量身份选幸存者，不再丢掉当前可用向量。
- 批量路由样本：备注严格比较；`created` 取数据库实际插入数，被抢先的行照样构建。
- 编辑撞键后读取冲突资源失败返回 500，不伪造 409。

## 1.0.37：1.0.36 验收修复（`docs/changes-2026-09-12-client-guide-priceimport.md` 第 17 节）

- 向量身份有了唯一的解析规则（账号 Base URL + 映射后上游模型），迁移与运行态一致；空旧身份视为兼容；坏设置中止迁移。
- 幂等键索引按元数据核对确为唯一且列正确，同名错误索引在同一事务里重建。
- 批量导入路由样本：集合查询分块、一次最多 2,000 条；写入后核对失败返回带 `committed` 的 503，重提幂等。

## 1.0.38：1.0.37 验收修复（`docs/changes-2026-09-12-client-guide-priceimport.md` 第 18 节）

- 向量客户端由一条 SQL 的账号快照构造，密钥、地址、模型必属同一代次。
- 向量按产生它的快照身份存储，配置在请求飞行期间切换不会错标。
- 幂等键索引核对排除部分 / 表达式索引，不合格者在锁内重建。

## 1.0.39：1.0.38 验收修复（`docs/changes-2026-09-12-client-guide-priceimport.md` 第 19 节）

- 向量端点地址统一规范化，迁移保留运行态能装载的向量。
- 向量写回是绑定文本与代次的条件更新：构建期间被编辑 / 删除或被更新代次写过的样本不再被旧结果覆盖。
- 幂等键索引按名逐个核对，同表无关索引不再导致启动失败。

## 1.0.40：1.0.39 验收修复（`docs/changes-2026-09-12-client-guide-priceimport.md` 第 20 节）

- 向量构建改为数据库裁决的领取令牌，先开始的构建不能覆盖后开始的构建（含身份 A→B→A 的顺序）。
- 幂等键索引核对包含 collation 与排序，`NOCASE` 等同名索引会被重建为精确键。

## 1.0.41：1.0.40 验收修复（`docs/changes-2026-09-12-client-guide-priceimport.md` 第 21 节）

- 向量构建计数守恒：在领取与读回之间被更晚构建抢走的行计入 `failed`，不再静默成功；按 ID 构建的读回按主键限定，领取不改 `updated_at`。

## 1.0.42：1.0.41 验收修复（`docs/changes-2026-09-12-client-guide-priceimport.md` 第 22 节）

- 向量构建的计数守恒覆盖每条退出路径：早期批次报错时，后续已领取未发送的行也计入 `failed`。

## 1.0.43：自定义 JSON 接口（非对话模型接入）、语言自动选择

- 新账号类型 `custom`（自定义接口）与协议 `custom-json`：账号声明自己提供的客户端路径（`endpoints`，如 `/systemone`），客户端 `POST /v1/<路径>` 的 JSON 请求体原样转发到 `<服务地址>/<路径>`，只改写 `model`、注入 Key，响应原样回传；鉴权、模型映射 / 透传、用户组授权、限流、并发、健康冷却、调用日志、用量（`prompt_tokens` / `completion_tokens` 或 `input_tokens` / `output_tokens`）与计价照常。未声明的路径 404，类型不匹配 400 `model_type_mismatch`。内置预设 `typesafe`（TypeSafe Jev）与 `custom-json`。详见 `docs/api.md` "自定义 JSON 接口"。
- 管理端账号表单新增「接口路径」（类型为自定义接口时显示，预设自动填充）；模型组可选自定义接口类型；日志 / 用量的类型筛选含自定义接口。
- 界面语言按浏览器语言偏好列表自动选择（简体、繁体、英文；其它语言回退英文），手动选择仍优先。
- 数据库：`accounts` 表新增 `endpoints` 列（自动迁移，其他类型账号为空）。升级直接替换二进制或镜像。

## 1.0.44：1.0.43 验收修复（`internal-docs/changes-2026-09-20-custom-json-endpoints.md` 第 6 节）

- 自定义接口用量：`prompt_/completion_tokens` 与 `input_/output_tokens` 是别名，不再相加；OpenAI 命名优先；显式 0 记为已确认的零消耗，`usage` 无计数字段才是 unknown。
- 接口路径规范化按路径段去掉 `/v1` 前缀，`/v1beta/x`、`/v10/x` 保持原样；数据面派发时再核对内置前缀。
- 自定义接口的成功响应保留上游 2xx 状态码（200 / 201 / 202 …），日志同码；对话等转换协议仍统一为 200。

## 1.0.45：1.0.44 验收修复（`internal-docs/changes-2026-09-20-custom-json-endpoints.md` 第 7 节）

- 接口路径规范化幂等：开头的全部 `/v1` 段一次去完（`/v1/v1/x` → `/x`），读出再保存不再改变路径；去前缀后落在内置路由上的输入首次保存即拒绝。
- 自定义接口的显式零用量在错误响应上同样记为已确认，重试链路里"零用量 5xx → 成功"的请求用量与成本均为已知。

## 1.0.46：接入指引新增「自定义接口 / TypeSafe」

- 用户中心接入指引新增标签页：列出当前用户有权使用的自定义接口模型及其 `POST /v1/<路径>`，附 curl、TypeSafe Python SDK（`TypeSafeClient(base_url, api_key)` / `TYPESAFE_BASE_URL`）与 requests 示例，地址取自站点设置。
- `GET /api/user/models` 对 `custom` 类型模型返回 `endpoints`。

## 1.0.47：TypeSafe 预设自带默认映射

- 供应商预设新增 `default_mappings`；TypeSafe (Jev) 预设为 `jev → jev-latest`（官方 SDK 默认模型 ID，另有 `jev-preview`、固定版本 `jev-1.13.0`）。管理界面选中供应商且映射为空时自动填入；创建接口未给映射且未开透传时服务端按预设填入。

## 1.0.48：图生图与图片编辑（`internal-docs/changes-2026-09-22-image-edits.md`）

- 新入口 `POST /v1/images/edits`、`POST /v1/images/variations`，与 `generations` 共用同一个文生图账号和模型映射：一次设定同时支持文生图、图生图 / 局部重绘 / 多图合成、变体。
- multipart 表单由网关解析后原样重编码转发（字段、文件名、Content-Type、字节不变，只改写 `model`），JSON 形态同样支持；响应原样回传。
- 图片响应的 `usage` 新增 gpt-image 系列的 `input_tokens` / `output_tokens` 命名（此前只认 `prompt_tokens` / `completion_tokens`）。
- 请求体上限沿用「性能设置 → 最大请求体」，多图编辑请按需调大。
- 接入指引 curl / SDK 页新增图片生成与编辑示例。


## 1.0.49：账号类型「文生图」更名为「图像」

- 该类型现已同时承接文生图、图生图与变体，界面与文档改称「图像」（繁体「圖像」，英文 Image），内部键 `image` 与接口字段不变。

## 1.0.50：1.0.49 验收修复（`internal-docs/changes-2026-09-22-image-edits.md` 第 7 节）

- 图片用量解析保留缓存明细：`prompt_tokens_details.cached_tokens` / `input_tokens_details.cached_tokens` 按所选命名对取值，缓存输入按缓存单价计费（1.0.48 引入的回归）。
- multipart 按原始部分转发：`quoted-printable` 等 Content-Transfer-Encoding 的部分不再被解码，编码头与字节原样到达上游。

## 1.0.51：接入指引新增「图像」标签页

- 列出当前用户有权使用的图像模型及三个入口，附文生图（JSON）、图生图 / 编辑与变体（multipart 表单）的 curl 示例和 Python openai 示例；原 curl / SDK 页里的图片示例移到这里。中、繁、英三种文案。

## 1.0.52：备份与还原（`internal-docs/changes-2026-09-24-backup-restore.md`）

- 「设置 → 备份与还原」：一键生成整机备份包（`VACUUM INTO` 一致性数据库快照、计量 journal、`credential.key` 与 `jwt.key`，带 SHA-256 清单）并下载；上传备份包还原：校验通过后暂存，网关自行退出，容器 / systemd 拉起时在打开数据库前换入，被替换的目录保留在 `data/pre-restore-<时间>/`；校验失败不改动任何文件。
- 命令行 `yzapi -restore <备份包>`：新服务器或停止的实例直接还原。
- 每日自动备份：按本地时间整点生成到数据目录 `backups/`，只保留最新 N 份。
- 只支持默认路径的内嵌 SQLite；PostgreSQL 或自定义 `YZAPI_DB_DSN` 时明确拒绝并说明原因。备份包含上游 Key 的解密材料，界面有提示。
- 接口：`GET/POST /api/admin/backups`、`GET /api/admin/backups/:name/download`、`DELETE /api/admin/backups/:name`、`POST /api/admin/backups/restore`、`PUT /api/admin/settings/backup`。

## 1.0.53：1.0.52 验收修复（`internal-docs/changes-2026-09-24-backup-restore.md` 第 5 节）

- 热备一致性：先复制 journal 与密钥再对数据库取快照，归档只写副本、校验和来自归档字节；包内检查点固定为 0，还原后整份 journal 幂等重放。打包期间的追加、提交、检查点推进与轮转不再导致包无法还原或漏计量。
- 换入可续做：按"暂存里还在 = 未装入"逐目录续做，保留目录名持久化，最后确认数据库与密钥在位才清除等待标记；确认失败拒绝启动。
- 上传隔离：每次上传在私有目录解包校验，坏包不影响已在等待的还原；同时只允许一份等待中的还原，再传有效包返回 409 `restore_pending`。
- 自定义 `YZAPI_DB_DSN` 的 SQLite 与 PostgreSQL 在列表、创建、还原、自动备份和命令行还原中一致拒绝。
- 自动备份在该小时已有备份时跳过，重启不重复生成；解包总量上限 16 GB。

## 1.0.54：1.0.53 验收修复（`internal-docs/changes-2026-09-24-backup-restore.md` 第 6 节）

- 备份的重放边界改由数据库快照自带：计量写入器在每次提交的同一事务里记录"journal 代次:已提交偏移"，备份包的检查点取快照里的边界。保留期已清理原始明细、但仍在 journal 里的历史记录，还原后不再被重复计入小时汇总；同一份备份重复还原结果不变。
- 轮转与备份复制互斥，轮转先写新代次再截断。
- 自动备份失败时在该小时内每分钟重试；启动时清理未发布的上传目录。

## 1.0.55：1.0.54 验收修复（`internal-docs/changes-2026-09-24-backup-restore.md` 第 7 节）

- 启动时两个检查点取较新者：数据库里随提交原子写入的边界领先于文件检查点（提交后、写文件前崩溃）且落在当前文件的行边界上时以数据库为准，不再回退，保留期已清理明细的历史记录不会在重启后重复计入汇总；尚未提交的尾部仍正常重放。

## 1.0.56：安全、稳定性与前端审计修复

- **认证、权限与出站安全**：
  - 服务端强制校验 `must_change_password`：首次登录或被重置密码后，改密前所有 `/api/admin/*` 与 `/api/user/*` 返回 403 `must_change_password`。
  - 登录接口增加按客户端 IP 限流（20 次/分钟，返回 429 `rate_limited`）与 Argon2id 并发上限；新增 `YZAPI_TRUSTED_PROXIES`（默认不信任任何代理头，显式配置反代 IP/CIDR 后才采信转发头用于登录限流与日志 `client_ip`）。
  - 出站 SSRF 防护与代理隔离：始终拦截云元数据与链路本地地址，新增 `YZAPI_BLOCK_PRIVATE_UPSTREAM=1` 可额外拦截 RFC1918 / 回环 / CGNAT 目标；直连与显式出站代理使用独立 `Transport` 隔离，开启私网拦截时显式代理可正常转发而 `NO_PROXY` 直连目标仍严格执行拨号检查。
  - 账号池与 Elasticsearch 凭据防泄露：修改账号 `base_url` 或 ES `url`（含由空改为非空）时必须重新提供凭据，禁止复用 `"******"` 或留空（即使 `skip_test: true`）；账号发现/测试与 ES 测试在复用已存凭据时同样禁止替换地址。Elasticsearch `api_key` / `password` 落盘与配置快照全面加密存储，启动时自动迁移存量明文配置与历史快照并重算校验和；快照详情接口脱敏 ES 密钥。
  - CORS 收敛到数据面路由（`/api/*` 不再输出通配 CORS 头）；`/metrics` Token 改用常量时间比对；`jwt.key` 原子独占创建；会话版本号原子递增；自定义时间范围 `range=custom` 拒绝倒挂或超过 366 天的区间（400）；配置自动快照在 4xx 校验失败时回滚丢弃，不挤占有效历史。
- **数据面稳定性与协议转换**：
  - Web 登录失败锁定（`locked`）与数据面 API Key 鉴权解耦，避免暴力尝试登录误伤在线业务 Key；鉴权仅对 `ErrRecordNotFound` 负缓存并动态校验 `expires_at`。
  - 所属用户组停用时直接返回 403 `group_disabled`，不再回退到默认组；四个模型列表/详情接口（`/v1/models`、`/v1beta/models` 及详情）均按 API Key 白名单过滤。
  - 修复 Gemini 原生路径含冒号模型名解析；模型名合法性校验前置到领取账号并发槽与半开探测槽之前，非法模型直接返回 400 且不触发冷却或占用探测机会。
  - 修复并发队列与请求体内存预算的定时唤醒竞态、`chunked` 请求体内存预算读完后按实际大小缩容、`bodyBudget` / 并发槽 / 空闲超时流 `defer` 释放、半开探测在重试/取消路径上的状态回滚、Key+组 RPM 原子准入与月度配额跨月翻页。
  - SSE 扫描器增加 16 MiB 单行/事件上限并保留无尾换行 EOF 事件，多行 `data:` 逐行加前缀；修复 `ResponsesStreamToChat` 对 `response.failed` 的错误处理与 `CachedTokens` 保留、`ChatStreamToAnthropic` 扣除缓存输入 Token、SSE `Content-Type` 大小写兼容、`stream_options` 400 原始响应体保留、multipart 折叠重复 `model` 字段、合规文本提取覆盖完整对话历史与工具结果。
- **合规、计量、计价、Elasticsearch 与备份**：
  - 合规引擎增加全角/零宽字符归一化、词库/样本未全量向量化或维度不匹配时标记 `Degraded`、`Reload` 串行化互斥，以及向量解析对空/NaN/Inf 校验。
  - 计量 journal 的共享 `journal_state` 仅限 SQLite（PostgreSQL 多实例互不覆盖检查点）；修复超过 1 MiB 撕裂行回扫、损坏尾部推进检查点、真实按主键 5,000 行分批清理与幂等 `Close()`。
  - PostgreSQL 账本迁移改用 `NUMERIC` 除法与 `BIGINT` 防截断，计价钳制负数与 `int64` 溢出、通配符查找按确定顺序排序。
  - Elasticsearch 审计队列接入安全出站传输与 64 MiB 内存上限，完整解析 `_bulk` 响应错误（HTTP ≥300、读取/截断/JSON 解析失败或 `errors:true` 均记为失败并计入 `dropped`），停机分批刷写，保留期清理支持取消与 `index_prefix` 校验。
  - 备份包创建与暂存互斥、唯一临时文件名、`gz.Close()` 检查、拒绝重复 `manifest.json`、校验 `credential.key` 格式及路径遍历拦截。
- **前端安全与体验**：
  - 用量趋势图 Tooltip 对序列名与坐标轴值做 HTML 转义，消除存储型 XSS；登出、改密、401 与重新登录时统一清理 React Query 缓存，避免同标签页切换账号残留上一用户数据；新增全局 `ErrorBoundary`、Blob 错误响应解析、登录后回跳原页面、设置页 `backup` 标签直达路由、快照详情空安全与恢复后全量缓存失效、备份还原前弹窗确认、账号抽屉按账号类型过滤协议、后台轮询静默错误处理、倒计时归零清理定时器与 HTTP 局域网剪贴板兜底。
- **升级说明**：直接替换二进制或镜像，无破坏性表结构变更；历史明文 Elasticsearch 配置与历史配置快照会在首次启动时自动加密迁移。如部署在 Nginx / 1Panel / Caddy 等反向代理之后，建议配置 `YZAPI_TRUSTED_PROXIES`。

## 1.0.57：通用异步任务中转（火山方舟 3D / 视频生成）

- **异步任务接口**：`custom` 账号新增 `async_endpoints`（与同步 `endpoints` 显式隔离，同一路径全网关只能是一种模式，跨账号混配返回 400 `endpoint_mode_conflict`）。`POST /v1<路径>` 创建任务（JSON 或 multipart），网关先把任务 ID 绑定到调用者与创建账号再返回；`GET` / `DELETE /v1<路径>/{id}[/<子路径>]` 与 `POST /v1<路径>/{id}/<子路径>` 只转发回创建账号、只对创建者开放，二进制结果流式透传且不受整体请求超时限制；不转发无 ID 的任务列表。
- **恰好一次计费**：任务到终态时按上游 `usage` 结算一次，写一条 `request_id = task-<id>` 的独立结算日志（归属创建时的用户组与 Key）；运行中的累计用量不提前结算；终态无 `usage` 记 `unknown`。原子状态流转 `pending → pending_log → billed` 配合 `call_logs.request_id` 唯一索引，崩溃后补写不重复入账。
- **后台补账**：每分钟补完未落日志的结算，并对客户端未查询的任务按 2 / 5 / 15 / 30 / 60 分钟退避向原账号查询（多实例整数 CAS 抢占）；72 小时、上游 404 或账号删除后放弃，放弃后客户端再查到终态仍会结算。
- **防绕过与防重复下单**：拒绝 `callback_url` / `webhook` / `webhook_url` / `notify_url`；单用户未结算任务数上限 `max_inflight_async_tasks_per_user`（默认 20，取消不受限）；创建请求发出后遇到网络错误或 5xx 不切换账号重试。
- **预设与界面**：新增 `volcengine-tasks` 预设（内置供应商 29 家，默认映射 Seed3D 3.0 `doubao-seed3d-3-0-261128`，已用真实任务验证创建、轮询与一次性结算；3.0 创建须带 `geometry_quality`；支持「拉取模型」，只列出方舟 `api_supported` 含 `contents/generations` 的 3D / 视频模型，并用不会创建任务的空请求探测每个模型的开通状态，标注「已开通 / 未开通 / 不可用」，「全选」跳过未开通与不可用）；账号表单新增「异步任务路径」，性能设置新增「单用户在途异步任务数」，用户中心接入指引按网关从上游模型判定的任务类型（3D / 视频）分别给出创建 / 轮询 / 取消示例，并说明轮询间隔、结果链接时效、无回调、在途上限与仅创建者可查询；只有异步模型的用户不再看到 TypeSafe 示例。同步自定义接口行为不变。
- **升级说明**：新增 `custom_tasks` 表与 `accounts.async_endpoints` 列，启动时自动迁移；停机时先停后台补账再关闭计量日志。

## 1.0.58：账号与映射测试真实探测（不再返回假 0 ms）

- **真实探测与跳过标记**：`POST /api/admin/accounts/test` 与 `POST /api/admin/accounts/:id/test-model` 新增 `skipped` 字段。图像与普通自定义接口账号不再返回假的 `0 ms` 绿色成功，而是明确标记 `skipped: true`（前端抽屉显示信息提示，映射弹窗显示灰色「未测试」并附原因悬停提示）。
- **火山方舟异步任务免费探测**：`volcengine-tasks` 账号的连接测试、保存前验证与单模型映射测试复用免费空内容探测请求，已开通返回真实延迟，未开通或模型不存在直接报错并附原因。
- **升级说明**：直接替换二进制或镜像，无表结构变更。

## 1.0.59：价格系数与金额 / Token 双额度

- **价格系数**：用户组新增价格系数（默认 1，范围 0.01 – 100，可低于 1），单个用户可覆盖（留空则跟随用户组）。计费金额 = 成本 × 系数，每次调用把系数与计费金额一起固定记录，改系数只影响之后的调用；异步任务按创建时的系数在终态结算。
- **用户只看到计费金额**：用户中心的调用日志、用量统计与「我的用户组」里的金额都是计费金额，不再显示成本价，也不返回系数；管理端日志、用量统计与概览同时显示成本、计费金额与毛利（计费 − 成本），可按用户、用户组、模型等维度查看。
- **金额与 Token 双额度**：用户组与单个用户都可设置月度 Token 配额与金额额度（按计费金额），四项同时生效、先到先限，分别返回 `quota_exceeded` / `money_quota_exceeded` / `user_quota_exceeded` / `user_money_quota_exceeded`（429）。设有金额额度时不会调用没有配置价格的模型（403 `model_unpriced`）。用户中心「我的用户组」同时展示本人与整个用户组的 Token 和金额用量。remix 这类子操作创建的派生任务与创建请求一样检查额度与价格、按当时系数计费；查询、下载与取消不受额度限制。
- **结算不漏账**：异步任务的结算日志确认写入 journal（或已提交数据库）后才标记为已结算，创建时上游就返回终态的任务同样如此（其计费金额随任务记录在同一次写入中冻结；任务记录写不进数据库时创建请求返回 503 `task_store_unavailable`，不把网关无法记账的任务 ID 交给调用方，创建本身的用量仍记在该请求日志上；remix 等派生任务同样如此，其应答已是终态时用量记在该次请求日志上；用量日志暂时写不进 journal 时，新建异步任务与派生任务直接返回 503 `ledger_unavailable`，不调用上游，查询与下载不受影响（已知限制：请求已到上游后 journal 与数据库同时失效、且进程在恢复前重启时，这一次的用量没有任何可持久化之处，无法补回）；日志丢失后补记的金额与原账单一致，不受之后改价或删价影响）；journal 暂时不可写时任务保持待补账，记录提交后由后台补账完成，进程中途退出也会在重启后补记，且不会重复计入额度。
- **升级说明**：`users`、`user_groups`、`call_logs`、`usage_hourlies`、`custom_tasks` 增加计费列，启动时自动迁移；首次启动把已有记录回填为计费金额 = 成本（系数 1），因此本月已发生的消耗会计入新设置的金额额度；回填与完成标记同一事务提交，升级中断后下次启动继续完成；同一小时新旧调用混在一起时，旧调用的金额会补进对应汇总行（按时间点匹配，同一小时以不同时区写入也能对上）；已用 1.0.59 早期构建完成过回填的库，启动时按保留期内的调用日志一次性补齐少记的汇总计费金额（同一小时的多条汇总行按合计比较，只补不减）；升级后回放的旧 journal 记录同样按系数 1 计费；用量对账同时比对计费金额。不设置系数和金额额度时，计费与额度行为与之前一致。
- **管理列表更紧凑**：用户、用户组列表与用量分布表合并了相关列（角色与用户名、用户组与系数、启用与状态、两项并发上限、用量与额度、成本与毛利），常见宽度下不再需要左右滑动。
- **修正项目地址**：「关于」页面与关于弹窗的项目地址指向 https://github.com/liningbest/yzapi。
- **验证范围**：本版本计费与迁移在单实例 SQLite 上完成验收；PostgreSQL 未实测。

## 1.0.60：未声明自定义路径 404 不污染调用日志与失败率

- **过滤未知 `/v1/*` 探测日志**：`HandleCustom` 仍保持「先鉴权、再判路径」（未认证返回 401，已认证但未声明路径返回 404 `not_found`，不泄露路径是否存在），但未命中任何已声明同步/异步路径的 404 与路由匹配前的 401/403 不再写入 `call_logs`、不再拉高概览失败率，仅在 `YZAPI_LOG_LEVEL=debug` 记录调试日志（与 `/v1/models`、`/v1beta/*` 未知路径一致）。解决 `deepseek-harness` 优先试探 `POST /v1/files` 再回退 `/v1/messages` 时每轮刷出无用户 404 的问题；命中已声明异步路径后查不到任务 ID 或跨用户查询的 404 仍正常记录完整用户归属的调用日志。
- **升级说明**：直接替换二进制或镜像，无表结构变更。

## 1.0.61：发现模型时提示上游已移除的在用映射

- **缺失模型警告与清理**：在账号抽屉点击「拉取模型」且上游返回非空列表时，自动比对当前已配置映射的上游模型名（`upstream_model`），若存在未出现在上游列表（或开通探测为 `not_found`）的映射，发现弹窗顶部展示警告并列出受影响条目，支持一键「从表单移除（保存后生效）」（同步清理对应的 `test_model`，且不关闭弹窗便于直接勾选新模型）；关闭弹窗后抽屉内对应映射行持续显示警告提示，修改为有效模型后即时消除。同步中、繁、英三套文案。
- **升级说明**：纯前端改动，直接替换二进制或镜像，无表结构变更。

## 1.0.62：热路径性能优化、高可用容错、精细化治理与对外运营体系

- **热路径提速与防绕过**：单遍扫描 JSON 请求体并局部字节拼接改写模型名，同协议透传无需完整反序列化/序列化，配合 `Content-Length` 预分配读体与 cgroup 自适应内存预算（本机 Apple M1 Pro 上 `BenchmarkEndToEnd_Passthrough_2MB` 基准约 3.7–4.0ms、2.58MB/op）；同步校验嵌套重复 JSON key 防止计费与白名单走私。
- **高可用与流式稳定性**：新增按会话前缀哈希的粘性路由（闲置 15 分钟 / 最长 1 小时自动失效）、模型级冷却与多 Key 独立按哈希冷却池、流式首包前完整事件探测与自动 Failover（最长 10 秒提前提交响应头）、SSE 空闲保活心跳、以及按主机配置的上游请求体 gzip 压缩。
- **精细化计费与推理强度上限**：`ModelPrice` 扩展支持 1 小时缓存写（`cache_write_1h_per_m`）、长上下文门槛与倍率、以及 `fast` / `ultrafast` / `flex` service tier 倍率（跨协议流式与重试均完整保留）；用户组新增 `max_reasoning_effort` 与 `reasoning_effort_action`（`downgrade` / `reject`），覆盖 OpenAI `reasoning_effort` / `reasoning.effort`、Anthropic `output_config.effort` / `thinking.budget_tokens` / `thinking.type:"adaptive"` 与 Gemini `thinkingConfig`。
- **多 Key、单账号代理与日志增强**：账号支持 `extra_api_keys` 轮询与单账号 `proxy_url`（覆盖数据面、异步任务轮询、模型发现与探测，响应中自动脱敏代理凭据）；调用日志支持按客户端 IP、API Key 与耗时/Token/费用排序筛选，以及管理员（非只读）查看 ES 归档正文。
- **对外运营与认证安全**：新增公开运营模式、自助注册（邮箱黑名单、Gmail 归一化与数据库部分唯一索引防刷、邀请码、初始余额）、通用 OAuth2 / OIDC SSO、TOTP MFA（防覆盖、防重放、错误锁定及 OAuth 二次校验）、只读管理员角色（`readonly_admin`）、兑换码、系统公告、在线 Playground，以及基于 `calls.jsonl` journal + `balance_debits` 幂等账本的预付费余额与 5h/24h 滑动消费窗口（支持 `SIGKILL` 精确补扣与 7 天已结算账本自动分批清理）。
- **升级说明**：首次启动自动执行 `AutoMigrate`、老用户 `canonical_email` 回填与部分唯一索引创建，兼容 v1.0.61 平滑升级；建议单实例或按用户粘滞部署以保证预付费余额强一致。当余额账本临时不可读导致无法核实用户余额时，预付费准入按 fail-closed 原则返回 `503 balance_unavailable` 暂停放行，余额查询返回 `503`，待账本恢复后自动恢复核实；已提交的管理员调额/兑换返回 `adjusted:true` / `balance_unavailable:true` 以区分「入账成功」与「余额暂不可查」。

## 1.0.63 原生 Responses、GPT-6.3 Astra 与断连诊断

- 升级前备份数据库并核对自定义单价。启动会增加任务、定价和用户组字段。已有单价保留，新增 Astra 参考价，支持长上下文、缓存分时长及后台窗口折扣。
- 默认保护 `gpt-6.3-astra`，包括映射到该上游名的别名。此类 Responses 请求需要原生上游，只有 Chat 账号时无法调用。其他模型的无状态协议转换保留，转换时可能忽略不兼容工具。Chat-only 仍不能续接 `previous_response_id`。
- 文件、后台任务和已登记的对话绑定用户、网关密钥和原始上游凭据。同凭据下可切换授权模型。保护名单外的原生模型可透传未登记的旧对话 ID。同步记录写入失败会告警并继续返回和计费，后续引用可能失败。
- 文件上传按授权模型选路。核对反代和 `native_body_kb` 限制，Responses 与文件请求最多 128 MiB。后台持续推理需用户组单独授权。参见[接入说明](api.md#gpt-63-astra-与原生-responses)。
- 在账号池明确选择 Magpie、CPA 订阅通道或 OpenAI API。旧账号保持兼容模式，不自动启用 WebSocket。新增按能力选路、Codex 模型目录、专项检测和独立的 Codex Persistent 用户组权限。WebSocket 按连接串行转发并逐轮计费，部署前确认反向代理允许升级。
- WebSocket 握手失败可切换账号，发送生成请求后不重放。取消终态依据实际用量计费，ES 归档按回合截断。空闲连接计入每实例 512、每用户 16、每 Key 8 的上限。握手与生成分别限流，详见[上游接入说明](api.md#magpiecpa-与官方-api)。更新 1Panel 反代模板时应保留实际服务端口。
- 调用日志新增请求体读取、最后一次 HTTP 响应头等待、首事件和中断阶段。管理台「断连与耗时」按筛选条件统计 499 和账号耗时。旧日志不回填阶段，未收到响应头的失败尝试也累计上游耗时。
- 上传截断与 JSON 语法错误分别记录。存在后备候选时 SSE 预读最多 1 秒，单账号直接转发响应头。断连后停止上游请求并保留已缓冲的用量。可选 HTTP 103 默认关闭，部署时仍需核对反代读超时。

## 1.0.64 模型映射能力与通用专项检测

- 升级前备份数据库。启动时自动增加模型映射能力和任务绑定字段。旧账号及未覆盖的映射保留原有行为，旧客户端省略能力字段时保留同名映射设置。兼容历史配置快照和已绑定文件。
- 所有 Responses 预设共用同一组能力开关和专项检测。在账号编辑或映射快捷编辑中单独设置。可直接清除旧账号级覆盖。切换预设保留自定义映射，模型组继续使用原候选顺序。
- [服务端视频读帧](api.md#服务端视频读帧)默认关闭。`server_video` 兼容旧名 `cpa_video`。MP4 上传遵循原有优先级和健康状态。同一映射同时支持完整 Files 和受限暂存时使用完整 Files。受限暂存缺少读帧确认时只记录告警，按上游用量计费并保留原响应。旧的 `video` 开关保持原义。合成视频检测可能计费，不自动修改配置。
- 修复快捷编辑更换测试模型时，旧映射被重复写入导致保存失败的问题。

## 1.0.65 一键检测并配置模型能力

- 写入管理员可对已保存的 Responses 文本映射逐 Key 检测，查看依据和差异，确认后只应用选中的变更。未确认、限流或各 Key 不一致时保留现状。检测可能产生上游费用，详见[使用说明](api.md#一键检测并配置)。
- 无需迁移或重配。原有账号预设、旧版映射、手动编辑及专项检测继续可用。自定义接口、火山方舟异步任务和其他非 Responses 账号不参与。
- 兼容模式下，原本继承的映射只保存确认的增减项。函数调用与压缩续接需回传随机口令，客户端读帧需匹配视频引用。原件下载受限时单独提示，不默认勾选文件能力。

## 1.0.66 用户中心、模型广场和在线体验

- 用户中心按团队自用和对外运营模式显示登录页、额度与用量。新增公告中心，开启预付费后可查看余额、兑换记录、升级后的赠额与调账，以及最近 7 天已结算的扣款。余额与入账按分显示，小额消费保留更多小数。原有账本和扣款规则不变。
- 对外运营默认隐藏组内用量、路由顺序和上游信息。管理员可单独开启供应商与上游模型展示。两种公开配置均隐藏网关账号头和底层传输错误，对上游 HTTP 拒绝响应保留合规的参数路径等排错信息。团队模式保留原有同协议错误正文。对外部署请检查 [监控接口访问控制](deploy.md)。
- 模型广场展示用户标准单价、可用协议、各条线路的能力组合和近一小时专项检测结果。兼容模式不会因默认允许透传而自动点亮能力。旧账号和模型映射无需重配。
- 接入指引补充 Responses、WebSocket、文件、视频和持续推理示例。在线体验保留 Chat，增加 Responses、附件和推理选项。文件和视频在请求结束后尝试删除，上传明确被拒时不再误提示清理失败。

## 1.0.67 模型思考等级与 Codex 模式

- 文本模型支持后台读取上游目录。可以在账号编辑、快捷映射中单独指定固定档位和 Ultra，也可以恢复自动。多 Key 账号仅展示共同声明的档位。
- 模型广场、接入指引、在线体验和 Codex 目录按模型和用户组显示可用选项。Ultra 解析为对应固定档位，Codex Persistent 沿用独立授权。
- 升级自动添加模型映射和调用日志字段。旧配置无需修改，旧客户端省略字段时保留原设置。普通请求不等待上游目录，自定义 JSON 和异步任务接口不参与档位发现。
- 补齐 Codex 目录必需字段与旧客户端兼容过滤。保留账号优先级、会话绑定和视频路由，历史配置更新受权限检查。WebSocket 仅在等待新回合时计算客户端空闲超时。
- 管理端和用户端日志可核对请求与转发档位，管理员可按档位筛选。订阅型 Responses 保留 Persistent 权限校验，普通 Chat 和非订阅 Responses 可传 `disabled` 关闭思考。
- Magpie 的模型列表仅给出 `codex/` 前缀 ID 时，手动拉取和后台刷新都能从独立的 Codex 目录匹配档位。目录仅声明 `persistent` 时保留普通固定档位的转发行为。混合账号池中，请使用 `reasoning.effort="persistent"` 明确选择支持该能力的订阅通道。

## 1.0.68 Codex Persistent 状态与接入指引

- 账号编辑和快捷映射在「推理强度」中统一展示固定档位、Ultra 和 Persistent。展开可分别查看上游目录声明和当前映射的启用状态。仅由预设启用时，界面会提示用户目录的展示条件。
- 模型广场按线路展示已授权的 Codex Persistent。在线体验提示如何切换到 Responses，接入指引补充 Codex 客户端和单次 API 请求的使用说明。
- 管理端和用户端日志保留原始档位值，并解释订阅通道的 `persistent → disabled` 参数转换。日志只反映转发参数，无法证明上游实际推理时长。
- 从 1.0.67 升级无需迁移数据库或修改配置。现有授权、选路、请求转发和计费规则保持不变。

## 1.0.69 按模型目录自动启用 Responses 能力

- 10 项 Responses 能力默认跟随每条文本模型映射的上游声明。多密钥账号只自动启用共同声明的能力。没有声明时沿用原预设，保留旧版自定义清单、单项开关和协议转换。
- 账号编辑与快捷映射支持逐项自动、手动开启或关闭。一键检测保留手动关闭的选项，应用其他检测结果时其余自动项仍跟随目录刷新。自动发现只读目录，不触发付费检测。
- Codex Persistent 仍需用户组单独授权，持续推理单次输出上限须为 0。模型广场区分自动启用和近期验证，个人额度页显示推理权限，在线体验及接入指引按可用能力提供选项和示例。
- 重启或目录缓存过期后，已绑定资源仍可通过原账号、原密钥处理。关闭存储不会阻断后台任务的轮询和取消，关闭后台任务也不会阻断已存响应的查询。升级无需迁移配置，自定义 JSON 接口不参与自动启用。

## 1.0.70 Agent 图片上传与模型目录持久化

### Agent 图片

- DeepSeek Harness 和其他兼容客户端可以通过 Files 上传图片。Chat、Responses、Messages 和 Gemini 之间转换时保留多图、工具截图和本地图片引用，兼容 Gemini 的多种字段写法和 URL 安全的 Base64。
- 暂存图片默认写入数据目录，按用户和密钥隔离。引用图片时流式编码，纯内联图片沿用原有的请求体预算和排队规则。性能设置可调整容量、有效期和并发预算。用量报表可单独查看文件操作。
- 单用户的磁盘文件和仅内存文件各占对应容量的 25% 以内，总计最多 128 MiB。默认保留 1 小时。图片原文未加密，请限制数据目录和备份的访问权限。多实例需按密钥保持路由一致并为每个实例配置独立目录。

### 模型目录与思考档位

- 手动发现与后台刷新共用独立缓存表。升级自动建表，保留现有人工设置。重启恢复有效声明，增改映射时保留同一账号仍适用的结果。更新地址、密钥池或协议后重新发现。
- 账号编辑和快捷映射显示获取状态与上次成功时间，刷新不会覆盖未保存的编辑。模型广场、接入指引、在线体验和客户端模型目录读取授权后的结果。
- 支持 Messages 与 Gemini 原生目录分页，区分支持思考与明确声明的档位。混合 OpenAI 中转保留原查询路径。原生协议可在体验页测试非流式文本。用户组限制、手动开关、自定义接口与计费规则保持不变。
- MiniMax、自定义 Anthropic 账号支持兼容目录发现。增加 OpenRouter、LiteLLM 等字段解析，按 Chat、Responses、Messages、Gemini 分开保存和展示同一模型的声明。
- 已保存的文本映射可按协议主动检测固定思考档位。启动前提示请求上限及费用风险。全密钥通过后显示 1 小时近期验证标记。管理端与用户端区分目录声明、近期验证和人工配置，检测不会自动修改转发规则。
- 账号删除和凭据轮换不再依赖目录缓存表。丢弃过期发现响应，标明多密钥预览、未声明及无共同档位，遇到循环游标立即停止。单协议声明优先于共享档位，转换备用线路不再误报原生能力。
- 补齐 Messages 和 Gemini 请求与转发档位日志、Anthropic 模型目录字段和检测结果说明。修复手机账号池遮挡模型入口及桌面映射弹层裁切问题。

## 1.0.71 停用账号的模型发现与推理强度

- 修复停用账号点击「发现模型」后推理强度一闪即逝的问题。使用已保存的连接发现模型后，关闭编辑页或重启网关仍可查看结果。首次添加映射时，保存前即按每个模型的实际声明显示状态。
- 管理员可手动检测停用账号的推理强度和模型能力。停用期间不自动刷新目录，不参与用户请求调度，也不向用户提供模型。重新启用后，有映射的账号会自动刷新目录。
- 停用账号的目录声明超过 6 小时后仅供管理员参考，Codex Persistent 等能力会显示过期提示。更换上游地址、代理、密钥或协议后，旧声明与近期验证标记失效。

从 1.0.70 升级无需手动迁移。主动检测会请求上游，可能产生费用。近期验证标记仅在当前进程保留 1 小时。

## 1.0.72 检测证据、自动纠错与 Responses 兼容

- 管理端分开显示目标档位、上游回报和无效值对照，记录请求阶段和 HTTP 状态。可单独检测图片识别、普通缓存命中和 Persistent 两轮工具调用。新增近 30 天检测记录与临时资源清理重试。
- 自动能力重复失败后临时暂停，手动设置和用户组授权保留。未绑定的 WebSocket 新连接优先尝试同模型的可用原生线路。自动握手不兼容且没有可用原生线路时，完整独立输入可使用原账号及原密钥的 HTTP 流，已发送的生成请求不会重放。
- 新增映射级网关视频抽帧和文本续接。均默认关闭，客户端通过 X-YZ-Mode 主动选择。用户端模型广场、接入指南和在线体验同步更新。Docker 镜像加入 ffmpeg，独立二进制用户使用抽帧前需安装 ffmpeg 和 ffprobe。
- 修复恢复配置快照后多密钥账号只剩主密钥的问题。新快照保留加密的附加密钥。旧快照仅在账号 ID、供应商、地址与代理相同时沿用当前附加密钥，恢复后请按提示核对密钥池。修复 SQLite 并发写入时恢复配置快照可能报错的问题。
- 修复 WebSocket 回退处理心跳、取消和异常响应的问题。单个 JSON 回退响应最大 8 MiB。回退日志与计费归属实际执行生成的账号。客户端取消与上游 5xx 同时发生且没有用量时，保留用量未知状态。Chat 和 Responses 缺少一侧用量时标明部分用量，按已知部分计费。
- 只读管理员可以查看检测记录。观察结果单独展示。取消推理档位检测不清除已有验证。文本续接第 16 轮返回结束提示，视频抽帧不再放大小尺寸视频。
- 从 1.0.71 升级自动建表，已有映射无需改写。检测可能产生上游费用，文本续接会重复发送历史并计入用量。

## 1.0.73 Responses 性能与资源绑定优化

- 同步 Responses 在 `response.created` 转发前完成资源归属绑定，并对并发绑定采用单写者与小批量合并，避免重复 ID 覆盖和已成功响应被存储故障阻断。
- SQLite 日志、任务、余额扣款和清理任务统一协调写入。交互请求期间按小批次提交，降低写锁争用；PostgreSQL 路径保持原有行为。
- 大请求体的同协议模型替换改用局部流式拼接，减少整包复制和内存分配。普通 Chat、`store:false` 和协议转换路径保持原有转发行为。
- 探测请求使用独立连接池并限制并发，新增 SQLite、资源绑定、调度和数据库连接池指标。管理端会明确提示探测资源繁忙，并补充视频抽帧繁忙状态说明。
- 修复 WebSocket Responses 的资源提前绑定、后台任务结算保护、代理探测连接池上限、指标桶并发单调性和发现模型错误重复提示。

从 1.0.72 升级无需手动迁移。资源归属、计费、选路和旧配置兼容逻辑保持不变。

## 1.0.74 PostgreSQL 多实例与写入性能优化

- PostgreSQL 支持按实例配置连接池上限、空闲连接数及连接生命周期。计费、任务结算和余额相关查询增加并发索引，索引构建使用跨实例互斥、并发建索引和超时保护，不阻断正常启动；中断留下的无效索引会在后续启动时检测并重建。
- 健康状态写库改为单写入队列并合并同一账号的连续更新，降低上游故障或高并发重试时的数据库写放大。SQLite 诊断日志重试在每次实际写入时占用写槽，退避等待不再阻塞计费和资源绑定。
- 修复 PostgreSQL 索引维护连接的会话级超时泄漏。网关归还连接池前恢复原有的 `lock_timeout` 和 `statement_timeout`，不会影响后续迁移、计费或运维查询。
- 保持旧 SQLite 数据库字段和向量数据兼容。旧版配置、模型映射、选路、隐私隔离和计费规则无需调整。
- 性能门禁支持 PostgreSQL 隔离数据库压测，并增加多实例共享数据库的验证说明。多实例部署仍需共享 `credential.key` 和 JWT 密钥。
