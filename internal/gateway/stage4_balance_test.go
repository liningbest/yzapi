package gateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"yzapi/internal/model"
	"yzapi/internal/pricing"
)

func TestBalanceAndWindowAndUserExpiry(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":100000,"completion_tokens":0,"total_tokens":100000}}`))
	}))
	defer up.Close()

	// GORM's callback chain is shared with the log writer. Leave it fixed
	// for the lifetime of this database and only toggle fault injection.
	var failLedgerRead atomic.Bool
	e := newE2EWithDBSetup(t, func(db *gorm.DB) {
		err := db.Callback().Query().Before("gorm:query").Register("test:fail_ledger_read", func(tx *gorm.DB) {
			if failLedgerRead.Load() && tx.Statement.Table == "call_logs" && strings.Contains(strings.Join(tx.Statement.Selects, ","), "bill_micros") {
				tx.AddError(gorm.ErrInvalidDB)
			}
		})
		if err != nil {
			t.Fatal(err)
		}
	}, chatSpec(up.URL))
	e.db.Create(&model.ModelPrice{Pattern: "m", Provider: "openai", InputPerM: 10, OutputPerM: 10, Currency: "USD", Enabled: true})
	pr, err := pricing.New(e.db, e.g.settings)
	if err != nil {
		t.Fatal(err)
	}
	e.g.SetPricer(pr)

	// Enable balance_enabled with $1.50 balance (each call costs $1.00 = 1,000,000 micros).
	var u model.User
	e.db.First(&u)
	e.db.Model(&u).Update("balance_micros", 1500000)
	op := e.g.settings.Get().Operation
	op.BalanceEnabled = true
	if err := e.g.settings.SetOperation(op); err != nil {
		t.Fatal(err)
	}

	call := func() *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`))
		r.Header.Set("Authorization", "Bearer "+e.key)
		w := httptest.NewRecorder()
		e.g.HandleChat(w, r)
		return w
	}

	// Call 1 ($1.50 -> $0.50): 200 OK
	if w := call(); w.Code != 200 {
		t.Fatalf("call 1 failed: %d %s", w.Code, w.Body.String())
	}
	// Call 2 ($0.50 -> -$0.50): 200 OK (admitted while balance > 0)
	if w := call(); w.Code != 200 {
		t.Fatalf("call 2 failed: %d %s", w.Code, w.Body.String())
	}
	// Call 3 (balance <= 0): 402 insufficient_balance
	if w := call(); w.Code != 402 || !strings.Contains(w.Body.String(), "insufficient_balance") {
		t.Fatalf("expected 402 insufficient_balance, got %d %s", w.Code, w.Body.String())
	}

	// Credit balance back in DB then notify gateway (mirrors adjustUserBalance/redeemCode),
	// verifying in-memory debits are preserved and 5h spend window cap triggers ($2.00 >= $1.50).
	e.db.Model(&u).UpdateColumn("balance_micros", gorm.Expr("balance_micros + ?", 5000000))
	e.g.CreditUserBalance(u.ID, 5000000)
	if got := e.g.UserBalanceMicros(u.ID); got != 4500000 {
		t.Fatalf("expected live balance 4500000 after +5M credit with 2M spent, got %d", got)
	}
	op.Window5hMoneyMicros = 1500000
	if err := e.g.settings.SetOperation(op); err != nil {
		t.Fatal(err)
	}
	if w := call(); w.Code != 429 || !strings.Contains(w.Body.String(), "window_5h_quota_exceeded") {
		t.Fatalf("expected 429 window_5h_quota_exceeded, got %d %s", w.Code, w.Body.String())
	}

	// Test fail-closed when balance ledger cannot be read after a DB adjustment.
	e.db.Model(&u).UpdateColumn("balance_micros", 0)
	failLedgerRead.Store(true)
	e.g.CreditUserBalance(u.ID, -5000000)
	if _, ok := e.g.LookupUserBalanceMicros(u.ID); ok {
		t.Fatalf("expected LookupUserBalanceMicros ok=false while ledger is unreadable")
	}
	if ge := e.g.balance.check(u.ID); ge == nil || ge.Status != 503 || ge.Code != "balance_unavailable" {
		t.Fatalf("expected 503 balance_unavailable while ledger is unreadable, got %v", ge)
	}
	failLedgerRead.Store(false)
	if got, ok := e.g.LookupUserBalanceMicros(u.ID); !ok || got > 0 {
		t.Fatalf("expected recovered balance <= 0 after ledger restored, got=%d ok=%v", got, ok)
	}

	// Test user expiration: set ExpiresAt in past and invalidate key cache -> 403 user_expired.
	past := time.Now().Add(-time.Minute)
	e.db.Model(&u).Update("expires_at", &past)
	e.g.InvalidateKeys()
	if w := call(); w.Code != 403 || !strings.Contains(w.Body.String(), "user_expired") {
		t.Fatalf("expected 403 user_expired, got %d %s", w.Code, w.Body.String())
	}
}

func TestHasRealSSELineIncompleteFragments(t *testing.T) {
	bad := []string{
		"",
		"\n\n",
		": keepalive\n\n",
		"event: message\n",
		"data:",
		"data:\n\n",
		`data: {"id":`,
		"data: {\"id\":\n\n",
	}
	for _, s := range bad {
		if hasRealSSELine([]byte(s)) {
			t.Fatalf("expected false for incomplete fragment %q", s)
		}
	}
	good := []string{
		"data: {\"id\":\"1\"}\n\n",
		"event: message_start\ndata: {\"type\":\"message_start\"}\n\n",
		"data: [DONE]\n\n",
		"data: {\"id\":\ndata: \"1\"}\n\n",
		`{"error":{"message":"bad"}}`,
	}
	for _, s := range good {
		if !hasRealSSELine([]byte(s)) {
			t.Fatalf("expected true for valid payload %q", s)
		}
	}
}
