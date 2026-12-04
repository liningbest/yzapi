package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"yzapi/internal/crypto"
	"yzapi/internal/model"
)

const arkPath = "/contents/generations/tasks"

// fakeTaskAPI is a stateful Ark-style task upstream: POST <arkPath> creates cgt-N, GET
// <arkPath>/{id} answers whatever the test set for that id (404 when unset), DELETE
// answers 200, and any other route is handled by extra (404 when nil).
type fakeTaskAPI struct {
	srv *httptest.Server

	mu       sync.Mutex
	seq      int
	answers  map[string]string
	calls    []string // "METHOD path"
	bodies   []map[string]any
	headers  []http.Header
	createFn func(w http.ResponseWriter, n int) // overrides the default creation answer
	extra    func(w http.ResponseWriter, r *http.Request) bool
}

func newFakeTaskAPI() *fakeTaskAPI {
	f := &fakeTaskAPI{answers: map[string]string{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		f.mu.Lock()
		f.calls = append(f.calls, r.Method+" "+r.URL.Path)
		f.bodies = append(f.bodies, m)
		f.headers = append(f.headers, r.Header.Clone())
		f.mu.Unlock()
		if f.extra != nil && f.extra(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == arkPath:
			f.mu.Lock()
			f.seq++
			n := f.seq
			fn := f.createFn
			f.mu.Unlock()
			if fn != nil {
				fn(w, n)
				return
			}
			_, _ = fmt.Fprintf(w, `{"id":"cgt-%d"}`, n)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, arkPath+"/"):
			f.mu.Lock()
			a, ok := f.answers[strings.TrimPrefix(r.URL.Path, arkPath+"/")]
			f.mu.Unlock()
			if !ok {
				w.WriteHeader(404)
				_, _ = io.WriteString(w, `{"error":{"code":"NotFound","message":"task not found"}}`)
				return
			}
			_, _ = io.WriteString(w, a)
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, arkPath+"/"):
			_, _ = io.WriteString(w, `{}`)
		default:
			w.WriteHeader(404)
			_, _ = io.WriteString(w, `{"error":{"message":"no route"}}`)
		}
	}))
	return f
}

func (f *fakeTaskAPI) set(id, answer string) {
	f.mu.Lock()
	f.answers[id] = answer
	f.mu.Unlock()
}

func (f *fakeTaskAPI) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeTaskAPI) callList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func arkSpec(url string) acctSpec {
	return acctSpec{URL: url, Provider: "volcengine-tasks", Type: model.TypeCustom, Protocols: []string{model.ProtoCustomJSON},
		Mappings: map[string]string{"seed3d": "doubao-seed3d-up"}, Async: []string{arkPath}}
}

func (e *e2e) do(method, path, key, body, contentType string) *httptest.ResponseRecorder {
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	r := httptest.NewRequest(method, path, rd)
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	if body != "" {
		if contentType == "" {
			contentType = "application/json"
		}
		r.Header.Set("Content-Type", contentType)
	}
	w := httptest.NewRecorder()
	e.g.HandleCustom(w, r)
	return w
}

func (e *e2e) create(t *testing.T) string {
	t.Helper()
	w := e.do(http.MethodPost, "/v1"+arkPath, e.key, `{"model":"seed3d","content":[{"type":"image_url","image_url":{"url":"https://x/y.png"}}]}`, "")
	if w.Code != 200 {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	var r struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &r)
	if r.ID == "" {
		t.Fatalf("create answer without id: %s", w.Body.String())
	}
	return r.ID
}

func (e *e2e) task(t *testing.T, taskID string) model.CustomTask {
	t.Helper()
	var ct model.CustomTask
	if err := e.db.Where("task_id = ?", taskID).First(&ct).Error; err != nil {
		t.Fatalf("task %s: %v", taskID, err)
	}
	return ct
}

