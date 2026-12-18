// Package settings holds runtime-tunable configuration persisted in the settings table
// and cached in memory. Reads are lock-free via atomic pointer swap.
package settings

import (
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gorm.io/gorm"

	"yzapi/internal/crypto"
	"yzapi/internal/model"
)

type Basic struct {
	BaseURL               string `json:"base_url"`
	LogRetentionDays      int    `json:"log_retention_days"`
	NativeResponsesModels string `json:"native_responses_models"`
	ProtocolConversion    bool   `json:"protocol_conversion"`
	// ReasoningToContent: when a response is converted to OpenAI Chat format, put the
	// upstream's thinking inside the assistant content as <think>…</think> instead of
	// the non-standard reasoning_content field, for clients that only render content.
	ReasoningToContent bool   `json:"reasoning_to_content"`
	SiteName           string `json:"site_name"`
}

type Performance struct {
	ImageStorage         string `json:"image_storage"`
	ImageDiskMB          int    `json:"image_disk_mb"`
	ImageCacheMB         int    `json:"image_cache_mb"`
	ImageTTLSeconds      int    `json:"image_ttl_seconds"`
	ImageInflightMB      int    `json:"image_inflight_mb"`
	MaxConcurrency       int    `json:"max_concurrency"`
	QueueSize            int    `json:"queue_size"`
	QueueTimeoutSec      int    `json:"queue_timeout_sec"`
	RequestTimeoutSec    int    `json:"request_timeout_sec"`
	StreamIdleTimeout    int    `json:"stream_idle_timeout_sec"`
	NativeBodyKB         int    `json:"native_body_kb"`
	MaxBodyKB            int    `json:"max_body_kb"`
	CooldownSec          int    `json:"cooldown_sec"`
	MaxRetries           int    `json:"max_retries"`
	UpstreamConnTimeout  int    `json:"upstream_connect_timeout_sec"`
	MaxBodyMemoryMB      int    `json:"max_body_memory_mb"`     // total bytes of request bodies held in memory; 0 = auto (cgroup/RAM/GOMEMLIMIT)
	VectorMaxConcurrency int    `json:"vector_max_concurrency"` // concurrent embedding calls
	VectorTimeoutSec     int    `json:"vector_timeout_sec"`     // per embedding call
	// MaxInflightAsyncTasksPerUser caps a user's unsettled asynchronous custom tasks
	// (billing state pending); 0 means the default of 20.
	MaxInflightAsyncTasksPerUser int `json:"max_inflight_async_tasks_per_user"`
	// SSEKeepaliveSec sends periodic SSE comment heartbeats (": keepalive\n\n") while
	// an upstream stream is silent so reverse proxies do not drop long-thinking calls; 0 disables.
	SSEKeepaliveSec int `json:"sse_keepalive_sec"`
	// Opt in only behind proxies known to support informational responses.
	PreHeaderKeepalive bool `json:"pre_header_keepalive"`
	// DisableUpstreamRetry stops failover retries across accounts when true (global switch).
	DisableUpstreamRetry bool `json:"disable_upstream_retry"`
	// RetryBackoffMs is the base wait before retrying another upstream account (0 = immediate).
	RetryBackoffMs int `json:"retry_backoff_ms"`
	// UpstreamGzipHosts is a comma-separated list of host patterns (e.g. "api.openai.com,*.example.com"
	// or "*") for which large JSON request bodies are gzip-compressed before sending upstream.
	UpstreamGzipHosts string `json:"upstream_gzip_hosts"`
	// UpstreamGzipMinKB sets the minimum request body size in KiB before gzip compression applies (0 = 16 KiB).
	UpstreamGzipMinKB int `json:"upstream_gzip_min_kb"`
}

type Vector struct {
	AccountID uint   `json:"account_id"`
	Model     string `json:"model"`
}

type SmartRoute struct {
	Enabled        bool    `json:"enabled"`
	VirtualModel   string  `json:"virtual_model"`
	SimpleGroupID  uint    `json:"simple_group_id"`
	ComplexGroupID uint    `json:"complex_group_id"`
	Threshold      float64 `json:"threshold"`
	ConfidenceGap  float64 `json:"confidence_gap"`
	TopK           int     `json:"top_k"`
	RuleMaxChars   int     `json:"rule_max_chars"`  // texts shorter than this are "simple" by rule when no sample matches
	ContextComplex int     `json:"context_complex"` // messages count above which requests are "complex" by context
}

