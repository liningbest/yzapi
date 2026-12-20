<p align="center">
  <img src="web/public/favicon.svg" width="60" alt="YZ AI Gateway">
</p>

<h1 align="center">YZ AI Gateway</h1>

<p align="center">
  自托管 AI 网关与大模型 API 中转，适合团队自用，也可对外提供按量计费的模型 API 服务。
</p>

<p align="center">
  <a href="#快速开始">快速开始</a> ·
  <a href="#用户中心">用户中心</a> ·
  <a href="#按能力选路">按能力选路</a> ·
  <a href="#接入编程工具">接入编程工具</a> ·
  <a href="docs/deploy.md">部署指南</a> ·
  <a href="docs/api.md">API 文档</a> ·
  <a href="README.md">English</a>
</p>

<p align="center">
  <a href="https://github.com/liningbest/yzapi/releases/latest"><img alt="GitHub Release" src="https://img.shields.io/github/v/release/liningbest/yzapi?label=release"></a>
  <img alt="Go" src="https://img.shields.io/badge/Go-1.26-00ADD8?logo=go&logoColor=white">
  <img alt="React" src="https://img.shields.io/badge/React-18-61DAFB?logo=react&logoColor=black">
  <img alt="License" src="https://img.shields.io/badge/License-MIT-green">
  <img alt="Docker" src="https://img.shields.io/badge/Docker-linux%2Famd64%20%7C%20arm64-2496ED?logo=docker&logoColor=white">
</p>

[![管理端用量统计，按模型展示近 30 天的 Token 用量、请求次数、估算成本与计费金额](docs/screenshots/usage-zh.png)](docs/screenshots/usage-zh.png)

<p align="center"><sub>用量统计 · 按模型查看近 30 天的用量和费用。本文截图均使用演示数据，点击可查看大图。</sub></p>

通过一个网关地址接入 OpenAI、Claude、Gemini 等模型。用户可用各自的网关 API Key 连接 Claude Code、Codex、OpenCode、Gemini CLI 或自建应用，无需接触上游密钥。