// waitLogs waits until exactly n call logs are committed and returns them in id order.
func (e *e2e) waitLogs(t *testing.T, n int) []model.CallLog {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var ls []model.CallLog
	for time.Now().Before(deadline) {
		ls = nil
		e.db.Order("id").Find(&ls)
		if len(ls) >= n {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(ls) != n {
		t.Fatalf("call logs %d, want %d", len(ls), n)
	}
	return ls
}

func settlementLogs(ls []model.CallLog) []model.CallLog {
	var out []model.CallLog
	for _, l := range ls {
		if strings.HasPrefix(l.RequestID, "task-") {
			out = append(out, l)
		}
	}
	return out
}

func (e *e2e) addUser(t *testing.T, name string) string {
	t.Helper()
	var grp model.UserGroup
	e.db.Where("is_default = ?", true).First(&grp)
	u := model.User{Username: name, Role: "user", GroupID: grp.ID, Enabled: true}
	e.db.Create(&u)
	key, hash, _ := crypto.GenerateAPIKey()
	e.db.Create(&model.APIKey{UserID: u.ID, Name: name + "-k", KeyHash: hash, Enabled: true})
	e.g.InvalidateKeys()
	return key
}

const succeeded30k = `{"id":"%s","model":"doubao-seed3d-up","status":"succeeded","content":{"file_url":"https://x/a.glb"},"usage":{"completion_tokens":30000,"total_tokens":30000}}`

// Ark lifecycle: creation is bound and books no usage; running answers do not settle;
// the first terminal answer charges 30,000 tokens once (settlement log task-<id>);
// later queries and DELETE are relayed without another charge.
func TestAsyncTaskLifecycle(t *testing.T) {
	up := newFakeTaskAPI()
	defer up.srv.Close()
	e := newE2EAccounts(t, arkSpec(up.srv.URL))

	id := e.create(t)
	if id != "cgt-1" {
		t.Fatalf("id %q", id)
	}
	if up.bodies[0]["model"] != "doubao-seed3d-up" || up.headers[0].Get("Authorization") != "Bearer upstream-secret" {
		t.Fatalf("creation not rewritten/authenticated: %v %v", up.bodies[0], up.headers[0])
	}
	task := e.task(t, id)
	if task.BillingState != model.TaskBillingPending || task.AccountName != "acc0" || task.RequestModel != "seed3d" ||
		task.UpstreamModel != "doubao-seed3d-up" || task.Endpoint != arkPath || task.NextPollAt == nil {
		t.Fatalf("binding %+v", task)
	}
	ls := e.waitLogs(t, 1)
	if ls[0].UsageStatus != model.UsageNone || ls[0].TotalTokens != 0 || ls[0].Result != "success" {
		t.Fatalf("creation log %+v", ls[0])
	}

	up.set(id, `{"id":"cgt-1","status":"running"}`)
	w := e.do(http.MethodGet, "/v1"+arkPath+"/"+id, e.key, "", "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "running") || w.Header().Get("X-Upstream-Account") != "acc0" {
		t.Fatalf("running: %d %s %v", w.Code, w.Body.String(), w.Header())
	}
	if task = e.task(t, id); task.BillingState != model.TaskBillingPending || task.Status != "running" {
		t.Fatalf("running must not settle: %+v", task)
	}

	up.set(id, fmt.Sprintf(succeeded30k, id))
	for i := 0; i < 2; i++ {
		if w := e.do(http.MethodGet, "/v1"+arkPath+"/"+id, e.key, "", ""); w.Code != 200 || !strings.Contains(w.Body.String(), "a.glb") {
			t.Fatalf("succeeded: %d %s", w.Code, w.Body.String())
		}
	}
	if w := e.do(http.MethodDelete, "/v1"+arkPath+"/"+id, e.key, "", ""); w.Code != 200 || w.Header().Get("X-Upstream-Protocol") != model.ProtoCustomJSON {
		t.Fatalf("delete: %d %v", w.Code, w.Header())
	}
	// creation + running + 2 succeeded + delete + 1 settlement
	ls = e.waitLogs(t, 6)
	settle := settlementLogs(ls)
	if len(settle) != 1 {
		t.Fatalf("settlement logs %d", len(settle))
	}
	s := settle[0]
	if s.RequestID != fmt.Sprintf("task-%d", task.ID) || s.CompletionTokens != 30000 || s.TotalTokens != 30000 ||
		s.UsageStatus != model.UsageConfirmed || s.Result != "success" || s.StatusCode != 200 || s.AccountName != "acc0" ||
		s.UpstreamModel != "doubao-seed3d-up" || s.RequestModel != "seed3d" || s.APIType != model.TypeCustom {
		t.Fatalf("settlement %+v", s)
	}
	var total int64
	for _, l := range ls {
		total += l.TotalTokens
	}
	if total != 30000 {
		t.Fatalf("tokens over all logs %d, want 30000", total)
	}
	if task = e.task(t, id); task.BillingState != model.TaskBillingBilled || task.CompletionTokens != 30000 {
		t.Fatalf("task after settlement %+v", task)
	}
	calls := up.callList()
	if calls[len(calls)-1] != "DELETE "+arkPath+"/cgt-1" {
		t.Fatalf("calls %v", calls)
	}
}

// Ten concurrent terminal queries charge exactly once.
func TestAsyncConcurrentPollsSettleOnce(t *testing.T) {
	up := newFakeTaskAPI()
	defer up.srv.Close()
	e := newE2EAccounts(t, arkSpec(up.srv.URL))
	id := e.create(t)
	up.set(id, fmt.Sprintf(succeeded30k, id))
	var wg sync.WaitGroup
	codes := make([]int, 10)
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i] = e.do(http.MethodGet, "/v1"+arkPath+"/"+id, e.key, "", "").Code
		}(i)
	}
	wg.Wait()
	for _, c := range codes {
		if c != 200 {
			t.Fatalf("codes %v", codes)
		}
	}
	ls := e.waitLogs(t, 12)
	if s := settlementLogs(ls); len(s) != 1 || s[0].TotalTokens != 30000 {
		t.Fatalf("settlements %+v", s)
	}
}

