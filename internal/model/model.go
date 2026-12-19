// Package model defines the persistent entities of the gateway.
package model

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"errors"
	"gorm.io/gorm"
	"strings"
	"time"
)

// StringList is a JSON-encoded []string column.
type StringList []string

func (s StringList) Value() (driver.Value, error) {
	if s == nil {
		return "[]", nil
	}
	b, err := json.Marshal(s)
	return string(b), err
}

func (s *StringList) Scan(v any) error {
	switch t := v.(type) {
	case nil:
		*s = StringList{}
		return nil
	case []byte:
		return json.Unmarshal(t, s)
	case string:
		return json.Unmarshal([]byte(t), s)
	}
	return errors.New("StringList: unsupported scan type")
}

// JSON is an opaque JSON column.
type JSON json.RawMessage

func (j JSON) Value() (driver.Value, error) {
	if len(j) == 0 {
		return "null", nil
	}
	return string(j), nil
}

func (j *JSON) Scan(v any) error {
	switch t := v.(type) {
	case nil:
		*j = nil
	case []byte:
		*j = append((*j)[:0], t...)
	case string:
		*j = JSON(t)
	default:
		return errors.New("JSON: unsupported scan type")
	}
	return nil
}

func (j JSON) MarshalJSON() ([]byte, error) {
	if len(j) == 0 {
		return []byte("null"), nil
	}
	return j, nil
}

func (j *JSON) UnmarshalJSON(b []byte) error {
	*j = append((*j)[:0], b...)
	return nil
}

// Protocol types (what a model does).
const (
	TypeText      = "text"
	TypeImage     = "image"
	TypeEmbedding = "embedding"
	// TypeCustom: a non-chat JSON API (classification, ranking, structured decisions such as
	// TypeSafe Jev). The gateway forwards the JSON body to one of the account's declared
	// endpoint paths without protocol conversion.
	TypeCustom = "custom"
)

// Wire protocols (how a request is shaped).
const (
	ProtoOpenAIChat        = "openai-completions"
	ProtoOpenAIResponses   = "openai-responses"
	ProtoAnthropicMessages = "anthropic-messages"
	ProtoGemini            = "gemini-generate" // Google generateContent / streamGenerateContent

	// CostLedgerUSD is the fixed currency every stored cost is denominated in.
	CostLedgerUSD = "USD"
	// CostLedgerUnverified marks a legacy row whose currency could not be established:
	// its amounts are kept for inspection but never counted as USD anywhere.
	CostLedgerUnverified  = "unverified"
	ProtoOpenAIEmbeddings = "openai-embeddings"
	ProtoOpenAIImages     = "openai-images"
	// ProtoCustomJSON: POST /v1/<path> with a JSON body carrying "model"; the body is
	// forwarded verbatim (model rewritten) to <base_url>/<path> and the JSON reply is
	// returned as-is. Never converted to or from the chat protocols.
	ProtoCustomJSON = "custom-json"
)

const (
	RoleAdmin         = "admin"
	RoleReadOnlyAdmin = "readonly_admin"
	RoleUser          = "user"
)

const (
	HealthAvailable   = "available"
	HealthCooling     = "cooling"
	HealthUnavailable = "unavailable"
)