| 使用场景 | 可以怎么用 |
|---|---|
| **团队自用** | 按项目组开放模型，给成员设置月度预算。成员可以在[用户中心](#用户中心)试用模型、复制接入配置，管理员按用户、模型和客户端追踪用量与成本。 |
| **对外运营** | 开放自助注册或邀请注册，按用户组设置模型权限和计费系数。用户可以先查单价，再用兑换码充值，按请求核对预付余额扣款。 |

网关支持 OpenAI Chat Completions、Responses、Anthropic Messages 和 Gemini 协议。常用对话请求可跨协议转换，原生工具和有状态请求需要相应的上游支持。管理员可以将同一个模型名映射到多个上游，按请求所需能力选路。调用日志记录每次尝试的耗时，便于排查慢请求和 HTTP 499 断连。用量报表分开显示估算成本和用户计费金额。

管理后台和用户中心内嵌在 **单个 Go 二进制** 中，默认使用 SQLite，也支持 PostgreSQL。

<details>
<summary>查看管理端实时概览 · 账号健康、用户组并发与 Token 趋势</summary>

[![实时概览，显示账号与用户组的并发占用、额度和 24 小时用量趋势](docs/screenshots/overview-zh.png)](docs/screenshots/overview-zh.png)

</details>

## 快速开始

### Docker

```bash
docker run -d --name yzapi --restart unless-stopped \
  -p 8080:8080 -v /opt/yzapi:/opt/yzapi \
  ghcr.io/liningbest/yzapi:latest
```

首次启动会打印一次性临时管理员密码：

```bash
docker logs yzapi 2>&1 | grep -A3 "initial administrator"
```

浏览器打开 `http://<服务器IP>:8080`，用 `admin` 和临时密码登录，系统会强制修改密码。也可以用 `-e YZAPI_INITIAL_ADMIN_PASSWORD='YourStrongPass123'` 显式指定。

### Docker Compose

```bash
docker compose up -d
```

加 `--profile postgres` 可以同时拉起 PostgreSQL，环境变量见 [docker-compose.yml](docker-compose.yml)。

### 二进制

从 [Releases](https://github.com/liningbest/yzapi/releases/latest) 下载对应平台的包，解压后：

```bash
YZAPI_DATA_DIR=/opt/yzapi ./yzapi
```

systemd 单元文件见 [deploy/systemd](deploy/systemd)。

### 从源码构建

需要 Go 1.26+、Node 22+、pnpm。

```bash
make all   # 构建前端并编译到 bin/yzapi
make run   # 本地启动，数据目录 ./data
```

完整部署方案（1Panel 编排、镜像构建、多实例 PostgreSQL、备份与升级）见 [docs/deploy.md](docs/deploy.md)。

## 五步上线

1. 在 **账号池** 选择供应商，填写 API Key，将请求模型名映射到上游模型，测试连接。
2. **模型组** 把请求模型按顺序编组，作为授权与 failover 的单位。
3. **用户组** 设置并发、Token 配额、授权模型组。
4. 在 **用户** 中创建账号并分配用户组。若要对外开放注册，在 **设置 → 对外运营 / SSO** 中开启对外运营模式和自助注册，也可要求用户凭邀请码注册。
5. 在 **设置 → 基础设置** 中填写用户实际访问的网关地址，例如 `https://gateway.example.com/v1`。

对外提供**按量计费**的 API 服务时，先核对模型价格和用户组计费系数，再按需开启预付费余额扣费、生成兑换码并设置 5 小时和 24 小时消费上限。使用测试账号完成一次调用，在用量统计中分别核对估算成本和用户计费金额。

对外运营模式下，用户中心默认隐藏组内用量、路由顺序和上游信息。管理员可选择展示供应商和上游模型。请另行设置 `YZAPI_METRICS_TOKEN`，限制 [监控接口](docs/deploy.md) 的访问。

## 用户中心

在**模型广场**比较可用协议和按个人计费规则换算的标准单价。选好模型后，创建个人 API Key，点「模型体验」试发请求，或从「接入指引」复制客户端配置。

[![模型广场展示三款模型的输入、输出和缓存读取单价，以及各条 Responses 线路的能力](docs/screenshots/models-zh.png)](docs/screenshots/models-zh.png)

图中 `gpt-6.3-astra` 的文件处理和服务端视频读帧分属两条线路，单次请求只能使用同一行的能力组合。蓝色标签表示已配置，带 ✓ 的能力在最近一小时内通过了专项检测。截图使用演示配置和模拟上游。

<details>
<summary>模型体验 · 上传文本文件，查看 Responses 回复和首个 Token 耗时</summary>

按模型选择 Chat 或 Responses。支持附件时，可试用图片、文件、音频或视频。API Key 仅保留在当前页面内存中，刷新后需重新填写。体验请求会实际调用网关，可能产生费用。

[![模型体验中上传请求统计文件，查看两种协议的占比、首个 Token 耗时和总耗时](docs/screenshots/playground-zh.png)](docs/screenshots/playground-zh.png)

</details>

<details>
<summary>余额与明细 · 兑换充值，按请求核对扣款</summary>

开启预付费后，可查看可用余额、兑换记录和最近 7 天已结算的扣款。用请求 ID 对照「我的调用日志」，核对模型和实际费用。缓存、长上下文和服务档位都可能影响最终金额。

[![余额与明细按时间列出每笔已结算消费的模型、请求 ID 和扣款金额](docs/screenshots/balance-zh.png)](docs/screenshots/balance-zh.png)

</details>

## 按能力选路

同一个模型名可以映射到多个账号。例如，给 Magpie 和 CPA 都配置 `gpt-6.3-astra`，把 Magpie 排在前面。普通对话优先使用健康的 Magpie 账号。如果 Magpie 没有文件上传能力，CPA 的对应映射已验证并开启服务端视频读帧，指定该模型上传符合条件的 MP4 时就会选中 CPA，随后引用该文件的请求会沿用原账号和密钥。

**10 项 Responses 能力默认跟随模型目录。** 同一账号的所有密钥都声明支持时，对应映射自动启用该能力。其余能力沿用预设，原有自定义清单和手动开关优先。模型广场用「自动」标出目录声明，用 ✓ 标出近期实测通过的能力。Codex Persistent 仍需用户组授权，持续推理单次输出上限须为 0。

在 **账号池** 点击模型数量，为已保存的 Responses 文本映射选择 **一键检测并配置**。网关逐个 Key 检测，展示验证依据和建议变更。检测可能产生上游费用，确认后才会保存选中的变更。也可单独运行专项检测。模型组仍按既定顺序尝试成员模型。

[![账号编辑页中两条映射分别使用自定义能力和预设默认值](docs/screenshots/mapping-zh.png)](docs/screenshots/mapping-zh.png)

**服务端视频读帧**需要上游明确声明该能力或管理员手动开启。受限通道只支持单个不超过 32 MiB 的 MP4 和非流式单工具请求。完整 Files 通道保留「文件」即可。同一映射同时启用两者时，上传优先使用完整 Files。详见[原生 Responses 接入](docs/api.md#gpt-63-astra-与原生-responses)和[视频请求示例](docs/api.md#服务端视频读帧)。

## 接入编程工具

用户中心的「接入指引」页会按管理员配置的地址生成下面这些片段。

**Claude Code**（`~/.claude/settings.json`）

```json
{
  "env": {
    "ANTHROPIC_BASE_URL": "https://gateway.example.com",
    "ANTHROPIC_AUTH_TOKEN": "sk-xxxx",
    "ANTHROPIC_MODEL": "claude-sonnet-4-5"
  }
}
```

**Codex**（`~/.codex/config.toml`）

将网关密钥放入环境变量 `YZAPI_API_KEY`，模型名从模型广场复制。下例使用已配置原生 Responses 的映射。

```toml
model_provider = "yzapi"
model = "gpt-6.3-astra"

[model_providers.yzapi]
name = "YZ AI Gateway"
base_url = "https://gateway.example.com/v1"
env_key = "YZAPI_API_KEY"
wire_api = "responses"
```

**Gemini CLI**

```bash
export GEMINI_API_KEY="sk-xxxx"
export GOOGLE_GEMINI_BASE_URL="https://gateway.example.com"
```

**任何 OpenAI 兼容客户端 / SDK**

```bash
curl https://gateway.example.com/v1/chat/completions \
  -H "Authorization: Bearer sk-xxxx" \
  -H "Content-Type: application/json" \
  -d '{"model":"deepseek-chat","messages":[{"role":"user","content":"你好"}]}'
```

模型名容错解析（大小写、厂商前缀、日期后缀），`count_tokens`、CORS、`Retry-After` 透传，转发响应中的 `X-Upstream-Account` / `X-Upstream-Model` / `X-Upstream-Protocol` 便于核对打到了哪里。跨协议转换的能力边界见 [docs/api.md](docs/api.md)。

## 功能一览

| 模块 | 能力 |
|---|---|
| 对话与工具 | 四种对话协议，流式输出、函数调用、图像输入和推理预算映射。支持 Bearer、`x-api-key` 和 `x-goog-api-key` |
| Agent 图片 | 支持多图、工具截图和临时文件引用。默认落盘，按用户和密钥隔离，流式转发。详见 [Agent 图片上传](docs/api.md#agent-图片上传) |
| 思考等级 | 按 Chat、Responses、Messages 和 Gemini 分别保存目录声明，重启后恢复有效结果。可主动检测固定档位，区分上游声明、近期验证和手动配置。OpenAI 档位可按映射覆盖。模型广场、在线体验和 Codex 目录按权限展示可用档位。Ultra 和 Codex Persistent 单独处理，调用日志可对照请求与转发档位。详见[思考等级与 Codex 模式](docs/api.md#思考等级与-codex-模式) |
| 原生 Responses | 按映射配置 10 项能力，包括 WebSocket 多轮会话、上下文压缩、文件、音视频、存储与续接、后台任务和 Codex 持续推理。支持后台任务查询、取消和断点续流 |
| 更多接口 | 向量、图像生成与编辑、变体、自定义 JSON 接口，以及 3D 和视频生成异步任务。任务按创建者隔离，终态结算 |
| 账号与路由 | 模型发现、多密钥、代理、优先级、权重、自动冷却和半开探测。模型组按序故障转移，`yz-auto` 结合上下文、规则和向量相似度选路 |
| 访问控制 | OAuth2 / OIDC 单点登录、TOTP 双因素认证、只读管理员、邀请注册、Key 有效期及模型白名单 |
| 额度与运营 | 组与 Key 并发、每分钟请求和 Token 限额、月度预算、计费系数、预付余额和兑换码 |
| 计价与对账 | 从 LiteLLM、EasyCLIProxyAPI、URL 或文件预览并同步价格。缓存读写分项计价，保留调用时的单价，支持计量日志回放和小时汇总对账 |
| 监控与审计 | 调用尝试链路、499 断连分布、Prometheus `/metrics`、敏感词与语义审核、拦截或仅审计、可选 Elasticsearch 正文归档 |
| 配置与备份 | 配置快照、回滚、定时备份和整机恢复。备份包含数据库、计量日志及密钥 |
| [用户中心](#用户中心) | 模型广场与单价、模型体验、接入指引、个人 Key、用量与日志、余额与明细、公告中心 |

## 支持的供应商

OpenAI、Anthropic、Google Gemini（原生与 OpenAI 兼容）、DeepSeek、阿里云百炼、腾讯云、火山方舟（对话，另有 Seed3D 3D 与 Seedance 视频的异步任务预设，拉取模型时标注开通状态）、智谱、Moonshot、MiniMax、阶跃星辰、百度千帆、硅基流动、xAI、Groq、Mistral、Together、Fireworks、Cerebras、OpenRouter、vLLM、Ollama、LM Studio、New API、TypeSafe（Jev，走自定义 JSON 接口），以及自定义 OpenAI 兼容 / Anthropic 兼容 / JSON 接口。

DeepSeek、Kimi、智谱、MiniMax、百炼各带独立的 Anthropic 兼容账号类型，Claude Code 可以同协议直连这些国产模型。

## 配置

进程级配置通过环境变量，运行时参数在管理端「设置」页调整。

| 变量 | 默认 | 说明 |
|---|---|---|
| `YZAPI_LISTEN` | `0.0.0.0:8080` | 监听地址 |
| `YZAPI_DATA_DIR` | `/opt/yzapi` | 数据目录（SQLite、凭据密钥、JWT 密钥、计量 journal） |
| `YZAPI_DB_DRIVER` | `sqlite` | `sqlite` 或 `postgres` |
| `YZAPI_DB_DSN` | | PostgreSQL DSN |
| `YZAPI_DB_MAX_OPEN_CONNS` | 驱动默认 | 每个实例的最大数据库连接数，多实例共享 PostgreSQL 时按总连接预算设置 |
| `YZAPI_DB_MAX_IDLE_CONNS` | 驱动默认 | 每个实例的最大空闲数据库连接数 |
| `YZAPI_DB_CONN_MAX_LIFETIME_SEC` | 驱动默认 | 数据库连接最长生命周期，单位为秒 |
| `YZAPI_DB_CONN_MAX_IDLE_TIME_SEC` | 驱动默认 | 数据库连接最长空闲时间，单位为秒 |
| `YZAPI_INITIAL_ADMIN_PASSWORD` | 随机 | 首次初始化的管理员密码，不写入日志 |
| `YZAPI_HTTP_PROXY` | | 强制所有上游请求走此代理；不设时遵循标准 `HTTP_PROXY` / `HTTPS_PROXY` / `NO_PROXY` |
| `YZAPI_TRUSTED_PROXIES` | 空 | 逗号分隔的可信反向代理 IP / CIDR；默认空表示不信任任何代理头（登录限流与日志 `client_ip` 使用直连对端地址） |
| `YZAPI_BLOCK_PRIVATE_UPSTREAM` | `0` | 设为 `1` 时额外禁止访问私网 / 回环 / CGNAT 上游目标（云元数据与链路本地地址始终拦截）；配合显式出站代理时代理路由放行代理本身，`NO_PROXY` 直连仍严格拦截 |
| `YZAPI_UPSTREAM_HTTP2` | `1` | 设为 `0` 时对上游只用 HTTP/1.1，用于排查个别供应商流式不畅 |
| `YZAPI_JWT_SECRET` | 自动生成 | 多实例部署时需统一 |
| `YZAPI_LOG_LEVEL` | `info` | `debug` / `info` / `warn` / `error` |
| `YZAPI_METRICS_TOKEN` | 空 | 设置后 `/metrics` 需要 Bearer 认证 |
| `YZAPI_JOURNAL_FSYNC` | `interval` | 计量 journal 约每秒 fsync 一次；`always` 时每条记录返回前 fsync |
| `YZAPI_SHUTDOWN_TIMEOUT` | `60` | 优雅退出等待秒数 |

管理员密码重置：

```bash
yzapi -reset-password admin
```

## 智能路由

1. 添加一个 **向量** 类型账号，在「设置 → 向量服务」选中并测试连接。
2. 创建「简单」「复杂」两个文本模型组。
3. 「设置 → 智能路由」启用并填写虚拟模型名。
4. 「智能路由 → 样本管理」录入样本并构建向量，用「决策预览」验证。
5. 客户端用虚拟模型名请求，响应里的 `model` 字段为实际命中模型。

## 性能

网关在数据面上的附加开销，同协议 Anthropic 流式请求，零延迟 mock 上游，本机实测：

| 请求体 | 直连上游首字节 | 经网关首字节 | 网关多出 |
|---|---|---|---|
| 4 KB | 0.5 ms | 0.7 ms | 0.2 ms |
| 200 KB | 1.6 ms | 4.3 ms | 2.7 ms |
| 1 MB | 5.8 ms | 18.2 ms | 12.4 ms |

实际延迟取决于部署环境、请求体大小和上游响应速度。吞吐基准（128 并发，非流式约 31k req/s，流式约 10k req/s）见 `scripts/bench.sh`；首字节基准见 `scripts/bench-bigbody.sh`。调用日志里的排队时间、上游响应头时间、首内容时间三段计时可以直接定位真实流量的瓶颈在哪一段。

## 测试

```bash
go test -race ./...            # 单元与集成测试
make smoke                     # 端到端：mock 上游 + 网关，65 项
make crud                      # 管理 / 用户 API 全量往返，93 项
```

## 高可用

多实例共享 PostgreSQL，前置负载均衡。统一 `YZAPI_JWT_SECRET`，把 `data/security/credential.key` 复制到每个实例（上游 API Key 用它加密）。并发计数为实例内计数，多实例时按实例数折算上限。启用预付费后，建议使用单实例或按用户固定实例，保证余额检查一致。

## 目录结构

```
cmd/yzapi           入口
internal/gateway    数据面：鉴权、限流、路由、上游转发、协议转换（convert/）
internal/api        管理 REST API
internal/routing    智能路由引擎
internal/compliance 内容合规引擎
internal/pricing    价目表与成本计算
internal/logstore   异步日志、计量 journal 与小时级聚合
internal/essink     Elasticsearch 正文审计
web/                React + Ant Design 前端
tools/mockupstream  本地模拟上游
tools/loadgen       压测工具
docs/               部署指南、API 契约、性能建议、价目来源、版本说明
```

## 文档

- [部署指南](docs/deploy.md)：1Panel、Docker Compose、二进制 + systemd、多实例 PostgreSQL、备份与升级
- [API 契约](docs/api.md)：数据面与管理面全部接口、错误码、协议转换边界
- [Coding 场景性能建议](docs/coding-performance.md)：编程工具接入的配置建议与耗时口径
- [版本说明](docs/release-notes-1.0.3-1.0.4.md)：各版本变更与升级注意事项

## 设计取舍

- **不做配额预占**：并发与配额在请求准入时判断，Token 在结束时计数，避免预占带来的误拒。
- **上游凭据**。网关可对接供应商 API 和 Magpie、CPA 等中转，密钥加密存储。订阅账号的 OAuth 登录和刷新由上游负责。
- **先观测再优化**：数据面每次改动都以首字节与并发基准对照。
- **管理接口幂等**：创建类接口由数据库唯一索引保证重复提交不产生重复资源；写库成功但运行态刷新失败时返回 503 并明确告知已提交，提供一键重载。

## 贡献

欢迎 Issue 与 PR。提交前请跑通 `go test -race ./...`、`make smoke` 与 `make crud`。

## License

[MIT](LICENSE)