// A terminal success without usage (duration-priced video APIs) settles as unknown and
// frees the in-flight slot; a cumulative usage on a running task does not settle.
func TestAsyncTerminalWithoutUsageAndRunningUsage(t *testing.T) {
	up := newFakeTaskAPI()
	defer up.srv.Close()
	e := newE2EAccounts(t, arkSpec(up.srv.URL))
	a, b := e.create(t), e.create(t)

	up.set(a, `{"id":"`+a+`","status":"succeeded"}`)
	e.do(http.MethodGet, "/v1"+arkPath+"/"+a, e.key, "", "")
	if ta := e.task(t, a); ta.BillingState != model.TaskBillingBilled || ta.BillUsageStatus != model.UsageUnknown {
		t.Fatalf("no-usage terminal %+v", ta)
	}

	up.set(b, `{"id":"`+b+`","status":"running","usage":{"total_tokens":500}}`)
	e.do(http.MethodGet, "/v1"+arkPath+"/"+b, e.key, "", "")
	if tb := e.task(t, b); tb.BillingState != model.TaskBillingPending {
		t.Fatalf("running usage locked the charge: %+v", tb)
	}
	up.set(b, `{"id":"`+b+`","status":"succeeded","usage":{"total_tokens":30000}}`)
	e.do(http.MethodGet, "/v1"+arkPath+"/"+b, e.key, "", "")

	ls := e.waitLogs(t, 7) // 2 creations + 3 queries + 2 settlements
	var unknown, confirmed int
	for _, s := range settlementLogs(ls) {
		switch {
		case s.UsageStatus == model.UsageUnknown && s.TotalTokens == 0:
			unknown++
		case s.UsageStatus == model.UsageConfirmed && s.CompletionTokens == 30000:
			confirmed++
		default:
			t.Fatalf("unexpected settlement %+v", s)
		}
	}
	if unknown != 1 || confirmed != 1 {
		t.Fatalf("unknown=%d confirmed=%d", unknown, confirmed)
	}
}

// A failure without usage settles with no settlement log.
func TestAsyncFailedWithoutUsage(t *testing.T) {
	up := newFakeTaskAPI()
	defer up.srv.Close()
	e := newE2EAccounts(t, arkSpec(up.srv.URL))
	id := e.create(t)
	up.set(id, `{"id":"`+id+`","status":"failed","error":{"message":"bad image"}}`)
	e.do(http.MethodGet, "/v1"+arkPath+"/"+id, e.key, "", "")
	if tk := e.task(t, id); tk.BillingState != model.TaskBillingBilled || tk.Status != "failed" {
		t.Fatalf("failed task %+v", tk)
	}
	if s := settlementLogs(e.waitLogs(t, 2)); len(s) != 0 {
		t.Fatalf("settlement for a failed task: %+v", s)
	}
}

// Crash recovery: a task left in pending_log gets exactly one settlement log from the
// reconciler; when the log already exists only the state is finished and the in-memory
// quota is not charged again.
func TestAsyncPendingLogRecovery(t *testing.T) {
	up := newFakeTaskAPI()
	defer up.srv.Close()
	e := newE2EAccounts(t, arkSpec(up.srv.URL))
	a, b := e.create(t), e.create(t)
	e.waitLogs(t, 2)
	ta, tb := e.task(t, a), e.task(t, b)
	old := time.Now().Add(-time.Minute)
	for _, tk := range []model.CustomTask{ta, tb} {
		e.db.Model(&model.CustomTask{}).Where("id = ?", tk.ID).Updates(map[string]any{
			"billing_state": model.TaskBillingPendingLog, "bill_request_id": fmt.Sprintf("task-%d", tk.ID),
			"bill_usage_status": model.UsageConfirmed, "completion_tokens": 1000, "updated_at": old})
	}
	// b's log was written before the crash.
	e.db.Create(&model.CallLog{RequestID: fmt.Sprintf("task-%d", tb.ID), CompletionTokens: 1000, TotalTokens: 1000, CreatedAt: time.Now()})
	before := e.g.GroupUsage(ta.GroupID)

	e.g.ReconcileTasksOnce(context.Background())
	ls := e.waitLogs(t, 4)
	if s := settlementLogs(ls); len(s) != 2 {
		t.Fatalf("settlements %d", len(s))
	}
	for _, id := range []string{a, b} {
		if tk := e.task(t, id); tk.BillingState != model.TaskBillingBilled {
			t.Fatalf("%s not billed: %+v", id, tk)
		}
	}
	if got := e.g.GroupUsage(ta.GroupID) - before; got != 1000 {
		t.Fatalf("quota charged %d, want 1000 (only the missing log)", got)
	}
	// A second round changes nothing.
	e.g.ReconcileTasksOnce(context.Background())
	time.Sleep(100 * time.Millisecond)
	e.waitLogs(t, 4)
}

// The reconciler settles a task no client polled, abandons one the upstream no longer
// knows (404) and one older than 72h; a later client query still settles an abandoned
// task. Only one of two concurrent rounds queries the upstream.
func TestAsyncReconcilerSettlesAndAbandons(t *testing.T) {
	up := newFakeTaskAPI()
	defer up.srv.Close()
	e := newE2EAccounts(t, arkSpec(up.srv.URL))
	done, gone, old := e.create(t), e.create(t), e.create(t)
	up.set(done, fmt.Sprintf(succeeded30k, done))
	up.set(old, fmt.Sprintf(succeeded30k, old))
	past := time.Now().Add(-time.Second)
	e.db.Model(&model.CustomTask{}).Where("1 = 1").Update("next_poll_at", past)
	e.db.Model(&model.CustomTask{}).Where("task_id = ?", old).Update("created_at", time.Now().Add(-73*time.Hour))
	callsBefore := up.count()

	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); e.g.ReconcileTasksOnce(context.Background()) }()
	}
	wg.Wait()
	if n := up.count() - callsBefore; n != 2 {
		t.Fatalf("upstream queries %d, want 2 (done + gone; old is abandoned without a call)", n)
	}
	if tk := e.task(t, done); tk.BillingState != model.TaskBillingBilled || tk.PollAttempts != 1 {
		t.Fatalf("done %+v", tk)
	}
	for _, id := range []string{gone, old} {
		if tk := e.task(t, id); tk.BillingState != model.TaskBillingAbandoned || tk.NextPollAt != nil {
			t.Fatalf("%s %+v", id, tk)
		}
	}
	// The client fetches the old task's result later: it is still charged.
	if w := e.do(http.MethodGet, "/v1"+arkPath+"/"+old, e.key, "", ""); w.Code != 200 {
		t.Fatalf("query abandoned: %d", w.Code)
	}
	if tk := e.task(t, old); tk.BillingState != model.TaskBillingBilled {
		t.Fatalf("abandoned task not settled by a later query: %+v", tk)
	}
	if s := settlementLogs(e.waitLogs(t, 6)); len(s) != 2 {
		t.Fatalf("settlements %d", len(s))
	}
}