type Compliance struct {
	Enabled           bool    `json:"enabled"`
	SemanticThreshold float64 `json:"semantic_threshold"`
	CheckSystemPrompt bool    `json:"check_system_prompt"`
	// OnFailure decides what happens when the semantic check cannot run (vector service
	// down / timeout): "allow" forwards with keyword-only screening and records a degraded
	// audit entry; "block" rejects the request with 503.
	OnFailure string `json:"on_failure"`
}

type Elasticsearch struct {
	Enabled       bool   `json:"enabled"`
	URL           string `json:"url"`
	AuthType      string `json:"auth_type"` // apikey | basic
	APIKey        string `json:"api_key"`
	Username      string `json:"username"`
	Password      string `json:"password"`
	IndexPrefix   string `json:"index_prefix"`
	RequestKB     int    `json:"request_kb"`
	ResponseKB    int    `json:"response_kb"`
	RetentionDays int    `json:"retention_days"`
}

// Pricing controls how token usage is turned into money in reports.
type Pricing struct {
	Currency string  `json:"currency"`   // display currency for reported costs: CNY | USD (the ledger itself is always USD)
	USDToCNY float64 `json:"usd_to_cny"` // rate used to convert CNY price rows into the ledger and the ledger into a CNY display
}

// Backup is the automatic local backup policy (Settings → Backup & restore).
type Backup struct {
	Enabled   bool `json:"enabled"`
	HourLocal int  `json:"hour_local"` // 0-23, server local time
	KeepCount int  `json:"keep_count"` // newest archives kept; 0 = keep all
}

// Operation controls external-facing / public mode, prepaid balances, short-window
// caps, self-registration, and generic OAuth2 / OIDC SSO (all zero-cost when off).
type Operation struct {
	ShowUpstreamInfo     bool   `json:"show_upstream_info"` // public mode opt-in, never include account names
	PublicMode           bool   `json:"public_mode"`
	AllowRegistration    bool   `json:"allow_registration"`
	RequireInviteCode    bool   `json:"require_invite_code"`
	DefaultGroupID       uint   `json:"default_group_id"`
	InitialBalanceMicros int64  `json:"initial_balance_micros"`
	BalanceEnabled       bool   `json:"balance_enabled"`
	EmailBlacklist       string `json:"email_blacklist"`
	Window5hMoneyMicros  int64  `json:"window_5h_money_micros"`
	Window24hMoneyMicros int64  `json:"window_24h_money_micros"`
	OAuthEnabled         bool   `json:"oauth_enabled"`
	OAuthProviderName    string `json:"oauth_provider_name"`
	OAuthClientID        string `json:"oauth_client_id"`
	OAuthClientSecret    string `json:"oauth_client_secret"`
	OAuthAuthURL         string `json:"oauth_auth_url"`
	OAuthTokenURL        string `json:"oauth_token_url"`
	OAuthUserInfoURL     string `json:"oauth_userinfo_url"`
	OAuthScopes          string `json:"oauth_scopes"`
	OAuthRedirectURL     string `json:"oauth_redirect_url"`
}

func (o Operation) HideUpstream() bool { return o.PublicMode && !o.ShowUpstreamInfo }

type All struct {
	Backup        Backup        `json:"backup"`
	Pricing       Pricing       `json:"pricing"`
	Basic         Basic         `json:"basic"`
	Performance   Performance   `json:"performance"`
	Vector        Vector        `json:"vector"`
	SmartRoute    SmartRoute    `json:"smart_route"`
	Compliance    Compliance    `json:"compliance"`
	Elasticsearch Elasticsearch `json:"elasticsearch"`
	Operation     Operation     `json:"operation"`
}