type User struct {
	ID                 uint       `gorm:"primaryKey" json:"id"`
	Username           string     `gorm:"size:64;uniqueIndex" json:"username"`
	Email              string     `gorm:"size:128;index" json:"email"`
	CanonicalEmail     string     `gorm:"column:canonical_email;size:128;index" json:"-"`
	PasswordHash       string     `gorm:"size:255" json:"-"`
	Role               string     `gorm:"size:20;index" json:"role"`
	GroupID            uint       `gorm:"index" json:"group_id"`
	Group              *UserGroup `json:"group,omitempty"`
	Enabled            bool       `gorm:"default:true" json:"enabled"`
	Locked             bool       `json:"locked"`
	FailedLogins       int        `json:"-"`
	MustChangePassword bool       `json:"must_change_password"`
	SessionVersion     int        `json:"-"`
	Note               string     `gorm:"size:255" json:"note"`
	ExpiresAt          *time.Time `json:"expires_at"`
	// BalanceMicros is the user's prepaid credit in ledger USD micros (used when Operation.BalanceEnabled).
	BalanceMicros        int64  `gorm:"not null;default:0" json:"balance_micros"`
	TOTPSecretEnc        string `gorm:"column:totp_secret_enc;size:255" json:"-"`
	TOTPPendingSecretEnc string `gorm:"column:totp_pending_secret_enc;size:255" json:"-"`
	TOTPEnabled          bool   `gorm:"column:totp_enabled;not null;default:false" json:"totp_enabled"`
	OAuthProvider        string `gorm:"column:oauth_provider;size:64;index" json:"oauth_provider"`
	OAuthSubject         string `gorm:"column:oauth_subject;size:128;index" json:"oauth_subject"`
	// BillingFactor overrides the group's price coefficient for this user (0 = inherit).
	BillingFactor float64 `gorm:"not null;default:0" json:"billing_factor"`
	// Monthly per-user limits on top of the group's (0 = none). MoneyQuotaMicros is in
	// the ledger currency (USD micros) of the billed amount; the API converts.
	TokenQuota       int64      `gorm:"not null;default:0" json:"token_quota"`
	MoneyQuotaMicros int64      `gorm:"not null;default:0" json:"money_quota_micros"`
	LastLoginAt      *time.Time `json:"last_login_at"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
}

type UserGroup struct {
	ID                uint   `gorm:"primaryKey" json:"id"`
	Name              string `gorm:"size:64;uniqueIndex" json:"name"`
	MaxConcurrency    int    `json:"max_concurrency"`
	KeyMaxConcurrency int    `json:"key_max_concurrency"`
	TokenQuota        int64  `json:"token_quota"`
	// Trailing-60s rate limits for the whole group (0 = unlimited). Tokens are counted
	// when a request finishes, so a burst is admitted until the window fills.
	TokensPerMinute   int64 `gorm:"not null;default:0" json:"tokens_per_minute"`
	RequestsPerMinute int   `gorm:"not null;default:0" json:"requests_per_minute"`
	// BillingFactor multiplies cost into the billed amount members are charged
	// (0.01-100; 0 on rows from before the field means 1).
	BillingFactor float64 `gorm:"not null;default:1" json:"billing_factor"`
	// MoneyQuotaMicros caps the group's billed amount per calendar month, in the ledger
	// currency (USD micros); 0 = none.
	MoneyQuotaMicros     int64 `gorm:"not null;default:0" json:"money_quota_micros"`
	AllowCodexPersistent bool  `gorm:"not null;default:false" json:"allow_codex_persistent"`
	AllowPersistent      bool  `gorm:"not null;default:false" json:"allow_persistent"`
	PersistentMaxTokens  int   `gorm:"not null;default:0" json:"persistent_max_tokens"`
	// MaxReasoningEffort caps client reasoning_effort / reasoning.effort for members of
	// this group ("" = unlimited, or low|medium|high|xhigh|max). ReasoningEffortAction
	// controls whether requests exceeding the cap are "downgrade"d (default) or "reject"ed.
	MaxReasoningEffort    string       `gorm:"size:16;not null;default:''" json:"max_reasoning_effort"`
	ReasoningEffortAction string       `gorm:"size:16;not null;default:''" json:"reasoning_effort_action"`
	IsDefault             bool         `gorm:"index" json:"is_default"`
	Enabled               bool         `gorm:"default:true" json:"enabled"`
	Note                  string       `gorm:"size:255" json:"note"`
	ModelGroups           []ModelGroup `gorm:"many2many:user_group_model_groups" json:"model_groups,omitempty"`
	CreatedAt             time.Time    `json:"created_at"`
	UpdatedAt             time.Time    `json:"updated_at"`
}

type ModelGroup struct {
	ID        uint       `gorm:"primaryKey" json:"id"`
	Name      string     `gorm:"size:64;uniqueIndex" json:"name"`
	Type      string     `gorm:"size:16;index" json:"type"`
	Models    StringList `gorm:"type:text" json:"models"`
	Note      string     `gorm:"size:255" json:"note"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
}