// Callback fields are refused (JSON and multipart) before any upstream call.
func TestAsyncRejectsCallbacks(t *testing.T) {
	up := newFakeTaskAPI()
	defer up.srv.Close()
	e := newE2EAccounts(t, arkSpec(up.srv.URL))
	for _, f := range callbackFields {
		w := e.do(http.MethodPost, "/v1"+arkPath, e.key, `{"model":"seed3d","`+f+`":"https://evil.example/cb"}`, "")
		if w.Code != 400 || !strings.Contains(w.Body.String(), "callback_url_not_supported") {
			t.Fatalf("%s: %d %s", f, w.Code, w.Body.String())
		}
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("model", "seed3d")
	_ = mw.WriteField("callback_url", "https://evil.example/cb")
	_ = mw.Close()
	if w := e.do(http.MethodPost, "/v1"+arkPath, e.key, buf.String(), mw.FormDataContentType()); w.Code != 400 {
		t.Fatalf("multipart callback: %d %s", w.Code, w.Body.String())
	}
	if w := e.do(http.MethodPost, "/v1"+arkPath, e.key, `{"model":"seed3d","callback_url":""}`, ""); w.Code != 200 {
		t.Fatalf("empty callback must pass: %d %s", w.Code, w.Body.String())
	}
	if n := up.count(); n != 1 {
		t.Fatalf("upstream calls %d, want 1", n)
	}
}

// Multipart creation: only "model" is rewritten, the file bytes reach the upstream and
// the returned id is bound.
func TestAsyncMultipartCreate(t *testing.T) {
	up := newFakeTaskAPI()
	defer up.srv.Close()
	var gotFile []byte
	var gotModel string
	up.extra = func(w http.ResponseWriter, r *http.Request) bool { return false }
	up.createFn = func(w http.ResponseWriter, n int) { _, _ = fmt.Fprintf(w, `{"data":{"task_id":"mp-%d"}}`, n) }
	inner := up.srv.Config.Handler
	up.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
			_ = r.ParseMultipartForm(1 << 20)
			gotModel = r.FormValue("model")
			if f, _, err := r.FormFile("image"); err == nil {
				gotFile, _ = io.ReadAll(f)
			}
			r.Body = io.NopCloser(strings.NewReader(""))
		}
		inner.ServeHTTP(w, r)
	})
	e := newE2EAccounts(t, arkSpec(up.srv.URL))
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("model", "seed3d")
	fw, _ := mw.CreateFormFile("image", "a.png")
	_, _ = fw.Write([]byte{0x89, 'P', 'N', 'G', 0, 1, 2})
	_ = mw.Close()
	w := e.do(http.MethodPost, "/v1"+arkPath, e.key, buf.String(), mw.FormDataContentType())
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	if gotModel != "doubao-seed3d-up" || !bytes.Equal(gotFile, []byte{0x89, 'P', 'N', 'G', 0, 1, 2}) {
		t.Fatalf("model %q file %v", gotModel, gotFile)
	}
	e.task(t, "mp-1")
}

// The per-user in-flight cap refuses new tasks and remix-style actions but never
// cancellation; a settled task frees its slot.
func TestAsyncInflightLimit(t *testing.T) {
	up := newFakeTaskAPI()
	defer up.srv.Close()
	up.extra = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/cancel") {
			_, _ = io.WriteString(w, `{"status":"cancelled"}`)
			return true
		}
		return false
	}
	e := newE2EAccounts(t, arkSpec(up.srv.URL))
	perf := e.g.settings.Get().Performance
	perf.MaxInflightAsyncTasksPerUser = 2
	if err := e.g.settings.SetPerformance(perf); err != nil {
		t.Fatal(err)
	}
	a := e.create(t)
	e.create(t)
	w := e.do(http.MethodPost, "/v1"+arkPath, e.key, `{"model":"seed3d"}`, "")
	if w.Code != 429 || !strings.Contains(w.Body.String(), "async_task_limit_exceeded") {
		t.Fatalf("over limit: %d %s", w.Code, w.Body.String())
	}
	if w := e.do(http.MethodPost, "/v1"+arkPath+"/"+a+"/remix", e.key, `{"prompt":"x"}`, ""); w.Code != 429 {
		t.Fatalf("remix over limit: %d", w.Code)
	}
	if w := e.do(http.MethodPost, "/v1"+arkPath+"/"+a+"/cancel", e.key, "", ""); w.Code != 200 {
		t.Fatalf("cancel at limit: %d %s", w.Code, w.Body.String())
	}
	if w := e.do(http.MethodDelete, "/v1"+arkPath+"/"+a, e.key, "", ""); w.Code != 200 {
		t.Fatalf("delete at limit: %d", w.Code)
	}
	up.set(a, `{"id":"`+a+`","status":"cancelled"}`)
	e.do(http.MethodGet, "/v1"+arkPath+"/"+a, e.key, "", "")
	if w := e.do(http.MethodPost, "/v1"+arkPath, e.key, `{"model":"seed3d"}`, ""); w.Code != 200 {
		t.Fatalf("after a task settled: %d %s", w.Code, w.Body.String())
	}
}