func Defaults() All {
	return All{
		Backup: Backup{Enabled: false, HourLocal: 3, KeepCount: 7},
		Basic: Basic{
			BaseURL:               "http://127.0.0.1:8080/v1",
			LogRetentionDays:      30,
			ProtocolConversion:    true,
			NativeResponsesModels: "gpt-6.3-astra",
			SiteName:              "YZ AI Gateway",
		},
		Performance: Performance{
			ImageStorage: "disk", ImageDiskMB: 2048, ImageCacheMB: 32, ImageTTLSeconds: 3600,
			MaxConcurrency:       512,
			QueueSize:            1024,
			QueueTimeoutSec:      30,
			RequestTimeoutSec:    300,
			StreamIdleTimeout:    120,
			MaxBodyKB:            20480,
			CooldownSec:          60,
			MaxRetries:           3,
			UpstreamConnTimeout:  10,
			MaxBodyMemoryMB:      0,
			VectorMaxConcurrency: 16,
			VectorTimeoutSec:     10,

			MaxInflightAsyncTasksPerUser: 20,
			SSEKeepaliveSec:              15,
			UpstreamGzipMinKB:            16,
		},
		SmartRoute: SmartRoute{
			VirtualModel:   "yz-auto",
			Threshold:      0.72,
			ConfidenceGap:  0.0,
			TopK:           5,
			RuleMaxChars:   0,
			ContextComplex: 0,
		},
		Compliance: Compliance{
			Enabled:           false,
			SemanticThreshold: 0.85,
			OnFailure:         "allow",
		},
		Pricing: Pricing{Currency: "CNY", USDToCNY: 7.2},
		Elasticsearch: Elasticsearch{
			AuthType:      "apikey",
			IndexPrefix:   "yzapi",
			RequestKB:     64,
			ResponseKB:    64,
			RetentionDays: 30,
		},
	}
}

type Store struct {
	db      *gorm.DB
	cipher  *crypto.Cipher
	cur     atomic.Pointer[All]
	onApply []func(All)
	saveMu  sync.Mutex // one save -> reload -> apply sequence at a time
}

func New(db *gorm.DB) (*Store, error) {
	s := &Store{db: db}
	if err := s.Reload(); err != nil {
		return nil, err
	}
	return s, nil
}

// EncryptElasticsearchJSON encrypts any plaintext api_key / password inside a serialized
// Elasticsearch settings JSON blob. Already-encrypted ("enc:") fields are kept untouched.
func EncryptElasticsearchJSON(raw string, c *crypto.Cipher) (string, bool, error) {
	if c == nil || strings.TrimSpace(raw) == "" {
		return raw, false, nil
	}
	var es Elasticsearch
	if err := json.Unmarshal([]byte(raw), &es); err != nil {
		return raw, false, nil
	}
	changed := false
	if es.APIKey != "" && !strings.HasPrefix(es.APIKey, "enc:") {
		enc, err := c.Encrypt(es.APIKey)
		if err != nil {
			return "", false, err
		}
		es.APIKey = enc
		changed = true
	}
	if es.Password != "" && !strings.HasPrefix(es.Password, "enc:") {
		enc, err := c.Encrypt(es.Password)
		if err != nil {
			return "", false, err
		}
		es.Password = enc
		changed = true
	}
	if !changed {
		return raw, false, nil
	}
	b, err := json.Marshal(es)
	if err != nil {
		return "", false, err
	}
	return string(b), true, nil
}

// SetCipher configures transparent encryption at rest for secret settings fields
// (Elasticsearch API key / password), migrates any legacy plaintext row in place, and
// reloads so encrypted values are decrypted into the in-memory copy.
func (s *Store) SetCipher(c *crypto.Cipher) error {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	s.cipher = c
	if c != nil {
		var row model.Setting
		if err := s.db.Where("key = ?", "elasticsearch").First(&row).Error; err == nil {
			encVal, changed, merr := EncryptElasticsearchJSON(row.Value, c)
			if merr != nil {
				return merr
			}
			if changed {
				if err := s.db.Model(&model.Setting{}).Where("key = ?", "elasticsearch").
					Updates(map[string]any{"value": encVal, "updated_at": time.Now()}).Error; err != nil {
					return err
				}
			}
		}
	}
	return s.Reload()
}

// OnApply registers a callback invoked after settings change.
func (s *Store) OnApply(fn func(All)) { s.onApply = append(s.onApply, fn) }

func (s *Store) Get() All { return *s.cur.Load() }