// Account is an upstream provider account (账号池).
type Account struct {
	ResponsesMode     string     `gorm:"size:16;not null;default:''" json:"responses_mode"`
	ResponsesFeatures StringList `gorm:"type:text" json:"responses_features"`
	ID                uint       `gorm:"primaryKey" json:"id"`
	Name              string     `gorm:"size:64;uniqueIndex:uq_accounts_name" json:"name"` // the create idempotency key
	Provider          string     `gorm:"size:32;index" json:"provider"`
	AccountType       string     `gorm:"size:32" json:"account_type"`
	Type              string     `gorm:"size:16;index" json:"type"`
	BaseURL           string     `gorm:"size:512" json:"base_url"`
	APIKeyEnc         string     `gorm:"size:1024" json:"-"`
	// APIKeysEnc stores an optional encrypted JSON []string of additional API keys for
	// round-robin pooling and per-key cooldown within one account.
	APIKeysEnc string         `gorm:"type:text" json:"-"`
	ProxyURL   string         `gorm:"size:512;not null;default:''" json:"proxy_url"`
	Protocols  StringList     `gorm:"type:text" json:"protocols"`
	Mappings   []ModelMapping `gorm:"constraint:OnDelete:CASCADE" json:"mappings"`
	TestModel  string         `gorm:"size:128" json:"test_model"`
	Priority   int            `gorm:"index" json:"priority"`
	// Weight orders accounts that share a priority: they are tried in weighted-random
	// order, so a weight of 5 next to a weight of 95 is a 5% canary. Default 1.
	Weight         int `gorm:"not null;default:1" json:"weight"`
	MaxConcurrency int `json:"max_concurrency"`
	// PassthroughModels: any model name without an explicit mapping is forwarded to this
	// account unchanged (typed by the account). Lets unknown coding clients use their
	// default model names without a mapping per name.
	PassthroughModels bool `gorm:"not null;default:false" json:"passthrough_models"`
	// Endpoints (custom accounts only): client paths under /v1 that this account serves,
	// e.g. "/systemone" for POST /v1/systemone -> <base_url>/systemone. Normalised to a
	// leading slash and no trailing slash; other account types keep this empty.
	Endpoints StringList `gorm:"type:text" json:"endpoints"`
	// AsyncEndpoints (custom accounts only): client paths under /v1 that follow the
	// asynchronous task lifecycle (POST /v1<path> creates a task, GET / DELETE
	// /v1<path>/{id}[/<sub>] query or cancel it). Disjoint from Endpoints, across all
	// accounts: a path is either synchronous or asynchronous gateway-wide.
	AsyncEndpoints StringList `gorm:"type:text" json:"async_endpoints"`
	Enabled        bool       `gorm:"default:true;index" json:"enabled"`
	Health         string     `gorm:"size:16;default:available" json:"health"`
	CooldownUntil  *time.Time `json:"cooldown_until"`
	LastError      string     `gorm:"size:512" json:"last_error"`
	Note           string     `gorm:"size:255" json:"note"`
	Extra          JSON       `gorm:"type:text" json:"extra"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
}

type ModelMapping struct {
	// Empty means auto. ["off"] disables explicit fixed efforts, independently of Codex Persistent.
	ReasoningLevels StringList `gorm:"type:text" json:"reasoning_levels,omitempty"`
	// Empty inherits the legacy account selection or preset. ["basic"] disables extras.
	ResponsesFeatures StringList `gorm:"type:text" json:"responses_features,omitempty"`
	ID                uint       `gorm:"primaryKey" json:"id"`
	AccountID         uint       `gorm:"index:idx_mapping_account_req,unique" json:"account_id"`
	RequestModel      string     `gorm:"size:128;index:idx_mapping_account_req,unique;index" json:"request_model"`
	UpstreamModel     string     `gorm:"size:128" json:"upstream_model"`
}

type APIKey struct {
	ID         uint       `gorm:"primaryKey" json:"id"`
	UserID     uint       `gorm:"index" json:"user_id"`
	User       *User      `json:"user,omitempty"`
	Name       string     `gorm:"size:64" json:"name"`
	KeyHash    string     `gorm:"size:64;uniqueIndex" json:"-"`
	Prefix     string     `gorm:"size:8" json:"prefix"`
	Suffix     string     `gorm:"size:8" json:"suffix"`
	Enabled    bool       `gorm:"default:true" json:"enabled"`
	LastUsedAt *time.Time `json:"last_used_at"`
	// Owner-set restrictions: expiry, model whitelist (empty = group's models) and
	// trailing-60s limits (0 = unlimited). All are narrower than the group's rules.
	ExpiresAt         *time.Time `json:"expires_at"`
	AllowedModels     StringList `gorm:"type:text" json:"allowed_models"`
	TokensPerMinute   int64      `gorm:"not null;default:0" json:"tokens_per_minute"`
	RequestsPerMinute int        `gorm:"not null;default:0" json:"requests_per_minute"`
	CreatedAt         time.Time  `json:"created_at"`
	UpdatedAt         time.Time  `json:"updated_at"`
}

// Usage status of a call log: how trustworthy the token counts are.
const (
	UsageConfirmed = "confirmed" // upstream reported complete usage
	UsagePartial   = "partial"   // stream interrupted; some usage seen (e.g. prompt only)
	UsageUnknown   = "unknown"   // upstream consumed the request but reported no usage
	UsageNone      = "none"      // request never reached / was never processed by an upstream
)

// CallLog records one data-plane request. RequestID is unique so journal replays are idempotent.
type CallLog struct {
	RequestedEffort  string `gorm:"size:16" json:"requested_effort,omitempty"`
	EffectiveEffort  string `gorm:"size:16" json:"effective_effort,omitempty"`
	ID               uint   `gorm:"primaryKey" json:"id"`
	RequestID        string `gorm:"size:40;uniqueIndex:uq_call_logs_request_id" json:"request_id"`
	UserID           uint   `gorm:"index" json:"user_id"`
	Username         string `gorm:"size:64" json:"username"`
	GroupID          uint   `gorm:"index" json:"group_id"`
	GroupName        string `gorm:"size:64" json:"group_name"`
	APIKeyID         uint   `gorm:"index" json:"api_key_id"`
	APIKeyName       string `gorm:"size:64" json:"api_key_name"`
	AccountID        uint   `gorm:"index" json:"account_id"`
	AccountName      string `gorm:"size:64" json:"account_name"`
	Provider         string `gorm:"size:32;index" json:"provider"`
	RequestModel     string `gorm:"size:128;index" json:"request_model"`
	UpstreamModel    string `gorm:"size:128" json:"upstream_model"`
	ModelGroup       string `gorm:"size:64" json:"model_group"`
	APIType          string `gorm:"size:16;index" json:"api_type"`
	ClientProtocol   string `gorm:"size:32" json:"client_protocol"`
	UpstreamProtocol string `gorm:"size:32" json:"upstream_protocol"`
	Stream           bool   `json:"stream"`
	PromptTokens     int64  `json:"prompt_tokens"`
	CompletionTokens int64  `json:"completion_tokens"`
	TotalTokens      int64  `json:"total_tokens"`
	CachedTokens     int64  `json:"cached_tokens"`
	CacheWriteTokens int64  `gorm:"not null;default:0" json:"cache_write_tokens"` // prompt tokens written to a prompt cache (billed at the cache-write rate)
	TokensKnown      bool   `json:"tokens_known"`
	UsageStatus      string `gorm:"size:12;index" json:"usage_status"` // confirmed | partial | unknown | none
	EstPromptTokens  int64  `json:"est_prompt_tokens"`                 // rough estimate (request bytes / 4) when usage is not confirmed
	// UsageCorrected marks a request whose request-level usage was re-derived from its
	// attempt records during an upgrade (older gateways only kept the final attempt).
	UsageCorrected bool   `gorm:"not null;default:false" json:"usage_corrected"`
	Result         string `gorm:"size:16;index" json:"result"` // success | client_error | upstream_error | blocked
	StatusCode     int    `gorm:"index" json:"status_code"`
	LatencyMs      int64  `json:"latency_ms"`
	// Timing semantics (all from request start unless noted):
	//   LatencyMs         whole request until the response to the client is complete
	//   FirstByteMs       upstream response headers received (upstream time to first byte)
	//   UpstreamLatencyMs from sending to the upstream until the relay finished; for
	//                     streams this interleaves upstream reads and client writes
	//   ClientWriteMs     time spent blocked in Write/Flush towards the client (streams);
	//                     UpstreamLatencyMs - ClientWriteMs approximates pure upstream wait
	BodyReadMs        int64  `gorm:"not null;default:0" json:"body_read_ms"`   // request body read only, excludes admission
	HeaderWaitMs      int64  `gorm:"not null;default:0" json:"header_wait_ms"` // last HTTP attempt only
	FirstEventMs      int64  `gorm:"not null;default:0" json:"first_event_ms"` // first upstream data event from request start
	FailureStage      string `gorm:"not null;default:''" json:"failure_stage"`
	UpstreamLatencyMs int64  `json:"upstream_latency_ms"`
	FirstByteMs       int64  `json:"first_byte_ms"` // upstream response headers arrived (from request start; includes queueing and earlier attempts)
	ClientWriteMs     int64  `json:"client_write_ms"`
	QueueWaitMs       int64  `gorm:"not null;default:0" json:"queue_wait_ms"`    // time spent waiting for gateway / group / key concurrency slots
	FirstContentMs    int64  `gorm:"not null;default:0" json:"first_content_ms"` // first event with generated content (text, thinking or tool call) written to the client; non-stream: body written
	// Estimated cost in the ledger currency (USD), micro-units (1e-6), summed over attempts
	// and frozen at record time; the API converts to the display currency. CostKnown is
	// false when any attempt with tokens had no price or any attempt's usage is unknown /
	// partial, so a true value means the figure is complete.
	CostMicros int64 `gorm:"not null;default:0" json:"cost_micros"`
	CostKnown  bool  `gorm:"not null;default:false" json:"cost_known"`
	// CostLedger names the currency CostMicros (and the attempts' cost_micros) are in:
	// "USD" for everything written by 1.0.13+; empty on rows written by the first 1.0.12
	// builds in their then-display currency, which the startup migration and the journal
	// replay convert exactly once.
	CostLedger string `gorm:"size:8" json:"cost_ledger,omitempty"`
	// BillMicros is the amount charged to the caller: CostMicros x BillFactor, both
	// frozen at record time (same ledger as CostMicros; meaningful when CostKnown).
	BillMicros int64   `gorm:"not null;default:0" json:"bill_micros"`
	BillFactor float64 `gorm:"not null;default:0" json:"bill_factor"`
	// PrepaidDebit marks a call billed under Operation.BalanceEnabled whose balance
	// deduction has not yet been settled. Persisted in the call_logs journal + DB row
	// so SIGKILL and transient DB write failures recover idempotently via balance_debits.
	PrepaidDebit bool `gorm:"not null;default:false;index" json:"prepaid_debit,omitempty"`
	// Cost is CostMicros in the display currency, filled by the API (not stored).
	Cost           float64   `gorm:"-" json:"cost"`
	Bill           float64   `gorm:"-" json:"bill"`            // BillMicros in the display currency, filled by the API
	CostUnverified bool      `gorm:"-" json:"cost_unverified"` // the row's currency is unverified: Cost is 0 and the amount is counted nowhere
	Error          string    `gorm:"size:1024" json:"error"`
	Attempts       JSON      `gorm:"type:text" json:"attempts"`
	RouteLabel     string    `gorm:"size:16" json:"route_label"`
	ClientIP       string    `gorm:"size:64" json:"client_ip"`
	Client         string    `gorm:"size:32;index" json:"client"` // coding client label detected from User-Agent / headers (claude-code, codex, ...)
	UserAgent      string    `gorm:"size:200" json:"user_agent"`  // raw User-Agent, truncated
	CreatedAt      time.Time `gorm:"index" json:"created_at"`
}

// UsageHourly is a pre-aggregated rollup used by dashboards.
type UsageHourly struct {
	ID           uint      `gorm:"primaryKey" json:"id"`
	Hour         time.Time `gorm:"index:idx_usage_dims,unique;index" json:"hour"`
	UserID       uint      `gorm:"index:idx_usage_dims,unique" json:"user_id"`
	GroupID      uint      `gorm:"index:idx_usage_dims,unique" json:"group_id"`
	APIKeyID     uint      `gorm:"index:idx_usage_dims,unique" json:"api_key_id"`
	AccountID    uint      `gorm:"index:idx_usage_dims,unique" json:"account_id"`
	Provider     string    `gorm:"size:32;index:idx_usage_dims,unique" json:"provider"`
	RequestModel string    `gorm:"size:128;index:idx_usage_dims,unique" json:"request_model"`
	ModelGroup   string    `gorm:"size:64;index:idx_usage_dims,unique" json:"model_group"`
	APIType      string    `gorm:"size:16;index:idx_usage_dims,unique" json:"api_type"`
	// Requests / Success / Failed / LatencyMs / UnknownUsage count requests and are booked
	// on the account that produced the final response. Tokens and Attempts are booked on
	// the account of the attempt that consumed them, so a retried request can spread its
	// tokens over several rows while still counting as one request.
	Requests         int64 `json:"requests"`
	Attempts         int64 `gorm:"not null;default:0" json:"attempts"`
	Success          int64 `json:"success"`
	Failed           int64 `json:"failed"`
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
	TotalTokens      int64 `json:"total_tokens"`
	CachedTokens     int64 `json:"cached_tokens"`
	UnknownUsage     int64 `json:"unknown_usage"` // requests whose usage is partial or unknown
	LatencyMs        int64 `json:"latency_ms"`
	CostMicros       int64 `gorm:"not null;default:0" json:"cost_micros"` // ledger currency (USD); booked like tokens: on the attempt's account
	CostUnverified   int64 `gorm:"not null;default:0" json:"cost_unverified"`
	BillMicros       int64 `gorm:"not null;default:0" json:"bill_micros"` // billed amount (cost x coefficient), same ledger and booking as CostMicros // requests whose cost currency is unverified (their amounts are excluded from CostMicros)
}

// ConfigSnapshot is a point-in-time copy of the routing configuration (accounts with
// encrypted keys, mappings, model groups, group bindings, price table) and all settings
// sections, taken automatically before every change and on demand, for one-click rollback.
type ConfigSnapshot struct {
	ID        uint      `gorm:"primaryKey" json:"id"`
	Actor     string    `gorm:"size:64" json:"actor"`
	Reason    string    `gorm:"size:255" json:"reason"`
	Data      JSON      `gorm:"type:text" json:"-"`
	CreatedAt time.Time `gorm:"index" json:"created_at"`
}

// ModelPrice is one row of the price table (per 1M tokens in Currency). Pattern
// matches a model name exactly or as a prefix before "-", ":" or "@"; Provider "" applies
// to any provider. Builtin rows are seeded and can be edited or reset.
type ModelPrice struct {
	ID              uint    `gorm:"primaryKey" json:"id"`
	Pattern         string  `gorm:"size:128;index" json:"pattern"`
	Provider        string  `gorm:"size:32;index" json:"provider"`
	InputPerM       float64 `json:"input_per_m"`
	OutputPerM      float64 `json:"output_per_m"`
	CachedInputPerM float64 `json:"cached_input_per_m"`
	CacheWritePerM  float64 `json:"cache_write_per_m"`
	// CacheWrite1hPerM is the long-TTL cache write price (Anthropic 1h / OpenAI 12h);
	// 0 falls back to CacheWritePerM (or InputPerM).
	CacheWrite1hPerM float64 `gorm:"column:cache_write_1h_per_m;not null;default:0" json:"cache_write_1h_per_m"`
	// LongContextThreshold / LongContextMultiplier apply a tiered multiplier when
	// prompt tokens exceed the threshold (e.g. 200000 tokens -> 2.0x); 0 disables.
	LongContextThreshold  int64   `gorm:"not null;default:0" json:"long_context_threshold"`
	LongOutputMultiplier  float64 `gorm:"not null;default:0" json:"long_output_multiplier"`
	LongContextMultiplier float64 `gorm:"not null;default:0" json:"long_context_multiplier"`
	// Service-tier multipliers applied when the response reports fast / ultrafast / flex.
	FastMultiplier      float64 `gorm:"not null;default:0" json:"fast_multiplier"`
	UltrafastMultiplier float64 `gorm:"not null;default:0" json:"ultrafast_multiplier"`
	FlexMultiplier      float64 `gorm:"not null;default:0" json:"flex_multiplier"`
	Currency            string  `gorm:"size:8" json:"currency"`
	Builtin             bool    `gorm:"not null;default:false" json:"builtin"`
	Enabled             bool    `gorm:"not null;default:true" json:"enabled"`
	Note                string  `gorm:"size:255" json:"note"`
	// Source names where the row's numbers came from: "" for rows an administrator typed
	// in (or the built-in table), otherwise the import source ("litellm", "easycpa",
	// or a host name). SourceDate is the source's own date when it publishes one.
	Source     string `gorm:"size:64" json:"source"`
	SourceDate string `gorm:"size:32" json:"source_date"`
	// Edited is set once an administrator changes a row by hand; imports never overwrite
	// such rows unless explicitly told to.
	Edited    bool      `gorm:"not null;default:false" json:"edited"`
	UpdatedAt time.Time `json:"updated_at"`
}

// RouteSample is a labelled example used by smart routing.
type RouteSample struct {
	ID    uint   `gorm:"primaryKey" json:"id"`
	Label string `gorm:"size:16;index;uniqueIndex:uq_route_samples_key" json:"label"` // simple | complex
	Text  string `gorm:"type:text" json:"text"`
	// TextHash is the SHA-256 of Text; (label, hash) is the create idempotency key the
	// database enforces. See AuditSample.TextHash.
	TextHash string `gorm:"size:64;uniqueIndex:uq_route_samples_key" json:"-"`
	// BuildToken: see AuditSample.BuildToken.
	BuildToken  string    `gorm:"size:32" json:"-"`
	Threshold   float64   `json:"threshold"` // 0 = use global
	Note        string    `gorm:"size:255" json:"note"`
	Vector      []byte    `gorm:"type:blob" json:"-"`
	VectorDim   int       `json:"vector_dim"`
	VectorModel string    `gorm:"size:160" json:"vector_model"` // "<account id>:<model>" the vector was built with
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

type RouteDecision struct {
	ID             uint      `gorm:"primaryKey" json:"id"`
	RequestID      string    `gorm:"size:40;index" json:"request_id"`
	Label          string    `gorm:"size:16;index" json:"label"`
	Source         string    `gorm:"size:16;index" json:"source"` // rule | context | vector | fallback | preview
	Confidence     float64   `json:"confidence"`
	SelectedModel  string    `gorm:"size:128;index" json:"selected_model"`
	ModelGroup     string    `gorm:"size:64" json:"model_group"`
	NormalizedText string    `gorm:"type:text" json:"normalized_text"`
	TopK           JSON      `gorm:"type:text" json:"top_k"`
	RequestType    string    `gorm:"size:16" json:"request_type"`
	TotalTokens    int64     `json:"total_tokens"`
	LatencyMs      int64     `json:"latency_ms"`
	Failed         bool      `json:"failed"`
	CreatedAt      time.Time `gorm:"index" json:"created_at"`
}

type PolicyGroup struct {
	ID          uint      `gorm:"primaryKey" json:"id"`
	Name        string    `gorm:"size:64;uniqueIndex" json:"name"`
	Action      string    `gorm:"size:16" json:"action"`     // block | audit
	RiskLevel   string    `gorm:"size:16" json:"risk_level"` // low | medium | high
	Enabled     bool      `gorm:"default:true" json:"enabled"`
	Description string    `gorm:"size:255" json:"description"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

type SensitiveWord struct {
	ID            uint         `gorm:"primaryKey" json:"id"`
	PolicyGroupID uint         `gorm:"index;uniqueIndex:uq_sensitive_words_key" json:"policy_group_id"`
	PolicyGroup   *PolicyGroup `json:"policy_group,omitempty"`
	Word          string       `gorm:"size:255;index;uniqueIndex:uq_sensitive_words_key" json:"word"` // (policy group, word) is the create idempotency key
	Note          string       `gorm:"size:255" json:"note"`
	Enabled       bool         `gorm:"default:true" json:"enabled"`
	CreatedAt     time.Time    `json:"created_at"`
	UpdatedAt     time.Time    `json:"updated_at"`
}

type AuditSample struct {
	ID            uint         `gorm:"primaryKey" json:"id"`
	PolicyGroupID uint         `gorm:"index;uniqueIndex:uq_audit_samples_key" json:"policy_group_id"`
	PolicyGroup   *PolicyGroup `json:"policy_group,omitempty"`
	Text          string       `gorm:"type:text" json:"text"`
	// TextHash is the SHA-256 of Text; (policy group, hash) is the create idempotency
	// key the database enforces (the text itself is too long to index). Kept in step
	// with Text by the BeforeSave hook and by every update that writes text.
	TextHash string `gorm:"size:64;uniqueIndex:uq_audit_samples_key" json:"-"`
	// BuildToken is the claim of the vector build that last started on this row; a
	// build may only write its vector while its own token is still there, so an
	// earlier build can never overwrite a later one (see Engine.BuildVectors).
	BuildToken  string    `gorm:"size:32" json:"-"`
	Note        string    `gorm:"size:255" json:"note"`
	Enabled     bool      `gorm:"default:true" json:"enabled"`
	Vector      []byte    `gorm:"type:blob" json:"-"`
	VectorDim   int       `json:"vector_dim"`
	VectorModel string    `gorm:"size:160" json:"vector_model"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

type AuditLog struct {
	ID            uint      `gorm:"primaryKey" json:"id"`
	RequestID     string    `gorm:"size:40;index" json:"request_id"`
	UserID        uint      `gorm:"index" json:"user_id"`
	Username      string    `gorm:"size:64" json:"username"`
	RequestModel  string    `gorm:"size:128" json:"request_model"`
	Protocol      string    `gorm:"size:32" json:"protocol"`
	Action        string    `gorm:"size:16;index" json:"action"`
	RiskLevel     string    `gorm:"size:16;index" json:"risk_level"`
	DetectMethod  string    `gorm:"size:16;index" json:"detect_method"` // keyword | semantic
	PolicyGroupID uint      `gorm:"index" json:"policy_group_id"`
	PolicyGroup   string    `gorm:"size:64" json:"policy_group"`
	Evidence      string    `gorm:"size:512" json:"evidence"`
	Confidence    float64   `json:"confidence"`
	StatusCode    int       `json:"status_code"`
	Hits          JSON      `gorm:"type:text" json:"hits"`
	Snippet       string    `gorm:"size:512" json:"snippet"`
	CreatedAt     time.Time `gorm:"index" json:"created_at"`
}

type Setting struct {
	Key       string    `gorm:"primaryKey;size:64" json:"key"`
	Value     string    `gorm:"type:text" json:"value"`
	UpdatedAt time.Time `json:"updated_at"`
}

func All() []any {
	return []any{
		&User{}, &UserGroup{}, &ModelGroup{}, &Account{}, &ModelMapping{}, &ModelCatalog{}, &ProbeHistory{}, &APIKey{},
		&CallLog{}, &UsageHourly{}, &RouteSample{}, &RouteDecision{},
		&PolicyGroup{}, &SensitiveWord{}, &AuditSample{}, &AuditLog{}, &Setting{}, &ModelPrice{}, &ConfigSnapshot{},
		&CustomTask{}, &RedemptionCode{}, &RedemptionUse{}, &InviteCode{}, &Announcement{}, &BalanceDebit{}, &BalanceAdjustment{},
	}
}

// BalanceDebit is an idempotent ledger row for a prepaid balance debit tied to a
// request_id. Settled == false means the debit has been durably recorded but not yet
// applied to users.balance_micros (so a restart retries and settles it exactly once).
type BalanceDebit struct {
	ID         uint      `gorm:"primaryKey" json:"id"`
	RequestID  string    `gorm:"size:40;uniqueIndex:uq_balance_debits_request_id" json:"request_id"`
	UserID     uint      `gorm:"not null;index" json:"user_id"`
	BillMicros int64     `gorm:"not null;default:0" json:"bill_micros"`
	Settled    bool      `gorm:"not null;default:false;index" json:"settled"`
	CreatedAt  time.Time `gorm:"index" json:"created_at"`
}

// RedemptionCode is a prepaid credit voucher redeemed by users to top up BalanceMicros.
type RedemptionCode struct {
	ID           uint       `gorm:"primaryKey" json:"id"`
	CodeHash     string     `gorm:"size:64;uniqueIndex" json:"-"`
	Prefix       string     `gorm:"size:12" json:"prefix"`
	AmountMicros int64      `gorm:"not null;default:0" json:"amount_micros"`
	MaxUses      int        `gorm:"not null;default:1" json:"max_uses"`
	UsedCount    int        `gorm:"not null;default:0" json:"used_count"`
	ExpiresAt    *time.Time `json:"expires_at"`
	Enabled      bool       `gorm:"not null;default:true" json:"enabled"`
	Note         string     `gorm:"size:255" json:"note"`
	CreatedBy    string     `gorm:"size:64" json:"created_by"`
	CreatedAt    time.Time  `json:"created_at"`
}

// RedemptionUse enforces one redemption per (code, user) and keeps an audit trail.
type RedemptionUse struct {
	ID           uint      `gorm:"primaryKey" json:"id"`
	CodeID       uint      `gorm:"not null;uniqueIndex:uq_redemption_code_user" json:"code_id"`
	UserID       uint      `gorm:"not null;uniqueIndex:uq_redemption_code_user;index" json:"user_id"`
	AmountMicros int64     `gorm:"not null;default:0" json:"amount_micros"`
	CreatedAt    time.Time `json:"created_at"`
}

// InviteCode gates self-service registration when Operation.RequireInviteCode is enabled.
type InviteCode struct {
	ID        uint       `gorm:"primaryKey" json:"id"`
	Code      string     `gorm:"size:64;uniqueIndex" json:"code"`
	MaxUses   int        `gorm:"not null;default:1" json:"max_uses"`
	UsedCount int        `gorm:"not null;default:0" json:"used_count"`
	ExpiresAt *time.Time `json:"expires_at"`
	Enabled   bool       `gorm:"not null;default:true" json:"enabled"`
	Note      string     `gorm:"size:255" json:"note"`
	CreatedAt time.Time  `json:"created_at"`
}

// Announcement is a notice displayed in the user console (global or scoped to one group).
type Announcement struct {
	ID        uint      `gorm:"primaryKey" json:"id"`
	Title     string    `gorm:"size:128;not null" json:"title"`
	Content   string    `gorm:"type:text;not null" json:"content"`
	Level     string    `gorm:"size:16;not null;default:info" json:"level"` // info | success | warning
	GroupID   uint      `gorm:"not null;default:0;index" json:"group_id"`   // 0 = all users
	Enabled   bool      `gorm:"not null;default:true;index" json:"enabled"`
	Pinned    bool      `gorm:"not null;default:false" json:"pinned"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Billing states of an asynchronous custom task.
const (
	TaskBillingPending    = "pending"     // waiting for a terminal answer from the upstream
	TaskBillingPendingLog = "pending_log" // terminal usage locked in the row, settlement log not yet confirmed
	TaskBillingBilled     = "billed"      // settlement log recorded (or terminal without consumption)
	TaskBillingAbandoned  = "abandoned"   // the reconciler gave up; a later client query can still settle it
)

// CustomTask binds an upstream asynchronous task created through a custom async endpoint
// to the account that created it and to the tenant that owns it. The unique key
// (user_id, endpoint, task_id) isolates tenants at the index level even when different
// upstreams behind one path hand out colliding IDs. Billing moves
// pending/abandoned -> pending_log (usage frozen in the row, BillRequestID fixed) ->
// billed (settlement CallLog recorded under BillRequestID), so a crash at any point
// neither loses nor duplicates the charge: call_logs.request_id is unique.
type CustomTask struct {
	MappingModel string `gorm:"size:128" json:"-"`
	// Keep the column introduced by the CPA video preview, after v1.0.63.
	ServerVideo   bool   `gorm:"column:cpa_video;not null;default:false" json:"-"`
	ID            uint   `gorm:"primaryKey" json:"id"`
	UserID        uint   `gorm:"not null;uniqueIndex:uq_custom_tasks_user_ep_tid;index:idx_custom_tasks_user_active,priority:1" json:"user_id"`
	Endpoint      string `gorm:"size:128;not null;uniqueIndex:uq_custom_tasks_user_ep_tid" json:"endpoint"`
	TaskID        string `gorm:"size:191;not null;index:idx_task_reference;uniqueIndex:uq_custom_tasks_user_ep_tid" json:"task_id"`
	AccountID     uint   `gorm:"not null;index" json:"account_id"`
	AccountName   string `gorm:"size:64" json:"account_name"`
	APIKeyIndex   int    `gorm:"not null;default:0" json:"-"`
	APIKeyHash    string `gorm:"size:64;not null;default:''" json:"-"`
	Provider      string `gorm:"size:32" json:"provider"`
	RequestModel  string `gorm:"size:128" json:"request_model"`
	UpstreamModel string `gorm:"size:128" json:"upstream_model"`
	GroupID       uint   `gorm:"not null" json:"group_id"`
	GroupName     string `gorm:"size:64" json:"group_name"`
	APIKeyID      uint   `gorm:"not null" json:"api_key_id"`
	APIKeyName    string `gorm:"size:64" json:"api_key_name"`
	Username      string `gorm:"size:64" json:"username"`
	// BillFactor is the caller's price coefficient frozen when the task was created.
	BillFactor float64 `gorm:"not null;default:0" json:"bill_factor"`

	BillingState         string `gorm:"size:16;not null;default:pending;index:idx_custom_tasks_reconcile,priority:1;index:idx_custom_tasks_user_active,priority:2" json:"billing_state"`
	BillRequestID        string `gorm:"size:40" json:"bill_request_id"`
	BillUsageStatus      string `gorm:"size:12" json:"bill_usage_status"` // confirmed | unknown
	CacheWriteTokens     int64  `gorm:"not null;default:0"`
	CacheWriteLongTokens int64  `gorm:"not null;default:0"`
	CompletionWindow     string `gorm:"size:12"`
	LongCache            bool   `gorm:"not null;default:false"`
	ServiceTier          string `gorm:"size:32"`
	FileMetadata         JSON   `gorm:"type:text" json:"-"`
	Native               bool   `gorm:"not null;default:false"`
	// BillSnapshot freezes the priced charge of a task settled on its creation request's
	// log (cost, bill, ledger and the priced attempts), so a settlement the reconciler
	// writes again after a lost log charges what the original did, whatever the price
	// table says by then.
	BillSnapshot     JSON       `gorm:"type:text" json:"-"`
	PromptTokens     int64      `gorm:"not null;default:0" json:"prompt_tokens"`
	CompletionTokens int64      `gorm:"not null;default:0" json:"completion_tokens"`
	CachedTokens     int64      `gorm:"not null;default:0" json:"cached_tokens"`
	Status           string     `gorm:"size:32" json:"status"`
	PollAttempts     int        `gorm:"not null;default:0" json:"poll_attempts"`
	NextPollAt       *time.Time `gorm:"index:idx_custom_tasks_reconcile,priority:2" json:"next_poll_at"`
	CreatedAt        time.Time  `gorm:"index" json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
}

// TextKey is the idempotency hash of a sample text: SHA-256 of the trimmed text, hex.
func TextKey(text string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(text)))
	return hex.EncodeToString(sum[:])
}

// BeforeSave keeps the hash in step with the text on struct-based writes.
func (a *AuditSample) BeforeSave(*gorm.DB) error { a.TextHash = TextKey(a.Text); return nil }

// BeforeSave keeps the hash in step with the text on struct-based writes.
func (r *RouteSample) BeforeSave(*gorm.DB) error { r.TextHash = TextKey(r.Text); return nil }

// NewBuildToken returns the claim token of one vector build.
func NewBuildToken() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// CanonicalEmail normalises emails for anti-abuse blacklist & uniqueness checks:
// lower-cases and strips dots and "+tag" suffixes on Gmail/Googlemail accounts.
func CanonicalEmail(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	at := strings.LastIndexByte(s, '@')
	if at <= 0 || at >= len(s)-1 {
		return s
	}
	local, domain := s[:at], s[at+1:]
	if domain == "googlemail.com" {
		domain = "gmail.com"
	}
	if domain == "gmail.com" {
		if plus := strings.IndexByte(local, '+'); plus >= 0 {
			local = local[:plus]
		}
		local = strings.ReplaceAll(local, ".", "")
	}
	return local + "@" + domain
}

// BalanceAdjustment records new non-voucher credits and manual corrections.
// A pre-existing balance cannot be reconstructed from today's balance.
type BalanceAdjustment struct {
	ID           uint  `gorm:"primaryKey"`
	UserID       uint  `gorm:"index;not null"`
	AmountMicros int64 `gorm:"not null"`
	Initial      bool
	CreatedAt    time.Time
}

// ModelCatalog is disposable runtime metadata, never an account override.
type ModelCatalog struct {
	AccountID uint      `gorm:"primaryKey;autoIncrement:false"`
	Identity  string    `gorm:"size:64;not null"`
	FetchedAt time.Time `gorm:"not null"`
	Payload   JSON      `gorm:"type:text;not null"`
}

// ProbeHistory never grants authority. Pending holds encrypted server-issued
// cleanup targets, excluded from the API and configuration snapshots.
type ProbeHistory struct {
	ID        uint      `gorm:"primaryKey" json:"id"`
	AccountID uint      `gorm:"index:idx_probe_mapping" json:"-"`
	Mapping   string    `gorm:"index:idx_probe_mapping" json:"-"`
	Identity  string    `json:"-"`
	Kind      string    `json:"kind"`
	KeyIndex  int       `json:"key_index"`
	Evidence  string    `json:"-"`
	Pending   string    `json:"-"`
	Attempts  int       `json:"attempts"`
	CreatedAt time.Time `gorm:"index" json:"created_at"`
}