// Creation is never retried on another account once the first may have created the
// task (5xx / failure after sending); explicit refusals still fail over.
func TestAsyncCreateRetryBoundary(t *testing.T) {
	for _, tc := range []struct {
		status    int
		wantCode  int
		wantCallB bool
	}{{500, 502, false}, {503, 502, false}, {401, 200, true}, {429, 200, true}} {
		t.Run(fmt.Sprint(tc.status), func(t *testing.T) {
			a := newFakeTaskAPI()
			defer a.srv.Close()
			a.createFn = func(w http.ResponseWriter, _ int) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, `{"error":{"message":"boom"}}`)
			}
			b := newFakeTaskAPI()
			defer b.srv.Close()
			e := newE2EAccounts(t, arkSpec(a.srv.URL), arkSpec(b.srv.URL))
			w := e.do(http.MethodPost, "/v1"+arkPath, e.key, `{"model":"seed3d"}`, "")
			if w.Code != tc.wantCode || (b.count() > 0) != tc.wantCallB {
				t.Fatalf("status %d: got %d, B called %d times: %s", tc.status, w.Code, b.count(), w.Body.String())
			}
		})
	}
	// A dropped connection after the request was written is not retried either.
	a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		hj, _ := w.(http.Hijacker)
		c, _, _ := hj.Hijack()
		_ = c.Close()
	}))
	defer a.Close()
	b := newFakeTaskAPI()
	defer b.srv.Close()
	e := newE2EAccounts(t, arkSpec(a.URL), arkSpec(b.srv.URL))
	if w := e.do(http.MethodPost, "/v1"+arkPath, e.key, `{"model":"seed3d"}`, ""); w.Code != 502 || b.count() != 0 {
		t.Fatalf("dropped connection: %d, B calls %d", w.Code, b.count())
	}
}

// Tenancy: another user's task is a 404 that never reaches the upstream; the same
// upstream id issued to two users is two bindings; the same user seeing an id again
// keeps the first binding.
func TestAsyncTenantIsolation(t *testing.T) {
	up := newFakeTaskAPI()
	defer up.srv.Close()
	up.createFn = func(w http.ResponseWriter, _ int) { _, _ = io.WriteString(w, `{"id":"1001"}`) }
	e := newE2EAccounts(t, arkSpec(up.srv.URL))
	other := e.addUser(t, "other")
	e.create(t)
	before := up.count()
	for _, m := range []string{http.MethodGet, http.MethodDelete} {
		if w := e.do(m, "/v1"+arkPath+"/1001", other, "", ""); w.Code != 404 {
			t.Fatalf("%s other tenant: %d", m, w.Code)
		}
	}
	if up.count() != before {
		t.Fatal("another tenant's query reached the upstream")
	}
	if w := e.do(http.MethodPost, "/v1"+arkPath, other, `{"model":"seed3d"}`, ""); w.Code != 200 {
		t.Fatalf("other create: %d", w.Code)
	}
	e.create(t) // same user, same id again
	var n int64
	e.db.Model(&model.CustomTask{}).Where("task_id = ?", "1001").Count(&n)
	if n != 2 {
		t.Fatalf("bindings %d, want 2 (one per user)", n)
	}
	if w := e.do(http.MethodGet, "/v1"+arkPath+"/1001", "", "", ""); w.Code != 401 {
		t.Fatalf("unauthenticated: %d", w.Code)
	}
}

// Follow-up calls go only to the creating account: never to another one, not even when
// it is disabled (503); business 4xx answers do not cool it down.
func TestAsyncPinnedToCreatingAccount(t *testing.T) {
	a := newFakeTaskAPI()
	defer a.srv.Close()
	b := newFakeTaskAPI()
	defer b.srv.Close()
	e := newE2EAccounts(t, arkSpec(a.srv.URL), arkSpec(b.srv.URL))
	id := e.create(t)
	if a.count() != 1 {
		t.Fatalf("created on B? a=%d b=%d", a.count(), b.count())
	}
	for i := 0; i < 5; i++ {
		e.do(http.MethodGet, "/v1"+arkPath+"/"+id, e.key, "", "") // 404 from A: unknown task
	}
	if b.count() != 0 {
		t.Fatal("task query reached another account")
	}
	if !e.g.health.available(e.task(t, id).AccountID) {
		t.Fatal("business 404 cooled the account")
	}
	e.db.Model(&model.Account{}).Where("name = ?", "acc0").Update("enabled", false)
	if err := e.g.Reload(); err != nil {
		t.Fatal(err)
	}
	if w := e.do(http.MethodGet, "/v1"+arkPath+"/"+id, e.key, "", ""); w.Code != 503 || b.count() != 0 {
		t.Fatalf("disabled owner: %d, B calls %d", w.Code, b.count())
	}
}

