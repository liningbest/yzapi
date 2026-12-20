<p align="center">
  <img src="web/public/favicon.svg" width="60" alt="YZ AI Gateway">
</p>

<h1 align="center">YZ AI Gateway</h1>

<p align="center">
  A self-hosted AI gateway and LLM proxy for internal teams and customer-facing API services.
</p>

<p align="center">
  <a href="#quick-start">Quick start</a> ·
  <a href="#user-console">User console</a> ·
  <a href="#capability-routing">Capability routing</a> ·
  <a href="#coding-tools">Coding tools</a> ·
  <a href="docs/deploy.en.md">Deployment</a> ·
  <a href="docs/api.en.md">API reference</a> ·
  <a href="README.zh-CN.md">中文</a>
</p>

<p align="center">
  <a href="https://github.com/liningbest/yzapi/releases/latest"><img alt="GitHub Release" src="https://img.shields.io/github/v/release/liningbest/yzapi?label=release"></a>
  <img alt="Go" src="https://img.shields.io/badge/Go-1.26-00ADD8?logo=go&logoColor=white">
  <img alt="React" src="https://img.shields.io/badge/React-18-61DAFB?logo=react&logoColor=black">
  <img alt="License" src="https://img.shields.io/badge/License-MIT-green">
  <img alt="Docker" src="https://img.shields.io/badge/Docker-linux%2Famd64%20%7C%20arm64-2496ED?logo=docker&logoColor=white">
</p>

[![Usage report with 30 days of tokens by model, request volume, estimated costs and billed amounts](docs/screenshots/usage-en.png)](docs/screenshots/usage-en.png)

<p align="center"><sub>Usage by model over 30 days. All screenshots use demo data. Click an image for a larger view.</sub></p>

Connect Claude Code, Codex, OpenCode, Gemini CLI and your own apps to OpenAI, Claude and Gemini through one gateway. Each user gets a gateway API key. Provider credentials stay on the server.