func (s *Store) Reload() error {
	all := Defaults()
	var rows []model.Setting
	if err := s.db.Find(&rows).Error; err != nil {
		return err
	}
	for _, r := range rows {
		switch r.Key {
		case "basic":
			_ = json.Unmarshal([]byte(r.Value), &all.Basic)
		case "performance":
			_ = json.Unmarshal([]byte(r.Value), &all.Performance)
		case "vector":
			_ = json.Unmarshal([]byte(r.Value), &all.Vector)
		case "smart_route":
			_ = json.Unmarshal([]byte(r.Value), &all.SmartRoute)
		case "compliance":
			_ = json.Unmarshal([]byte(r.Value), &all.Compliance)
		case "elasticsearch":
			_ = json.Unmarshal([]byte(r.Value), &all.Elasticsearch)
			if s.cipher != nil {
				if all.Elasticsearch.APIKey != "" {
					if plain, err := s.cipher.Decrypt(all.Elasticsearch.APIKey); err == nil {
						all.Elasticsearch.APIKey = plain
					} else {
						slog.Warn("decrypting elasticsearch api_key failed", "err", err)
						all.Elasticsearch.APIKey = ""
					}
				}
				if all.Elasticsearch.Password != "" {
					if plain, err := s.cipher.Decrypt(all.Elasticsearch.Password); err == nil {
						all.Elasticsearch.Password = plain
					} else {
						slog.Warn("decrypting elasticsearch password failed", "err", err)
						all.Elasticsearch.Password = ""
					}
				}
			}
		case "backup":
			_ = json.Unmarshal([]byte(r.Value), &all.Backup)
		case "pricing":
			_ = json.Unmarshal([]byte(r.Value), &all.Pricing)
		case "operation":
			_ = json.Unmarshal([]byte(r.Value), &all.Operation)
			if s.cipher != nil && all.Operation.OAuthClientSecret != "" {
				if plain, err := s.cipher.Decrypt(all.Operation.OAuthClientSecret); err == nil {
					all.Operation.OAuthClientSecret = plain
				} else {
					slog.Warn("decrypting operation oauth_client_secret failed", "err", err)
					all.Operation.OAuthClientSecret = ""
				}
			}
		}
	}
	s.cur.Store(&all)
	return nil
}

func (s *Store) save(key string, v any) error {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	if err := SaveIn(s.db, key, v); err != nil {
		return err
	}
	return s.applyLocked()
}

// SaveIn persists one settings section through db, which may be a transaction, so a
// caller can commit a settings change atomically with its own rows. It does not touch
// the in-memory settings; use WithTx for that.
func SaveIn(db *gorm.DB, key string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return db.Save(&model.Setting{Key: key, Value: string(b), UpdatedAt: time.Now()}).Error
}

// WithTx runs fn in a database transaction while holding the settings write lock, so no
// concurrent settings save can interleave with it. fn receives the current settings and
// may persist changes with SaveIn(tx, ...). After a successful commit the in-memory
// settings are reloaded and OnApply callbacks fire; on error nothing is applied.
func (s *Store) WithTx(fn func(tx *gorm.DB, cur All) error) error {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	cur := s.Get()
	if err := s.db.Transaction(func(tx *gorm.DB) error { return fn(tx, cur) }); err != nil {
		return err
	}
	return s.applyLocked()
}

func (s *Store) applyLocked() error {
	if err := s.Reload(); err != nil {
		return err
	}
	cur := s.Get()
	for _, fn := range s.onApply {
		fn(cur)
	}
	return nil
}

func (s *Store) SetBasic(v Basic) error             { return s.save("basic", v) }
func (s *Store) SetPerformance(v Performance) error { return s.save("performance", v) }
func (s *Store) SetVector(v Vector) error           { return s.save("vector", v) }
func (s *Store) SetSmartRoute(v SmartRoute) error   { return s.save("smart_route", v) }
func (s *Store) SetCompliance(v Compliance) error   { return s.save("compliance", v) }
func (s *Store) SetElasticsearch(v Elasticsearch) error {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	stored := v
	if s.cipher != nil {
		if stored.APIKey != "" {
			enc, err := s.cipher.Encrypt(stored.APIKey)
			if err != nil {
				return err
			}
			stored.APIKey = enc
		}
		if stored.Password != "" {
			enc, err := s.cipher.Encrypt(stored.Password)
			if err != nil {
				return err
			}
			stored.Password = enc
		}
	}
	if err := SaveIn(s.db, "elasticsearch", stored); err != nil {
		return err
	}
	return s.applyLocked()
}
func (s *Store) SetPricing(v Pricing) error { return s.save("pricing", v) }
func (s *Store) SetBackup(v Backup) error   { return s.save("backup", v) }
func (s *Store) SetOperation(v Operation) error {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	stored := v
	if s.cipher != nil && stored.OAuthClientSecret != "" {
		enc, err := s.cipher.Encrypt(stored.OAuthClientSecret)
		if err != nil {
			return err
		}
		stored.OAuthClientSecret = enc
	}
	if err := SaveIn(s.db, "operation", stored); err != nil {
		return err
	}
	return s.applyLocked()
}