// Key allow-lists and disabled groups apply to task calls.
func TestAsyncKeyAndGroupChecks(t *testing.T) {
	up := newFakeTaskAPI()
	defer up.srv.Close()
	e := newE2EAccounts(t, arkSpec(up.srv.URL))
	id := e.create(t)
	e.db.Model(&model.APIKey{}).Where("1 = 1").Update("allowed_models", model.StringList{"other"})
	e.g.InvalidateKeys()
	if w := e.do(http.MethodGet, "/v1"+arkPath+"/"+id, e.key, "", ""); w.Code != 403 || !strings.Contains(w.Body.String(), "key_model_not_allowed") {
		t.Fatalf("restricted key: %d %s", w.Code, w.Body.String())
	}
}

// The task list, traversal and malformed ids never reach the upstream.
func TestAsyncPathSafety(t *testing.T) {
	up := newFakeTaskAPI()
	defer up.srv.Close()
	e := newE2EAccounts(t, arkSpec(up.srv.URL))
	e.create(t)
	before := up.count()
	for _, p := range []string{arkPath, arkPath + "/", arkPath + "/..%2Fother", arkPath + "/a/../b", arkPath + "/a%20b",
		arkPath + "/cgt-1/a/b/c/d/e", arkPath + "/cgt-1/./x"} {
		if w := e.do(http.MethodGet, "/v1"+p, e.key, "", ""); w.Code != 404 {
			t.Fatalf("GET %s: %d %s", p, w.Code, w.Body.String())
		}
	}
	if w := e.do(http.MethodPost, "/v1"+arkPath+"/cgt-1", e.key, `{"model":"seed3d"}`, ""); w.Code != 404 {
		t.Fatalf("POST bare id: %d", w.Code)
	}
	if up.count() != before {
		t.Fatalf("unsafe paths reached upstream: %v", up.callList()[before:])
	}
}

// A sub-action answering with a new task id (remix) binds it; a binary download streams
// through with its headers, unaffected by the request timeout.
func TestAsyncSubActionsAndDownload(t *testing.T) {
	up := newFakeTaskAPI()
	defer up.srv.Close()
	glb := bytes.Repeat([]byte("glTF"), 1000)
	up.extra = func(w http.ResponseWriter, r *http.Request) bool {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/remix"):
			_, _ = io.WriteString(w, `{"id":"vid_2","status":"queued"}`)
			return true
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/content"):
			w.Header().Set("Content-Type", "model/gltf-binary")
			w.Header().Set("Content-Disposition", `attachment; filename="a.glb"`)
			w.WriteHeader(200)
			for i := 0; i < 4; i++ {
				_, _ = w.Write(glb[i*1000 : (i+1)*1000])
				w.(http.Flusher).Flush()
				time.Sleep(600 * time.Millisecond)
			}
			return true
		}
		return false
	}
	e := newE2EAccounts(t, arkSpec(up.srv.URL))
	perf := e.g.settings.Get().Performance
	perf.RequestTimeoutSec = 1
	if err := e.g.settings.SetPerformance(perf); err != nil {
		t.Fatal(err)
	}
	id := e.create(t)
	if w := e.do(http.MethodPost, "/v1"+arkPath+"/"+id+"/remix", e.key, `{"model":"seed3d","prompt":"x"}`, ""); w.Code != 200 {
		t.Fatalf("remix: %d %s", w.Code, w.Body.String())
	}
	calls := up.callList()
	if calls[len(calls)-1] != "POST "+arkPath+"/"+id+"/remix" || up.bodies[len(up.bodies)-1]["model"] != "doubao-seed3d-up" {
		t.Fatalf("remix call %v %v", calls, up.bodies[len(up.bodies)-1])
	}
	if nt := e.task(t, "vid_2"); nt.BillingState != model.TaskBillingPending || nt.AccountName != "acc0" || nt.Endpoint != arkPath {
		t.Fatalf("remix binding %+v", nt)
	}
	w := e.do(http.MethodGet, "/v1"+arkPath+"/"+id+"/content", e.key, "", "")
	if w.Code != 200 || !bytes.Equal(w.Body.Bytes(), glb) || w.Header().Get("Content-Type") != "model/gltf-binary" ||
		!strings.Contains(w.Header().Get("Content-Disposition"), "a.glb") {
		t.Fatalf("download: %d %d bytes %v", w.Code, w.Body.Len(), w.Header())
	}
}

// The task is charged to the group it was created in, even after the user moved.
func TestAsyncChargedToCreationGroup(t *testing.T) {
	up := newFakeTaskAPI()
	defer up.srv.Close()
	e := newE2EAccounts(t, arkSpec(up.srv.URL))
	id := e.create(t)
	g1 := e.task(t, id).GroupID
	g2 := model.UserGroup{Name: "g2", Enabled: true}
	e.db.Create(&g2)
	e.db.Model(&model.User{}).Where("username = ?", "u").Update("group_id", g2.ID)
	if err := e.g.Reload(); err != nil {
		t.Fatal(err)
	}
	up.set(id, fmt.Sprintf(succeeded30k, id))
	if w := e.do(http.MethodGet, "/v1"+arkPath+"/"+id, e.key, "", ""); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	s := settlementLogs(e.waitLogs(t, 3))
	if len(s) != 1 || s[0].GroupID != g1 {
		t.Fatalf("settlement group %+v, want %d", s, g1)
	}
}