| Use case | What you can do |
|---|---|
| **Internal teams** | Grant model access by project and set monthly budgets per user. Members can try models and copy client settings in the [user console](#user-console). Admins track usage and estimated costs by user, model or client. |
| **Customer-facing APIs** | Offer self-service or invite-only registration. Set model access and billing rates by group. Customers can compare prices, redeem prepaid credits and check individual charges. |

The gateway supports OpenAI Chat Completions, Responses, Anthropic Messages and Gemini. It translates common chat requests across protocols. Native tools and stateful requests require a compatible upstream. Map one model name to multiple providers, route requests by capability and compare estimated costs with user charges. Inspect individual attempts to diagnose slow requests and HTTP 499 disconnects.

The admin and user consoles ship in **one Go binary** with SQLite by default and optional PostgreSQL.

<details>
<summary>View the live dashboard with account health, group concurrency and token trends</summary>

[![Live dashboard showing concurrent requests, group quotas and 24-hour token trends](docs/screenshots/overview-en.png)](docs/screenshots/overview-en.png)

</details>

## Quick start

### Docker

```bash
docker run -d --name yzapi --restart unless-stopped \
  -p 8080:8080 -v /opt/yzapi:/opt/yzapi \
  ghcr.io/liningbest/yzapi:latest
```

The first start prints a one-time admin password:

```bash
docker logs yzapi 2>&1 | grep -A3 "initial administrator"
```

Open `http://<host>:8080`, sign in as `admin`, and you will be asked to set a new password. `-e YZAPI_INITIAL_ADMIN_PASSWORD='YourStrongPass123'` sets it explicitly.

### Docker Compose

```bash
docker compose up -d
```

Add `--profile postgres` to start PostgreSQL alongside; see [docker-compose.yml](docker-compose.yml).

### Binary

Download the package for your platform from [Releases](https://github.com/liningbest/yzapi/releases/latest), then:

```bash
YZAPI_DATA_DIR=/opt/yzapi ./yzapi
```

A systemd unit is in [deploy/systemd](deploy/systemd).

### From source

Requires Go 1.26+, Node 22+ and pnpm.

```bash
make all   # build the frontend and compile to bin/yzapi
make run   # run locally with ./data as the data directory
```

## Five steps to production

1. In **Accounts**, select a provider, enter its key, map a model name to an upstream model and test the connection.
2. In **Model Groups**, put models in the order the gateway should try them.
3. In **User Groups**, set concurrency, token quotas and access to model groups.
4. Create accounts in **Users** and assign them to groups. To allow sign-ups, enable public operation mode and self-registration in **Settings → Operation / SSO**. You can require an invite code.
5. In **Settings → Basic**, set the gateway URL users will connect to, such as `https://gateway.example.com/v1`.

For **usage-based billing**, check model prices and group billing factors before enabling prepaid balances. You can issue redemption codes and set 5-hour and 24-hour spending limits. Send a test request and compare the estimated cost with the amount charged to the test user.

In public mode, the user console hides group usage, route order and upstream details by default. Admins can opt to show providers and upstream models. Set `YZAPI_METRICS_TOKEN` separately to protect the [monitoring endpoint](docs/deploy.en.md).

## User console

Open **Models** to compare protocols and standard rates for your account. Create a personal API key, then choose **Playground** on a model card to send a test request or **Client setup** to copy your configuration.

[![Model catalog comparing input, output and cached input rates alongside capabilities for each Responses route](docs/screenshots/models-en.png)](docs/screenshots/models-en.png)

In this example, `gpt-6.3-astra` offers files and server-side video reading on separate routes. A single request can only combine capabilities from the same row. Blue labels show configured features. A ✓ marks a check that passed in the last hour. These screenshots use demo settings and a mock upstream.

<details>
<summary>Playground · Send a text file with Responses and check time to first token</summary>

Choose Chat or Responses where available. Depending on the model, you can attach an image, document, audio clip or video. The key stays in page memory and clears on refresh. Playground requests go through the gateway and may incur charges.

[![Playground showing a breakdown of protocol usage from an attached file, time to first token and total latency](docs/screenshots/playground-en.png)](docs/screenshots/playground-en.png)

</details>

<details>
<summary>Balance · Redeem credits and check charges by request</summary>

With prepaid billing enabled, review your available balance, redemptions and settled charges from the last seven days. Match a request ID with **My Logs** to check the model and final charge. Caching, long contexts and service tiers can affect the amount.

[![Balance page listing the time, model, request ID and amount for each settled charge](docs/screenshots/balance-en.png)](docs/screenshots/balance-en.png)

</details>

## Capability routing

Map one model name to multiple accounts. For example, map `gpt-6.3-astra` to both Magpie and CPA and give Magpie higher priority. Ordinary chat goes to Magpie when healthy. If Magpie has no file upload capability and the CPA mapping has verified server video support enabled, eligible MP4 uploads for this model go to CPA. Requests referencing that file stay on the original account and key.

**All ten Responses capabilities follow model catalogs by default.** A mapping automatically enables capabilities declared by every key on the account. Other capabilities follow the preset. Existing allowlists and manual choices take priority. The model catalog distinguishes automatic declarations from recent successful probes (✓). Codex Persistent still requires group permission and a persistent output limit of zero.

In **Accounts**, click the model count and select **Check and configure** on a saved Responses text mapping. Review the evidence for each key and confirm the changes you want to apply. You can also run individual probes. Checks may incur provider charges. Model groups retain their configured order.

[![One mapping with custom capabilities and one inheriting the preset](docs/screenshots/mapping-en.png)](docs/screenshots/mapping-en.png)

**Server video reading** requires an explicit upstream declaration or manual activation. Restricted staging accepts one MP4 up to 32 MiB and a non-streaming request with a single tool. Keep Files enabled for providers with full Files support. Full Files takes precedence when both options are enabled on the same mapping. See [native Responses](docs/api.en.md#gpt-63-astra-and-native-responses) and [server video setup](docs/api.en.md#server-video-reading).

## Coding tools

The setup guide in the user console renders these snippets with the admin-configured address.

**Claude Code** (`~/.claude/settings.json`)

```json
{
  "env": {
    "ANTHROPIC_BASE_URL": "https://gateway.example.com",
    "ANTHROPIC_AUTH_TOKEN": "sk-xxxx",
    "ANTHROPIC_MODEL": "claude-sonnet-4-5"
  }
}
```

**Codex** (`~/.codex/config.toml`)

Set `YZAPI_API_KEY` to your gateway key. Choose a model listed in your console. This example requires a native Responses mapping.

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

**Any OpenAI-compatible client or SDK**

```bash
curl https://gateway.example.com/v1/chat/completions \
  -H "Authorization: Bearer sk-xxxx" \
  -H "Content-Type: application/json" \
  -d '{"model":"deepseek-chat","messages":[{"role":"user","content":"Hello"}]}'
```

Model names are resolved leniently (case, vendor prefix, date suffix). `count_tokens`, CORS and `Retry-After` pass-through are supported, and forwarded responses can include `X-Upstream-Account` / `X-Upstream-Model` / `X-Upstream-Protocol`. Cross-protocol limits are documented in [docs/api.en.md](docs/api.en.md).

## Features

| Area | What you can do |
|---|---|
| Chat and tools | Stream responses, call functions, send images and map reasoning budgets across four chat protocols. Authenticate with Bearer, `x-api-key` or `x-goog-api-key`. |
| Agent images | Send multiple images, tool screenshots and temporary file references. The gateway stores uploads on disk by default, isolates access by user and API key, and streams referenced images upstream. See [Agent image uploads](docs/api.en.md#agent-image-uploads). |
| Reasoning levels | Catalogs persist across restarts until expiry. Inspect Chat, Responses, Messages and Gemini declarations separately, test fixed levels on demand and distinguish recent checks from manual OpenAI overrides. The console and Codex respect group permissions. Compare requested and forwarded levels in logs. See [Ultra and Codex Persistent](docs/api.en.md#reasoning-levels-and-codex-modes). |
| Native Responses | Configure ten capabilities per mapping, including WebSocket sessions, compaction, files, audio, video, stored responses, background tasks and Codex Persistent. Poll, cancel and resume background streams. |
| Other APIs | Serve embeddings, image generation, edits, variations and custom JSON endpoints. Track asynchronous 3D and video generation by owner and settle usage at completion. |
| Accounts and routing | Discover models, rotate keys, configure proxies and weights, and fail over in order. Unhealthy accounts cool down before a probe. Use `yz-auto` for context rules and vector similarity. |
| Access | Configure OAuth2 / OIDC SSO, TOTP MFA, read-only admins, invitation codes, key expiry and model allow-lists. |
| Quotas and billing | Limit concurrency per group or key, requests and tokens per minute, and monthly spend. Set billing factors, prepaid balances and redemption codes. |
| Pricing and reconciliation | Preview price updates from LiteLLM, EasyCLIProxyAPI, a URL or a file. Track cache reads and writes, retain per-call prices, replay the metering journal and reconcile hourly totals. |
| Monitoring and audit | Inspect account attempts and 499 disconnects, export Prometheus `/metrics`, block or audit keyword and semantic matches, and optionally archive bodies in Elasticsearch. |
| Configuration and recovery | Review snapshots, roll back changes, schedule backups and restore the database, metering journal and keys. |
| [User console](#user-console) | Compare models and prices, try the playground, copy client settings, manage keys and review usage, logs, balances, charges and announcements. |

## Providers

OpenAI, Anthropic, Google Gemini (native and OpenAI-compatible), DeepSeek, Alibaba Bailian, Tencent Cloud, Volcengine Ark (chat, plus an asynchronous-task preset for Seed3D 3D and Seedance video with activation-aware model discovery), Zhipu, Moonshot, MiniMax, StepFun, Baidu Qianfan, SiliconFlow, xAI, Groq, Mistral, Together, Fireworks, Cerebras, OpenRouter, vLLM, Ollama, LM Studio, New API, TypeSafe (Jev, via custom JSON endpoints), plus custom OpenAI-compatible, Anthropic-compatible and JSON endpoints.

DeepSeek, Kimi, Zhipu, MiniMax and Bailian each have a dedicated Anthropic-compatible account type, so Claude Code can reach them on its own protocol.

## Configuration

Process-level settings come from environment variables; runtime parameters live in the admin Settings page.

| Variable | Default | Meaning |
|---|---|---|
| `YZAPI_LISTEN` | `0.0.0.0:8080` | Listen address |
| `YZAPI_DATA_DIR` | `/opt/yzapi` | Data directory (SQLite, credential key, JWT secret, metering journal) |
| `YZAPI_DB_DRIVER` | `sqlite` | `sqlite` or `postgres` |
| `YZAPI_DB_DSN` | | PostgreSQL DSN |
| `YZAPI_DB_MAX_OPEN_CONNS` | driver default | Maximum database connections per instance; size this against the shared PostgreSQL pool |
| `YZAPI_DB_MAX_IDLE_CONNS` | driver default | Maximum idle database connections per instance |
| `YZAPI_DB_CONN_MAX_LIFETIME_SEC` | driver default | Maximum lifetime of a database connection in seconds |
| `YZAPI_DB_CONN_MAX_IDLE_TIME_SEC` | driver default | Maximum idle time of a database connection in seconds |
| `YZAPI_INITIAL_ADMIN_PASSWORD` | random | Admin password on first initialisation, never logged |
| `YZAPI_HTTP_PROXY` | | Force all upstream traffic through this proxy; otherwise standard `HTTP_PROXY` / `HTTPS_PROXY` / `NO_PROXY` apply |
| `YZAPI_TRUSTED_PROXIES` | empty | Comma-separated trusted reverse proxy IPs/CIDRs; empty trusts no proxy headers (direct peer IP is used for login rate limiting and call-log `client_ip`) |
| `YZAPI_BLOCK_PRIVATE_UPSTREAM` | `0` | Set to `1` to also block RFC1918 / loopback / CGNAT outbound targets (cloud metadata and link-local addresses are always blocked); works with explicit HTTP proxies while keeping `NO_PROXY` direct routes strictly blocked |
| `YZAPI_UPSTREAM_HTTP2` | `1` | Set to `0` to use HTTP/1.1 only toward upstreams |
| `YZAPI_JWT_SECRET` | generated | Must be shared across instances |
| `YZAPI_LOG_LEVEL` | `info` | `debug` / `info` / `warn` / `error` |
| `YZAPI_METRICS_TOKEN` | empty | When set, `/metrics` requires Bearer auth |
| `YZAPI_JOURNAL_FSYNC` | `interval` | Journal fsync about once per second; `always` fsyncs every record before returning |
| `YZAPI_SHUTDOWN_TIMEOUT` | `60` | Graceful shutdown wait in seconds |

Reset the admin password:

```bash
yzapi -reset-password admin
```

## Smart routing

1. Add an embedding account and test the connection in the vector service settings.
2. Create two text model groups for simple and complex tasks.
3. Enable smart routing and set a virtual model name such as `yz-auto`.
4. Add examples, build their vectors and preview routing decisions.
5. Use the virtual name in the client and check the selected model in the call log.

## Performance

Gateway overhead on the data plane, same-protocol Anthropic streaming against a zero-latency mock upstream, measured locally:

| Body | Direct TTFB | Via gateway | Overhead |
|---|---|---|---|
| 4 KB | 0.5 ms | 0.7 ms | 0.2 ms |
| 200 KB | 1.6 ms | 4.3 ms | 2.7 ms |
| 1 MB | 5.8 ms | 18.2 ms | 12.4 ms |

Latency varies with the deployment, payload and upstream. Throughput (128 concurrent, roughly 31k req/s non-streaming and 10k req/s streaming) is reproduced by `scripts/bench.sh`; the first-byte benchmark by `scripts/bench-bigbody.sh`. Queue wait, upstream header time and first-content time are recorded per call so you can locate where real traffic spends its time.

## Tests

```bash
go test -race ./...   # unit and integration
make smoke            # end to end against a mock upstream, 65 checks
make crud             # full admin and user API round trip, 93 checks
```

## High availability

Run several instances on a shared PostgreSQL behind a load balancer. Share `YZAPI_JWT_SECRET` and copy `data/security/credential.key` to every instance (upstream keys are encrypted with it). Concurrency counters are per instance. For consistent prepaid balance checks, use one instance or route each user to a consistent instance.

## Layout

```
cmd/yzapi           entry point
internal/gateway    data plane: auth, limits, routing, upstream, protocol conversion (convert/)
internal/api        admin REST API
internal/routing    smart routing engine
internal/compliance compliance engine
internal/pricing    price table and cost
internal/logstore   async logs, metering journal, hourly rollups
internal/essink     Elasticsearch body auditing
web/                React + Ant Design frontend
tools/mockupstream  local mock upstream
tools/loadgen       load generator
docs/               deployment guide, API contract, performance notes, release notes (*.en.md in English)
```

## Documentation

- [Deployment guide](docs/deploy.en.md): 1Panel, Docker Compose, binary + systemd, multi-instance PostgreSQL, backup and upgrade
- [API reference](docs/api.en.md): every data-plane and admin endpoint, error codes, protocol-conversion limits
- [Performance notes for coding tools](docs/coding-performance.en.md): configuration advice and how the per-call timings are defined
- [Release notes](docs/release-notes-1.0.3-1.0.4.md) (Chinese): per-version changes and upgrade notes

The Chinese originals (`docs/*.md`) are authoritative when the two differ.

## Design decisions

- **No quota reservation.** Concurrency and quota are checked at admission, tokens are counted at completion.
- **Upstream credentials.** The gateway stores encrypted keys for provider APIs and relays such as Magpie and CPA. The relay handles subscription sign-in and OAuth refresh.
- **Measure before optimising.** Every data-plane change is compared on first-byte and concurrency benchmarks.
- **Idempotent admin API.** Database unique indexes make repeated create requests safe; a committed write whose runtime reload failed returns 503 with `committed:true` and a one-click reload.

## Contributing

Issues and pull requests are welcome. Please run `go test -race ./...`, `make smoke` and `make crud` before submitting.

## License

[MIT](LICENSE)