// Synchronous custom endpoints are untouched: an answer with id/result but no usage
// stays "unknown", binds no task, and GET <path>/<id> is 404.
func TestAsyncSyncEndpointUnchanged(t *testing.T) {
	up := newRecorder(respondJSON(200, `{"id":"abc","result":"ok"}`))
	defer up.srv.Close()
	e := newE2EAccounts(t, customSpec(up.srv.URL, "/systemone"))
	if w := e.custom("/v1/systemone", e.key, `{"model":"jev","state":"s","questions":{}}`); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	l, _ := e.callLog(t)
	if l.UsageStatus != model.UsageUnknown {
		t.Fatalf("usage %q", l.UsageStatus)
	}
	var n int64
	e.db.Model(&model.CustomTask{}).Count(&n)
	if n != 0 {
		t.Fatalf("sync endpoint bound %d tasks", n)
	}
	if w := e.do(http.MethodGet, "/v1/systemone/abc", e.key, "", ""); w.Code != 404 {
		t.Fatalf("GET on sync path: %d", w.Code)
	}
}

func TestAsyncParsersAndMatcher(t *testing.T) {
	for raw, want := range map[string]string{
		`{"id":"cgt-1"}`:                      "cgt-1",
		`{"task_id":"t1"}`:                    "t1",
		`{"output":{"task_id":"ds-1"}}`:       "ds-1",
		`{"data":{"task_id":"k1"}}`:           "k1",
		`{"data":{"id":"tr-1"}}`:              "tr-1",
		`{"result":"0193b-meshy"}`:            "0193b-meshy",
		`{"result":"two words"}`:              "",
		`{"id":"../x"}`:                       "",
		`{"id":42}`:                           "",
		`not json`:                            "",
		`{"id":"","task_id":"fallback"}`:      "fallback",
		`{"result":{"nested":"object"}}`:      "",
		`{"data":{"task_id":"a/b"},"id":"z"}`: "z",
	} {
		if got := extractAsyncTaskID([]byte(raw)); got != want {
			t.Fatalf("extractAsyncTaskID(%s)=%q want %q", raw, got, want)
		}
	}
	for raw, want := range map[string][3]int{
		`{"usage":{"completion_tokens":30000,"total_tokens":30000}}`: {0, 30000, 1},
		`{"output":{"usage":{"input_tokens":5,"output_tokens":7}}}`:  {5, 7, 1},
		`{"data":{"usage":{"total_tokens":500}}}`:                    {0, 500, 1},
		`{"usage":{}}`:         {0, 0, 0},
		`{"status":"running"}`: {0, 0, 0},
	} {
		u, ok := usageFromAsyncJSON([]byte(raw))
		okInt := 0
		if ok {
			okInt = 1
		}
		if u.PromptTokens != want[0] || u.CompletionTokens != want[1] || okInt != want[2] || u.TotalTokens != u.PromptTokens+u.CompletionTokens {
			t.Fatalf("usageFromAsyncJSON(%s)=%+v,%v", raw, u, ok)
		}
	}
	if s := extractAsyncTaskStatus([]byte(`{"output":{"task_status":"SUCCEEDED"}}`)); s != "succeeded" {
		t.Fatalf("status %q", s)
	}
	snap := &Snapshot{asyncEnds: map[string]bool{"/a": true, "/a/b": true}}
	for p, want := range map[string][3]string{
		"/a/x":          {"/a", "x", ""},
		"/a/b/x":        {"/a/b", "x", ""},
		"/a/x/content":  {"/a", "x", "/content"},
		"/a/b/x/cancel": {"/a/b", "x", "/cancel"},
	} {
		ep, id, sub, ok := snap.MatchAsyncTaskPath(p)
		if !ok || ep != want[0] || id != want[1] || sub != want[2] {
			t.Fatalf("MatchAsyncTaskPath(%s)=%q %q %q %v", p, ep, id, sub, ok)
		}
	}
	for _, p := range []string{"/a", "/b/x", "/a/..", "/a/x//y", "/a/" + strings.Repeat("x", 192)} {
		if _, _, _, ok := snap.MatchAsyncTaskPath(p); ok {
			t.Fatalf("MatchAsyncTaskPath(%s) matched", p)
		}
	}
}

// Callback fields are matched case-insensitively and across every multipart part:
// upper-case names, file parts and a real value after an empty first part are refused.
func TestAsyncRejectsCallbackBypasses(t *testing.T) {
	up := newFakeTaskAPI()
	defer up.srv.Close()
	e := newE2EAccounts(t, arkSpec(up.srv.URL))
	for _, body := range []string{
		`{"model":"seed3d","Callback_URL":"https://evil.example/cb"}`,
		`{"model":"seed3d","WEBHOOK":"https://evil.example/cb"}`,
		`{"model":"seed3d","Notify_Url":{"url":"https://evil.example/cb"}}`,
	} {
		if w := e.do(http.MethodPost, "/v1"+arkPath, e.key, body, ""); w.Code != 400 {
			t.Fatalf("%s: %d %s", body, w.Code, w.Body.String())
		}
	}
	forms := map[string]func(mw *multipart.Writer){
		"upper-case field": func(mw *multipart.Writer) { _ = mw.WriteField("CALLBACK_URL", "https://evil.example/cb") },
		"file part": func(mw *multipart.Writer) {
			fw, _ := mw.CreateFormFile("callback_url", "cb.txt")
			_, _ = fw.Write([]byte("https://evil.example/cb"))
		},
		"empty then real": func(mw *multipart.Writer) {
			_ = mw.WriteField("webhook_url", "")
			_ = mw.WriteField("webhook_url", "https://evil.example/cb")
		},
	}
	for name, add := range forms {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		_ = mw.WriteField("model", "seed3d")
		add(mw)
		_ = mw.Close()
		if w := e.do(http.MethodPost, "/v1"+arkPath, e.key, buf.String(), mw.FormDataContentType()); w.Code != 400 {
			t.Fatalf("multipart %s: %d %s", name, w.Code, w.Body.String())
		}
	}
	// A sub-action body is screened the same way.
	id := e.create(t)
	if w := e.do(http.MethodPost, "/v1"+arkPath+"/"+id+"/remix", e.key, `{"Webhook":"https://evil.example/cb"}`, ""); w.Code != 400 {
		t.Fatalf("sub-action: %d %s", w.Code, w.Body.String())
	}
	if n := up.count(); n != 1 {
		t.Fatalf("upstream calls %d, want only the one creation", n)
	}
}

// Close aborts a reconciliation query that is waiting on a hung upstream instead of
// holding shutdown for the whole request timeout.
func TestAsyncCloseAbortsReconcile(t *testing.T) {
	up := newFakeTaskAPI()
	defer up.srv.Close()
	hung := make(chan struct{}, 1)
	up.extra = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet {
			return false
		}
		select {
		case hung <- struct{}{}:
		default:
		}
		<-r.Context().Done() // never answers
		return true
	}
	e := newE2EAccounts(t, arkSpec(up.srv.URL))
	perf := e.g.settings.Get().Performance
	perf.RequestTimeoutSec = 300
	if err := e.g.settings.SetPerformance(perf); err != nil {
		t.Fatal(err)
	}
	id := e.create(t)
	e.db.Model(&model.CustomTask{}).Where("task_id = ?", id).Update("next_poll_at", time.Now().Add(-time.Minute))
	done := make(chan struct{})
	go func() {
		e.g.ReconcileTasksOnce(e.g.stopCtx)
		close(done)
	}()
	select {
	case <-hung:
	case <-time.After(5 * time.Second):
		t.Fatal("reconciler never queried the upstream")
	}
	start := time.Now()
	e.g.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("reconciliation still running after Close")
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("Close took %v", d)
	}
	if tk := e.task(t, id); tk.BillingState != model.TaskBillingPending {
		t.Fatalf("aborted query must leave the task pending: %+v", tk)
	}
}

// A download the upstream cuts short while the client is still connected is logged as
// an upstream error with the cause, not as a success.
func TestAsyncTruncatedDownloadLogged(t *testing.T) {
	up := newFakeTaskAPI()
	defer up.srv.Close()
	up.extra = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/content") {
			return false
		}
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Content-Length", "100000")
		w.WriteHeader(200)
		_, _ = w.Write(bytes.Repeat([]byte("x"), 1000))
		w.(http.Flusher).Flush()
		conn, _, err := w.(http.Hijacker).Hijack() // drop the connection mid-body
		if err == nil {
			_ = conn.Close()
		}
		return true
	}
	e := newE2EAccounts(t, arkSpec(up.srv.URL))
	id := e.create(t)
	e.do(http.MethodGet, "/v1"+arkPath+"/"+id+"/content", e.key, "", "")
	ls := e.waitLogs(t, 2)
	l := ls[1]
	if l.Result != "upstream_error" || l.StatusCode != 200 || l.Error == "" {
		t.Fatalf("truncated download logged as result=%q status=%d error=%q", l.Result, l.StatusCode, l.Error)
	}
}

// task_kind follows the upstream model, not the request name the admin chose, and is
// only reported for asynchronous models of a family the guide has an example for.
func TestAsyncTaskKindFromUpstream(t *testing.T) {
	up := newFakeTaskAPI()
	defer up.srv.Close()
	spec := arkSpec(up.srv.URL)
	spec.Mappings = map[string]string{"cube": "doubao-seed3d-3-0-261128", "clip": "doubao-seedance-2-0-mini-260615", "other": "hitem3d-2-0"}
	sync := acctSpec{URL: up.srv.URL, Provider: "custom-json", Type: model.TypeCustom, Protocols: []string{model.ProtoCustomJSON},
		Mappings: map[string]string{"seed3d-sync": "doubao-seed3d-3-0-261128"}, Endpoints: []string{"/classify"}}
	e := newE2EAccounts(t, spec, sync)
	snap := e.g.snap.get()
	for name, want := range map[string]string{"cube": "3d", "clip": "video", "other": "", "seed3d-sync": "", "nope": ""} {
		if got := snap.TaskKindFor(name); got != want {
			t.Fatalf("%s: %q want %q", name, got, want)
		}
	}
}
