package gateway

// Asynchronous custom tasks: POST /v1<path> creates an upstream task (Volcengine Ark
// Seed3D / Seedance, Meshy, self-hosted job APIs ...); GET / DELETE /v1<path>/{id}
// [/<sub>] and POST /v1<path>/{id}/<sub> query, download, cancel or act on it.
//
// The task ID returned at creation is bound in custom_tasks to the caller (user, key,
// group) and to the account that created it, so every follow-up call goes back to that
// account and only its owner can reach it. Upstreams report usage only once the task
// reaches a terminal state; that usage is charged exactly once, by whichever of a client
// query or the background reconciler (custom_tasks_reconcile.go) first sees it, through
// a settlement CallLog whose RequestID ("task-<id>") is unique in call_logs.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"

	"yzapi/internal/gateway/convert"
	"yzapi/internal/metrics"
	"yzapi/internal/model"
)

const (
	maxTaskIDLen        = 191
	maxTaskSubpathLen   = 128
	maxTaskSubpathParts = 4
	// defaultMaxInflightAsyncTasks applies when the setting is 0.
	defaultMaxInflightAsyncTasks = 20
	// firstTaskPoll is when the reconciler first looks at a task no client polled.
	firstTaskPoll = 2 * time.Minute
	// maxTaskJSONBytes bounds a JSON task answer read into memory.
	maxTaskJSONBytes = 64 << 20
)

var (
	ErrAsyncTaskLimit     = newErr(429, "async_task_limit_exceeded", "Too many unfinished asynchronous tasks; wait for some to finish (query them through the gateway) before creating more")
	ErrCallbackNotAllowed = newErr(400, "callback_url_not_supported", "Upstream callbacks are not supported through the gateway; poll the task with GET /v1<path>/{id} instead")
	ErrTaskStore          = newErr(503, "task_store_unavailable", "The task registry is temporarily unavailable")
	// ErrLedgerUnavailable refuses work that starts an asynchronous task while usage
	// records cannot be stored durably (journal unwritable): its charge could be lost.
	ErrLedgerUnavailable = newErr(503, "ledger_unavailable", "Usage records cannot be stored right now; asynchronous tasks are paused")
	ErrAccountBusy       = newErr(429, "account_busy", "The upstream account that owns this task is at its concurrency limit")
)

// callbackFields are the request fields that would make an upstream deliver the result
// straight to the client, bypassing the gateway (and its metering).
var callbackFields = []string{"callback_url", "webhook", "webhook_url", "notify_url"}

// taskIDChar reports whether c may appear in a task ID or a sub-path segment.
func taskIDChar(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
		c == '.' || c == '_' || c == ':' || c == '@' || c == '-'
}

func validTaskSegment(s string, maxLen int) bool {
	if s == "" || len(s) > maxLen || s == "." || strings.Contains(s, "..") {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !taskIDChar(s[i]) {
			return false
		}
	}
	return true
}

// validTaskID accepts the IDs task APIs hand out (UUIDs, "cgt-2025...", "video_...",
// ULIDs, "ns:id") and nothing that could change the upstream path.
func validTaskID(id string) bool { return validTaskSegment(id, maxTaskIDLen) }

// validTaskSubpath accepts "" or "/seg[/seg...]" (at most 4 segments, 128 bytes), each
// segment made of task-ID characters and never "." or "..".
func validTaskSubpath(sub string) bool {
	if sub == "" {
		return true
	}
	if !strings.HasPrefix(sub, "/") || len(sub) > maxTaskSubpathLen {
		return false
	}
	parts := strings.Split(sub[1:], "/")
	if len(parts) > maxTaskSubpathParts {
		return false
	}
	for _, p := range parts {
		if !validTaskSegment(p, maxTaskSubpathLen) {
			return false
		}
	}
	return true
}

func escapeSubpath(sub string) string {
	if sub == "" {
		return ""
	}
	parts := strings.Split(sub[1:], "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return "/" + strings.Join(parts, "/")
}

// isCancelSubpath: cancelling stays possible when the caller is at the in-flight limit.
func isCancelSubpath(sub string) bool { return sub == "/cancel" || sub == "/abort" }

// ---- answer parsing ----

func jsonObject(raw json.RawMessage) map[string]json.RawMessage {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return nil
	}
	return m
}

func jsonString(m map[string]json.RawMessage, key string) string {
	v, ok := m[key]
	if !ok {
		return ""
	}
	var s string
	if json.Unmarshal(v, &s) != nil {
		return ""
	}
	return strings.TrimSpace(s)
}

// extractAsyncTaskID finds the task ID in a creation answer: id, task_id, output.task_id,
// data.task_id, data.id, then a plain string result (Meshy). The first value that is a
// valid task ID wins; "" when there is none.
func extractAsyncTaskID(raw []byte) string {
	top := jsonObject(raw)
	if top == nil {
		return ""
	}
	output, data := jsonObject(top["output"]), jsonObject(top["data"])
	for _, c := range []string{jsonString(top, "id"), jsonString(top, "task_id"), jsonString(output, "task_id"),
		jsonString(data, "task_id"), jsonString(data, "id"), jsonString(top, "result")} {
		if validTaskID(c) {
			return c
		}
	}
	return ""
}

// extractAsyncTaskStatus finds the task status (lower-cased, at most 32 bytes): status,
// task_status, output.task_status, output.status, data.status.
func extractAsyncTaskStatus(raw []byte) string {
	top := jsonObject(raw)
	if top == nil {
		return ""
	}
	output, data := jsonObject(top["output"]), jsonObject(top["data"])
	for _, c := range []string{jsonString(top, "status"), jsonString(top, "task_status"), jsonString(output, "task_status"),
		jsonString(output, "status"), jsonString(data, "status")} {
		if c != "" {
			c = strings.ToLower(c)
			if len(c) > 32 {
				c = c[:32]
			}
			return c
		}
	}
	return ""
}

func isSuccessTerminalStatus(s string) bool {
	switch s {
	case "succeeded", "completed", "done", "success":
		return true
	}
	return false
}

func isFailureTerminalStatus(s string) bool {
	switch s {
	case "failed", "cancelled", "canceled", "expired":
		return true
	}
	return false
}

// usageFromAsyncJSON reads task usage from usage, output.usage or data.usage. The
// prompt_/completion_ pair wins over input_/output_ (aliases, never added); a usage
// block with only total_tokens books it as completion tokens. The synchronous
// custom-json parser (usageFromJSON) is deliberately left untouched.
func usageFromAsyncJSON(raw []byte) (convert.Usage, bool) {
	var u convert.Usage
	top := jsonObject(raw)
	if top == nil {
		return u, false
	}
	container := top["usage"]
	if len(container) == 0 || string(container) == "null" {
		if o := jsonObject(top["output"]); o != nil && len(o["usage"]) > 0 && string(o["usage"]) != "null" {
			container = o["usage"]
		} else if d := jsonObject(top["data"]); d != nil && len(d["usage"]) > 0 && string(d["usage"]) != "null" {
			container = d["usage"]
		} else {
			return u, false
		}
	}
	type details struct {
		CachedTokens *int `json:"cached_tokens"`
	}
	var r struct {
		PromptTokens        *int     `json:"prompt_tokens"`
		CompletionTokens    *int     `json:"completion_tokens"`
		InputTokens         *int     `json:"input_tokens"`
		OutputTokens        *int     `json:"output_tokens"`
		TotalTokens         *int     `json:"total_tokens"`
		PromptTokensDetails *details `json:"prompt_tokens_details"`
		InputTokensDetails  *details `json:"input_tokens_details"`
	}
	if json.Unmarshal(container, &r) != nil {
		return u, false
	}
	deref := func(p *int) int {
		if p == nil || *p < 0 {
			return 0
		}
		return *p
	}
	cached := 0
	switch {
	case r.PromptTokens != nil || r.CompletionTokens != nil:
		u.PromptTokens, u.CompletionTokens = deref(r.PromptTokens), deref(r.CompletionTokens)
		if r.PromptTokensDetails != nil {
			cached = deref(r.PromptTokensDetails.CachedTokens)
		}
	case r.InputTokens != nil || r.OutputTokens != nil:
		u.PromptTokens, u.CompletionTokens = deref(r.InputTokens), deref(r.OutputTokens)
		if r.InputTokensDetails != nil {
			cached = deref(r.InputTokensDetails.CachedTokens)
		}
	case r.TotalTokens != nil:
		u.CompletionTokens = deref(r.TotalTokens)
	default:
		return u, false
	}
	if cached > 0 {
		u.PromptTokensDetails = &struct {
			CachedTokens int `json:"cached_tokens"`
		}{CachedTokens: min(cached, u.PromptTokens)}
	}
	u.TotalTokens = u.PromptTokens + u.CompletionTokens
	return u, true
}

// taskAnswer classifies one upstream answer about a task.
type taskAnswer int

const (
	answerRunning taskAnswer = iota // not terminal (or nothing to settle yet)
	answerUsage                     // terminal with usage (possibly an explicit zero)
	answerNoUsage                   // terminal success without usage: consumption unknown
	answerFailed                    // terminal failure / cancellation without usage
)

// classifyTaskAnswer: with a status field only a terminal status settles, so running
// tasks that report cumulative usage never lock the charge early; without one, a
// positive usage means the work is done.
func classifyTaskAnswer(status string, usageKnown bool, total int) taskAnswer {
	success, failure := isSuccessTerminalStatus(status), isFailureTerminalStatus(status)
	switch {
	case status == "":
		if usageKnown && total > 0 {
			return answerUsage
		}
		return answerRunning
	case !success && !failure:
		return answerRunning
	case usageKnown:
		return answerUsage
	case success:
		return answerNoUsage
	default:
		return answerFailed
	}
}

// ---- creation ----

// handleAsyncCreate is POST /v1<async path>: the synchronous custom pipeline (JSON or
// multipart body, model resolution, quota and rate limits, account selection) with the
// task rules: no callback fields, a per-user cap on unsettled tasks, no retry on another
// account once the upstream may have created the task, and the task bound before the
// client sees its ID (relay -> bindAsyncTask).
func (g *Gateway) handleAsyncCreate(req *request) {
	if e := g.prepare(req); e != nil {
		g.fail(req, e)
		return
	}
	if e := rejectCallbackFields(req.ensureRaw(), req.form); e != nil {
		g.fail(req, e)
		return
	}
	if e := g.checkAsyncInflightLimit(req.principal.UserID); e != nil {
		g.fail(req, e)
		return
	}
	if !g.ledgerWritable() {
		g.fail(req, ErrLedgerUnavailable)
		return
	}
	g.runSimple(req)
}

// rejectCallbackFields refuses a body asking the upstream to call the client back.
func rejectCallbackFields(raw map[string]json.RawMessage, form *multipartBody) *GatewayError {
	// Names are compared case-insensitively (many upstreams decode JSON that way) and
	// every multipart part counts, file parts and repeated names included, so neither
	// "Callback_URL" nor an empty first part followed by a real one gets through.
	if form != nil {
		for _, p := range form.parts {
			if isCallbackField(p.name) && len(bytes.TrimSpace(p.data)) > 0 {
				return ErrCallbackNotAllowed
			}
		}
		return nil
	}
	for k, v := range raw {
		if !isCallbackField(k) {
			continue
		}
		v = bytes.TrimSpace(v)
		if len(v) > 0 && string(v) != "null" && string(v) != `""` {
			return ErrCallbackNotAllowed
		}
	}
	return nil
}

func isCallbackField(name string) bool {
	for _, f := range callbackFields {
		if strings.EqualFold(strings.TrimSpace(name), f) {
			return true
		}
	}
	return false
}

// ledgerWritable reports whether usage records currently reach the journal. Work that
// starts an asynchronous task is refused while they do not: if the task binding could
// not be stored either, a restart would lose the only record of its charge.
func (g *Gateway) ledgerWritable() bool {
	return g.logs == nil || g.logs.Writable()
}

func (g *Gateway) maxInflightAsyncTasks() int64 {
	if n := g.settings.Get().Performance.MaxInflightAsyncTasksPerUser; n > 0 {
		return int64(n)
	}
	return defaultMaxInflightAsyncTasks
}

// checkAsyncInflightLimit caps a user's unsettled tasks, so a group close to its quota
// cannot start many expensive generations whose cost is only known when they finish.
// The count-then-create is not atomic: concurrent creations may overshoot slightly.
func (g *Gateway) checkAsyncInflightLimit(userID uint) *GatewayError {
	var n int64
	if err := g.db.Model(&model.CustomTask{}).Where("user_id = ? AND billing_state = ?", userID, model.TaskBillingPending).
		Count(&n).Error; err != nil {
		slog.Error("count in-flight async tasks", "user_id", userID, "err", err)
		return ErrTaskStore
	}
	if n >= g.maxInflightAsyncTasks() {
		return ErrAsyncTaskLimit
	}
	return nil
}

// bindAsyncTask runs on a 2xx creation answer before it is written to the client: it
// records the task binding and books the creation attempt's usage. A creation answer is
// normally just an ID (usage "none" for this request, the charge comes at the terminal
// state); one that is already terminal is charged on this request's own log. Such a
// task is stored in pending_log with that log as its settlement, and finish marks it
// billed only once the log is durable; otherwise the reconciler completes it (and
// writes the settlement itself if the log was lost with the process). The charge is
// priced here and frozen in the task row by the same insert, so a settlement written
// again after a lost log charges exactly what the log did.
//
// A binding that cannot be stored fails the request (503) instead of handing out a task
// ID the gateway could not account for: the client never sees the ID, so neither the
// result nor a later charge can escape the ledger. The creation attempt's usage is still
// booked on this request's log, as for any answer that consumed upstream work.
func (g *Gateway) bindAsyncTask(req *request, raw []byte) *GatewayError {
	if len(req.attempts) == 0 {
		return nil
	}
	taskID := extractAsyncTaskID(raw)
	if req.proto == model.ProtoOpenAIResponses && taskID == "" {
		return newErr(502, "missing_response_id", "Missing background response ID")
	}
	if taskID == "" {
		// Nothing to bind: the attempt stays "unknown" (the upstream processed it).
		slog.Warn("async task creation answer carries no task id", "path", req.endpointPath, "account", req.log.AccountName, "request_id", req.id)
		return nil
	}
	return g.bindTask(req, taskID, raw, nil)
}

// bindTask binds a task started by this request (a creation, or with parent set a
// derived task such as a remix, which lives on its parent's endpoint and account) and
// books this request's last attempt by the task contract: an answer that is already
// terminal is charged here, exactly as a creation's.
func (g *Gateway) bindTask(req *request, taskID string, raw []byte, parent *model.CustomTask) *GatewayError {
	a := &req.attempts[len(req.attempts)-1]
	status := extractAsyncTaskStatus(raw)
	task := g.newTaskRecord(req, taskID, status)
	task.Native = req.proto == model.ProtoOpenAIResponses
	task.LongCache = req.longCache
	task.CompletionWindow = req.window
	u, ok := taskUsage(task, raw)
	if parent != nil {
		task.Endpoint, task.AccountID, task.AccountName, task.Provider = parent.Endpoint, parent.AccountID, parent.AccountName, parent.Provider
		task.APIKeyIndex, task.APIKeyHash = parent.APIKeyIndex, parent.APIKeyHash
		task.RequestModel, task.UpstreamModel = parent.RequestModel, parent.UpstreamModel
	}
	switch taskAnswerFor(task, status, ok, u.TotalTokens) {
	case answerUsage:
		a.UsageStatus = model.UsageConfirmed
		a.PromptTokens, a.CompletionTokens = int64(u.PromptTokens), int64(u.CompletionTokens)
		if u.PromptTokensDetails != nil {
			req.log.CachedTokens = int64(u.PromptTokensDetails.CachedTokens)
		}
		if task.Native {
			setUsage(req, u, true, true)
			task.CacheWriteTokens, task.CacheWriteLongTokens, task.ServiceTier = int64(u.CacheWriteTokens), int64(u.CacheWriteLongTokens), u.ServiceTier
		}
		task.BillingState, task.BillUsageStatus = model.TaskBillingPendingLog, a.UsageStatus
		task.PromptTokens, task.CompletionTokens, task.CachedTokens = a.PromptTokens, a.CompletionTokens, req.log.CachedTokens
		task.BillRequestID = req.id
		req.settleTask = task
	case answerNoUsage:
		a.UsageStatus = model.UsageUnknown
		task.BillingState, task.BillUsageStatus, task.BillRequestID = model.TaskBillingPendingLog, model.UsageUnknown, req.id
		req.settleTask = task
	case answerFailed:
		a.UsageStatus = model.UsageNone
		task.BillingState = model.TaskBillingBilled
	default:
		a.UsageStatus = model.UsageNone // charged when the task reaches its terminal state
		next := time.Now().Add(firstTaskPoll)
		task.NextPollAt = &next
	}
	if req.settleTask != nil {
		g.priceCreationCharge(req, task)
	}
	if task.Native {
		req.streamTask = task
	}
	if !g.insertTask(task) {
		req.streamTask = nil
		req.settleTask = nil
		return ErrTaskStore
	}
	return nil
}

// TaskBillSnapshot is the priced charge frozen on a task settled at creation.
type TaskBillSnapshot struct {
	CostMicros int64           `json:"cost_micros"`
	CostKnown  bool            `json:"cost_known"`
	CostLedger string          `json:"cost_ledger"`
	BillMicros int64           `json:"bill_micros"`
	BillFactor float64         `json:"bill_factor"`
	Attempts   json.RawMessage `json:"attempts,omitempty"`
}

// priceCreationCharge prices the request now, while the task row is still unsaved, and
// freezes the result on it: the row and its charge are stored by one insert. finish then
// books the log with this pricing (req.priced) instead of pricing it again.
func (g *Gateway) priceCreationCharge(req *request, t *model.CustomTask) {
	g.priceAttempts(req)
	applyBill(req.log, req.factor)
	req.priced = true
	l := req.log
	attempts, err := json.Marshal(req.attempts)
	if err != nil {
		return
	}
	b, err := json.Marshal(TaskBillSnapshot{CostMicros: l.CostMicros, CostKnown: l.CostKnown, CostLedger: l.CostLedger,
		BillMicros: l.BillMicros, BillFactor: l.BillFactor, Attempts: attempts})
	if err == nil {
		t.BillSnapshot = model.JSON(b)
	}
}

// markCreationSettled marks a task settled on its creation request's log as billed,
// once that log is durable.
func (g *Gateway) markCreationSettled(t *model.CustomTask) {
	if t.ID == 0 {
		return // the binding was not stored
	}
	if err := g.db.Model(&model.CustomTask{}).Where("id = ? AND billing_state = ?", t.ID, model.TaskBillingPendingLog).
		Updates(map[string]any{"billing_state": model.TaskBillingBilled, "updated_at": time.Now()}).Error; err != nil {
		slog.Error("mark async task billed at creation", "task", t.ID, "err", err) // the reconciler finishes it
	}
}

func (g *Gateway) newTaskRecord(req *request, taskID, status string) *model.CustomTask {
	t := &model.CustomTask{
		UserID: req.principal.UserID, Username: req.principal.Username, APIKeyID: req.principal.KeyID, APIKeyName: req.principal.KeyName,
		Endpoint: req.endpointPath, TaskID: taskID,
		AccountID: req.log.AccountID, AccountName: req.log.AccountName, APIKeyIndex: req.usedKeyIdx, APIKeyHash: req.usedKeyHash, Provider: req.log.Provider,
		RequestModel: req.model, UpstreamModel: req.log.UpstreamModel, MappingModel: req.mappingModel, ServerVideo: req.serverVideo && req.isFile(),
		BillingState: model.TaskBillingPending, Status: status, BillFactor: req.factor,
	}
	if req.group != nil {
		t.GroupID, t.GroupName = req.group.ID, req.group.Name
	}
	return t
}

// insertTask stores a task binding and reports whether the task is bound: stored now,
// or already bound for this user (that row is kept as it is: overwriting it would lose
// that task's billing context). On false the caller withholds the task from the client.
func (g *Gateway) insertTask(t *model.CustomTask) bool {
	var saved bool
	g.logs.SQLiteWriter().Write(func() error { saved = g.insertTaskNow(t); return nil })
	return saved
}
func (g *Gateway) insertTaskNow(t *model.CustomTask) bool {
	err := g.db.Create(t).Error
	if err == nil {
		return true
	}
	if t.Native {
		// A duplicate ID is never permission to take over another key's binding.
		var old model.CustomTask
		if g.db.Where("user_id = ? AND endpoint = ? AND task_id = ?", t.UserID, t.Endpoint, t.TaskID).First(&old).Error != nil ||
			!old.Native || old.TaskID != t.TaskID || old.APIKeyID != t.APIKeyID || old.AccountID != t.AccountID || old.APIKeyHash != t.APIKeyHash || old.RequestModel != t.RequestModel || old.ServerVideo != t.ServerVideo {
			return false
		}
		*t = old
		return true
	}
	var n int64
	if cerr := g.db.Model(&model.CustomTask{}).Where("user_id = ? AND endpoint = ? AND task_id = ?", t.UserID, t.Endpoint, t.TaskID).
		Count(&n).Error; cerr == nil && n > 0 {
		slog.Error("async task id already bound for this user; keeping the existing binding",
			"user_id", t.UserID, "endpoint", t.Endpoint, "task_id", t.TaskID, "new_account_id", t.AccountID)
		return true
	}
	// The upstream task exists but is withheld from the client; its ID is logged for the
	// operator (the upstream may still charge the account for it).
	slog.Error("store async task binding; task withheld from the client", "user_id", t.UserID, "endpoint", t.Endpoint,
		"task_id", t.TaskID, "account", t.AccountName, "err", err)
	return false
}

// ---- follow-up calls ----

// handleCustomTask relays GET / DELETE /v1<endpoint>/{id}[/<sub>] and
// POST /v1<endpoint>/{id}/<sub> to the account that created the task, for its owner only.
func (g *Gateway) handleCustomTask(req *request, endpoint, taskID, subpath string) {
	p, e := g.authenticate(req.r)
	if e != nil {
		g.fail(req, e)
		return
	}
	req.principal = p
	req.snap = g.snap.get()
	grp := resolveGroup(req.snap, p.GroupID)
	if grp == nil {
		g.fail(req, ErrGroupDisabled)
		return
	}
	req.group = grp
	// A derived task (remix and similar) is billed at the caller's coefficient now, like
	// a creation; polls, downloads and cancels charge nothing.
	req.factor = EffectiveFactor(p.UserFactor, grp.BillingFactor)
	op := g.settings.Get().Operation
	req.limits = quotaLimits{
		GroupTokens: grp.TokenQuota, GroupMoney: grp.MoneyQuota, UserTokens: p.UserTokenQuota, UserMoney: p.UserMoneyQuota,
		EnforcesMoney: op.BalanceEnabled || op.Window5hMoneyMicros > 0 || op.Window24hMoneyMicros > 0,
	}
	g.activeUsers.touch(p.UserID)
	g.keys.touch(p.KeyID)

	var task model.CustomTask
	if err := g.db.Where("user_id = ? AND endpoint = ? AND task_id = ?", p.UserID, endpoint, taskID).First(&task).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			g.fail(req, ErrEndpointNotFound) // another tenant's task looks exactly like none
			return
		}
		slog.Error("look up async task", "user_id", p.UserID, "endpoint", endpoint, "err", err)
		g.fail(req, ErrTaskStore)
		return
	}
	if task.Native != (req.proto == model.ProtoOpenAIResponses) || (task.Native && (task.APIKeyID != p.KeyID || task.TaskID != taskID)) {
		g.fail(req, ErrEndpointNotFound)
		return
	}
	if task.Native && req.r.Method == http.MethodDelete && task.BillingState != model.TaskBillingBilled {
		g.fail(req, newErr(409, "response_unsettled", "Cancel or retrieve the response before deleting it"))
		return
	}
	req.model = task.RequestModel
	req.log.RequestModel, req.log.UpstreamModel = task.RequestModel, task.UpstreamModel
	req.log.AccountID, req.log.AccountName, req.log.Provider = task.AccountID, task.AccountName, task.Provider
	req.log.UpstreamProtocol = req.proto

	if p.KeyModels != nil && !p.KeyModels[task.RequestModel] {
		g.fail(req, ErrKeyModelDenied)
		return
	}
	if grp.Allowed != nil && !grp.Allowed[task.RequestModel] {
		if mg := req.snap.GroupByName(task.RequestModel); mg == nil || !grp.ModelGroupNames[mg.Name] {
			g.fail(req, ErrModelNotAllowed)
			return
		}
	}
	if e := g.rates.admitPair(
		"k:"+strconv.FormatUint(uint64(p.KeyID), 10), p.KeyRPM, p.KeyTPM,
		"g:"+strconv.FormatUint(uint64(grp.ID), 10), grp.RequestsPerMinute, grp.TokensPerMinute,
	); e != nil {
		req.w.Header().Set("Retry-After", "5")
		g.fail(req, e)
		return
	}

	var body []byte
	contentType := ""
	if req.r.Method == http.MethodPost {
		if e := g.readBody(req); e != nil {
			g.fail(req, e)
			return
		}
		body, contentType = req.body, req.r.Header.Get("Content-Type")
		var e *GatewayError
		if body, e = taskActionBody(body, contentType, &task); e != nil {
			g.fail(req, e)
			return
		}
		if !isCancelSubpath(subpath) {
			// remix and similar actions start new upstream work: the same monthly caps,
			// balance/window guards, price requirement and in-flight cap as a creation.
			if e := g.quota.check(grp.ID, p.UserID, req.limits); e != nil {
				g.fail(req, e)
				return
			}
			if op.BalanceEnabled {
				if e := g.balance.check(p.UserID); e != nil {
					g.fail(req, e)
					return
				}
			}
			if op.Window5hMoneyMicros > 0 || op.Window24hMoneyMicros > 0 {
				if e := g.windows.check(p.UserID, op.Window5hMoneyMicros, op.Window24hMoneyMicros); e != nil {
					g.fail(req, e)
					return
				}
			}
			if req.limits.money() && !g.priced(task.Provider, task.UpstreamModel) {
				g.fail(req, ErrUnpricedModel)
				return
			}
			if e := g.checkAsyncInflightLimit(p.UserID); e != nil {
				g.fail(req, e)
				return
			}
			if !g.ledgerWritable() {
				g.fail(req, ErrLedgerUnavailable)
				return
			}
		}
	}

	release, e := g.acquire(req)
	if e != nil {
		g.fail(req, e)
		return
	}
	defer release()

	up, ok := req.snap.Accounts[task.AccountID]
	if !ok || !supportsTask(up, &task) {
		// Never another account: the task exists only where it was created.
		g.fail(req, ErrNoUpstream)
		return
	}
	if task.ServerVideo && req.r.Method == http.MethodGet {
		if subpath != "" || expiredVideo(&task) {
			g.fail(req, ErrEndpointNotFound)
			return
		}
		req.w.Header().Set("Content-Type", "application/json")
		_, err := req.w.Write(task.FileMetadata)
		g.finishTaskCall(req, 200, err)
		return
	}
	ctr := g.accounts.get(up.ID)
	if !ctr.tryAcquire(int64(up.MaxConcurrency)) {
		g.fail(req, ErrAccountBusy)
		return
	}
	defer ctr.release()

	// No overall timeout: downloads of large results (.glb, .mp4) must not be cut. The
	// transport bounds the wait for headers and an idle reader bounds stalls.
	ctx, cancel := context.WithCancel(req.r.Context())
	defer cancel()
	rec := attemptRecord{AccountID: up.ID, AccountName: up.Name, Provider: up.Provider, Protocol: req.proto,
		Model: task.UpstreamModel, UsageStatus: model.UsageNone}
	t0 := time.Now()
	stream := task.Native && endpoint == responsesPath && req.r.Method == http.MethodGet && req.r.URL.Query().Get("stream") == "true"
	req.log.Stream = stream
	resp, err := g.waitHeaders(req, stream, func() (*http.Response, error) {
		return g.taskRequest(ctx, up, &task, req.r.Method, subpath, req.r.URL.RawQuery, body, contentType, req.r.Header)
	})
	rec.LatencyMs = time.Since(t0).Milliseconds()
	if err != nil {
		req.log.UpstreamLatencyMs = rec.LatencyMs
		req.log.FailureStage = "wait_headers"
		rec.Error = err.Error()
		req.attempts = append(req.attempts, rec)
		if req.r.Context().Err() != nil {
			req.wrote = true
			req.log.Result, req.log.StatusCode, req.log.Error = "client_error", 499, "client disconnected"
			g.finish(req)
			return
		}
		g.health.fail(up.ID, g.cooldown(), err.Error())
		g.fail(req, newErr(502, "upstream_failed", "Upstream request failed: "+truncate(err.Error(), 300)))
		return
	}
	defer resp.Body.Close()
	rec.StatusCode = resp.StatusCode
	req.attempts = append(req.attempts, rec)
	if resp.StatusCode >= 500 {
		// Business 4xx (task gone, cannot cancel) never cools the account.
		g.health.fail(up.ID, g.cooldown(), "task call: "+resp.Status)
	}

	var rbody io.ReadCloser = resp.Body
	if idle := g.settings.Get().Performance.StreamIdleTimeout; idle > 0 {
		ir := newIdleReader(resp.Body, time.Duration(idle)*time.Second, cancel)
		defer ir.Close()
		rbody = ir
	}
	br := bufio.NewReader(rbody)
	w := req.w
	g.setUpstreamHeaders(w, up, task.UpstreamModel, req.proto)
	if resp.StatusCode == http.StatusTooManyRequests {
		if ra := resp.Header.Get("Retry-After"); ra != "" {
			w.Header().Set("Retry-After", ra)
		}
	}

	if task.Native && endpoint == responsesPath && req.r.Method == http.MethodGet && subpath == "" && resp.StatusCode == 200 && strings.HasPrefix(strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type"))), "text/event-stream") {
		req.log.Stream = true
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(200)
		flush := func() {
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}
		flush()
		var dst io.Writer = w
		if sec := g.settings.Get().Performance.SSEKeepaliveSec; sec > 0 {
			kw := newKeepaliveWriter(w, flush, time.Duration(sec)*time.Second)
			defer kw.Close()
			dst, flush = kw, kw.Flush
		}
		dst = &firstContentWriter{w: dst, proto: req.proto, onFirst: func() { req.log.FirstContentMs = max(1, time.Since(req.start).Milliseconds()) }}
		in := &streamInput{Reader: br, req: req}
		out := &streamOutput{dst: dst, input: in, cancel: cancel}
		_, _, streamErr := passthroughStream(in, out, func() {
			if !out.failed {
				flush()
			}
		}, req.proto, false, func(raw []byte) error {
			if task.BillingState == model.TaskBillingPending || task.BillingState == model.TaskBillingAbandoned {
				g.trySettleAsyncTask(&task, raw)
			}
			return nil
		})
		req.log.UpstreamLatencyMs = time.Since(t0).Milliseconds()
		if streamErr != nil || out.failed {
			req.log.FailureStage = req.streamFailureStage()
		}
		if out.failed {
			req.wrote = true
			g.fail(req, newErr(499, "client_disconnected", "client disconnected"))
			return
		}
		g.finishTaskCall(req, 200, streamErr)
		return
	}
	if task.Native && req.r.Method == http.MethodDelete && ((resp.StatusCode >= 200 && resp.StatusCode < 300) || resp.StatusCode == 404) {
		if err := g.db.Delete(&task).Error; err != nil {
			g.fail(req, ErrTaskStore)
			return
		}
	}
	// Apply the same policy to polling, cancellation and file downloads.
	// Keep the delete/404 cleanup above even when the client error is redacted.
	if resp.StatusCode >= 400 && g.settings.Get().Operation.PublicMode {
		raw, _ := io.ReadAll(io.LimitReader(br, 64<<10))
		req.log.UpstreamLatencyMs = time.Since(t0).Milliseconds()
		writeErrorProto(w, req.proto, publicRejection(resp.StatusCode, raw))
		g.finishTaskCall(req, resp.StatusCode, nil)
		return
	}
	if !(task.Native && subpath == "/content") && looksJSON(resp.Header.Get("Content-Type"), br) {
		raw, rerr := io.ReadAll(io.LimitReader(br, maxTaskJSONBytes))
		req.log.UpstreamLatencyMs = time.Since(t0).Milliseconds()
		if rerr != nil {
			g.fail(req, newErr(502, "upstream_read_failed", "Failed reading upstream response: "+rerr.Error()))
			return
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			switch {
			case task.Native:
				if endpoint == responsesPath && (subpath == "" && req.r.Method == http.MethodGet || subpath == "/cancel") {
					g.trySettleAsyncTask(&task, raw)
				}
			case req.r.Method == http.MethodGet && subpath == "":
				g.trySettleAsyncTask(&task, raw)
			case req.r.Method == http.MethodPost && subpath != "":
				// remix-style actions answer with a new task: bind it before the client
				// can poll it.
				// An answer that is already terminal is charged on this request's log.
				if newID := extractAsyncTaskID(raw); newID != "" && newID != task.TaskID {
					if e := g.bindTask(req, newID, raw, &task); e != nil {
						g.fail(req, e) // never hand out a task that is not billed
						return
					}
				}
			}
		}
		ct := resp.Header.Get("Content-Type")
		if ct == "" {
			ct = "application/json"
		}
		w.Header().Set("Content-Type", ct)
		w.WriteHeader(resp.StatusCode)
		var werr error
		if len(raw) > 0 {
			_, werr = w.Write(raw)
		}
		g.finishTaskCall(req, resp.StatusCode, werr)
		return
	}

	// Binary results, redirects and empty answers are streamed through untouched.
	for _, h := range []string{"Content-Type", "Content-Disposition", "Content-Length", "Location", "Accept-Ranges",
		"Content-Range", "ETag", "Last-Modified", "Cache-Control"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	flusher, _ := w.(http.Flusher)
	if flusher != nil {
		flusher.Flush()
	}
	_, cerr := io.Copy(w, br)
	req.log.UpstreamLatencyMs = time.Since(t0).Milliseconds()
	g.finishTaskCall(req, resp.StatusCode, cerr)
}

// taskActionBody screens and adapts the body of a POST sub-action: callback fields are
// refused (JSON or multipart) and a JSON "model" naming the task's model is rewritten to
// the upstream name. Anything else is forwarded as sent.
func taskActionBody(body []byte, contentType string, task *model.CustomTask) ([]byte, *GatewayError) {
	if len(bytes.TrimSpace(body)) == 0 {
		return body, nil
	}
	if isMultipart(contentType) {
		f, err := parseMultipart(body, contentType)
		if err != nil {
			return nil, newErr(400, "invalid_body", "Could not parse multipart form: "+err.Error())
		}
		return body, rejectCallbackFields(nil, f)
	}
	var raw map[string]json.RawMessage
	if json.Unmarshal(body, &raw) != nil || raw == nil {
		return body, nil
	}
	if e := rejectCallbackFields(raw, nil); e != nil {
		return nil, e
	}
	var m string
	if json.Unmarshal(raw["model"], &m) == nil && m == task.RequestModel && task.UpstreamModel != "" && task.UpstreamModel != m {
		raw["model"], _ = json.Marshal(task.UpstreamModel)
		if b, err := json.Marshal(raw); err == nil {
			return b, nil
		}
	}
	return body, nil
}

// looksJSON decides whether an answer is JSON: by media type, or, when the upstream sent
// none or a generic text type (some servers label JSON text/plain), by its first
// non-blank byte.
func looksJSON(contentType string, br *bufio.Reader) bool {
	if contentType != "" {
		mt, _, err := mime.ParseMediaType(contentType)
		if err != nil {
			return false
		}
		if mt == "application/json" || strings.HasSuffix(mt, "+json") {
			return true
		}
		if mt != "text/plain" {
			return false
		}
	}
	for i := 1; i <= 64; i++ {
		b, _ := br.Peek(i)
		if len(b) < i {
			return false
		}
		switch b[i-1] {
		case ' ', '\t', '\r', '\n':
		case '{', '[':
			return true
		default:
			return false
		}
	}
	return false
}

func (g *Gateway) finishTaskCall(req *request, status int, writeErr error) {
	req.wrote = true
	req.log.StatusCode = status
	switch {
	case writeErr != nil && req.r.Context().Err() != nil:
		req.log.Result, req.log.StatusCode, req.log.Error = "client_error", 499, "client disconnected"
	case writeErr != nil:
		// The client is still there, so the copy broke on the upstream side (reset,
		// idle timeout): the answer was cut short and must not read as a success.
		req.log.Result, req.log.Error = "upstream_error", truncate(writeErr.Error(), 500)
	case status >= 500:
		req.log.Result = "upstream_error"
	case status >= 400:
		req.log.Result = "client_error"
	default:
		req.log.Result = "success"
	}
	g.finish(req)
}

func (g *Gateway) cooldown() time.Duration {
	if cd := time.Duration(g.settings.Get().Performance.CooldownSec) * time.Second; cd > 0 {
		return cd
	}
	return 60 * time.Second
}

// taskRequest sends one call about a task to the account that created it:
// <base_url><endpoint>/<id>[<sub>][?query]. The client's Content-Type (with a body),
// Accept and Range headers are forwarded; credentials come from the account.
func (g *Gateway) taskRequest(ctx context.Context, up *Upstream, task *model.CustomTask, method, subpath, rawQuery string,
	body []byte, contentType string, client http.Header) (*http.Response, error) {
	target := up.BaseURL + task.Endpoint + "/" + url.PathEscape(task.TaskID) + escapeSubpath(subpath)
	if rawQuery != "" {
		target += "?" + rawQuery
	}
	var rd io.Reader
	if len(body) > 0 {
		rd = bytes.NewReader(body)
	}
	r, err := http.NewRequestWithContext(ctx, method, target, rd)
	if err != nil {
		return nil, err
	}
	if len(body) > 0 {
		if contentType == "" {
			contentType = "application/json"
		}
		r.Header.Set("Content-Type", contentType)
	}
	apiKey := up.resolveTaskKey(task.APIKeyHash, task.APIKeyIndex)
	if task.Native {
		var found bool
		apiKey, _, _, found = up.nativeKey(task)
		if !found {
			return nil, errors.New("original API key is no longer configured")
		}
	}
	r.Header.Set("User-Agent", "yzapi-gateway/1.0")
	if up.AuthHeader == "x-api-key" {
		r.Header.Set("x-api-key", apiKey)
	}
	r.Header.Set("Authorization", "Bearer "+apiKey)
	accept := "*/*"
	if client != nil {
		if a := client.Get("Accept"); a != "" {
			accept = a
		}
		if rg := client.Get("Range"); rg != "" {
			r.Header.Set("Range", rg)
		}
	}
	r.Header.Set("Accept", accept)
	return g.clientForProxy(up.ProxyURL).Do(r)
}

// ---- exactly-once settlement ----

var settleableStates = []string{model.TaskBillingPending, model.TaskBillingAbandoned}

// trySettleAsyncTask examines a 2xx JSON answer about a task (client query or
// reconciler) and, at a terminal state, claims the charge: one atomic UPDATE moves the
// row from pending / abandoned to pending_log with the usage frozen in it, and only the
// winner writes the settlement log. Non-terminal answers only refresh the status.
func (g *Gateway) trySettleAsyncTask(task *model.CustomTask, raw []byte) {
	status := extractAsyncTaskStatus(raw)
	if task.Native && extractAsyncTaskID(raw) != task.TaskID {
		return
	}
	u, ok := taskUsage(task, raw)
	now := time.Now()
	ans := taskAnswerFor(task, status, ok, u.TotalTokens)
	if ans == answerRunning {
		if status != "" && status != task.Status {
			g.db.Model(&model.CustomTask{}).Where("id = ? AND billing_state IN ?", task.ID, settleableStates).
				Updates(map[string]any{"status": status, "updated_at": now})
			task.Status = status
		}
		return
	}
	billID := "task-" + strconv.FormatUint(uint64(task.ID), 10)
	upd := map[string]any{"status": status, "next_poll_at": nil, "updated_at": now}
	switch ans {
	case answerUsage:
		if task.Native {
			upd["cache_write_tokens"], upd["cache_write_long_tokens"], upd["service_tier"] = u.CacheWriteTokens, u.CacheWriteLongTokens, u.ServiceTier
		}
		cached := int64(0)
		if u.PromptTokensDetails != nil {
			cached = int64(u.PromptTokensDetails.CachedTokens)
		}
		upd["billing_state"], upd["bill_request_id"], upd["bill_usage_status"] = model.TaskBillingPendingLog, billID, model.UsageConfirmed
		if u.Partial {
			upd["bill_usage_status"] = model.UsagePartial
		}
		upd["prompt_tokens"], upd["completion_tokens"], upd["cached_tokens"] = int64(u.PromptTokens), int64(u.CompletionTokens), cached
	case answerNoUsage:
		upd["billing_state"], upd["bill_request_id"], upd["bill_usage_status"] = model.TaskBillingPendingLog, billID, model.UsageUnknown
		upd["prompt_tokens"], upd["completion_tokens"], upd["cached_tokens"] = int64(0), int64(0), int64(0)
	default: // failed / cancelled without consumption: nothing to charge
		upd["billing_state"] = model.TaskBillingBilled
	}
	res := g.db.Model(&model.CustomTask{}).Where("id = ? AND billing_state IN ?", task.ID, settleableStates).Updates(upd)
	if res.Error != nil {
		// Left pending: the next query or the reconciler retries the claim.
		slog.Error("claim async task settlement", "task", task.ID, "err", res.Error)
		return
	}
	if res.RowsAffected != 1 {
		return // already settled by a concurrent query, another instance or the reconciler
	}
	if upd["billing_state"] != model.TaskBillingPendingLog {
		task.BillingState = model.TaskBillingBilled
		return
	}
	var claimed model.CustomTask
	if err := g.db.First(&claimed, task.ID).Error; err != nil {
		// The claim is committed; the reconciler's pending_log pass writes the log.
		slog.Error("reload claimed async task", "task", task.ID, "err", err)
		return
	}
	*task = claimed
	g.recordTaskBilling(task)
}

// recordTaskBilling writes the settlement CallLog of a task in pending_log and marks it
// billed. The log's RequestID is the task's BillRequestID, unique in call_logs, so a
// repeated attempt (after a crash between the log and the state change) can never
// charge twice; when the log already exists the in-memory quota is not added again.
//
// Accepted residual: if the database stalls committing the journal for longer than the
// reconciler's 30 s grace while marking billed also failed, the reconciler records the
// log a second time. call_logs keeps one row (unique request_id), but the in-memory
// quota counter is added twice until the month rolls over (refresh never lowers it).
func (g *Gateway) recordTaskBilling(task *model.CustomTask) {
	if task.BillRequestID == "" {
		task.BillRequestID = "task-" + strconv.FormatUint(uint64(task.ID), 10)
	}
	var exists int64
	if err := g.db.Model(&model.CallLog{}).Where("request_id = ?", task.BillRequestID).Count(&exists).Error; err != nil {
		slog.Error("check async task settlement log", "task", task.ID, "err", err)
		return
	}
	if exists == 0 && g.logs.HasPending(task.BillRequestID) {
		// Recorded earlier but held in memory only (journal unwritable): stay in
		// pending_log until it is committed; recording again would charge the quota twice.
		return
	}
	if exists == 0 {
		usage := task.BillUsageStatus
		if usage == "" {
			usage = model.UsageConfirmed
		}
		now := time.Now()
		l := &model.CallLog{
			RequestID: task.BillRequestID, CreatedAt: now,
			UserID: task.UserID, Username: task.Username, APIKeyID: task.APIKeyID, APIKeyName: task.APIKeyName,
			GroupID: task.GroupID, GroupName: task.GroupName,
			AccountID: task.AccountID, AccountName: task.AccountName, Provider: task.Provider,
			RequestModel: task.RequestModel, UpstreamModel: task.UpstreamModel,
			APIType: model.TypeCustom, ClientProtocol: model.ProtoCustomJSON, UpstreamProtocol: model.ProtoCustomJSON,
			CachedTokens: task.CachedTokens, Result: "success", StatusCode: http.StatusOK,
			Client: "async-task",
		}
		attempt := attemptRecord{AccountID: task.AccountID, AccountName: task.AccountName, Provider: task.Provider,
			Protocol: model.ProtoCustomJSON, Model: task.UpstreamModel, StatusCode: http.StatusOK, UsageStatus: usage}
		if task.Native {
			l.APIType, l.ClientProtocol, l.UpstreamProtocol = model.TypeText, model.ProtoOpenAIResponses, model.ProtoOpenAIResponses
			l.CacheWriteTokens = task.CacheWriteTokens
			attempt.CompletionWindow = task.CompletionWindow
			attempt.Protocol, attempt.CacheWriteTokens, attempt.CacheWriteLongTokens, attempt.ServiceTier = model.ProtoOpenAIResponses, task.CacheWriteTokens, task.CacheWriteLongTokens, task.ServiceTier
		}
		if usage == model.UsageConfirmed || usage == model.UsagePartial {
			attempt.PromptTokens, attempt.CompletionTokens = task.PromptTokens, task.CompletionTokens
		}
		r := &request{log: l, attempts: []attemptRecord{attempt}}
		l.UsageStatus, l.PromptTokens, l.CompletionTokens = usageFromAttempts(r.attempts)
		l.TotalTokens = l.PromptTokens + l.CompletionTokens
		l.TokensKnown = l.UsageStatus == model.UsageConfirmed
		var snap *TaskBillSnapshot // an empty column reads back as "null": no snapshot
		if len(task.BillSnapshot) > 0 && json.Unmarshal(task.BillSnapshot, &snap) == nil && snap != nil {
			// Settled at creation and its log was lost: charge what that log charged.
			l.CostMicros, l.CostKnown, l.CostLedger = snap.CostMicros, snap.CostKnown, snap.CostLedger
			l.BillMicros, l.BillFactor = snap.BillMicros, snap.BillFactor
			l.Attempts = model.JSON(snap.Attempts)
		} else {
			g.priceAttempts(r)
			applyBill(l, task.BillFactor)
			if b, err := json.Marshal(r.attempts); err == nil {
				l.Attempts = model.JSON(b)
			}
		}
		g.quota.add(task.GroupID, task.UserID, l.TotalTokens, l.BillMicros)
		if l.BillMicros > 0 && task.UserID > 0 {
			op := g.settings.Get().Operation
			if op.BalanceEnabled {
				l.PrepaidDebit = true
				g.balance.debit(task.UserID, l.RequestID, l.BillMicros)
			}
			if op.PublicMode || op.BalanceEnabled || op.Window5hMoneyMicros > 0 || op.Window24hMoneyMicros > 0 {
				g.windows.add(task.UserID, l.BillMicros)
			}
		}
		if l.TotalTokens > 0 {
			g.rates.addTokens("g:"+strconv.FormatUint(uint64(task.GroupID), 10), l.TotalTokens)
			g.rates.addTokens("k:"+strconv.FormatUint(uint64(task.APIKeyID), 10), l.TotalTokens)
			g.Metrics.Tokens.With(metrics.Label("kind", "prompt")).Add(l.PromptTokens)
			g.Metrics.Tokens.With(metrics.Label("kind", "completion")).Add(l.CompletionTokens)
			g.Metrics.Tokens.With(metrics.Label("kind", "cached")).Add(l.CachedTokens)
		}
		if !g.logs.RecordDurable(l) {
			// Not durable yet: the task stays in pending_log. If the record is committed
			// from memory the reconciler finds it and marks the task billed; if the process
			// exits first, the reconciler records it again after the restart.
			slog.Warn("async task settlement not durable yet; task stays pending_log", "task", task.ID)
			return
		}
	}
	if err := g.db.Model(&model.CustomTask{}).Where("id = ? AND billing_state = ?", task.ID, model.TaskBillingPendingLog).
		Updates(map[string]any{"billing_state": model.TaskBillingBilled, "updated_at": time.Now()}).Error; err != nil {
		// The reconciler finds the row in pending_log, sees the log and finishes here.
		slog.Error("mark async task billed", "task", task.ID, "err", err)
		return
	}
	task.BillingState = model.TaskBillingBilled
}

// Sync bindings are inserted as billed without a separate settlement log.
// Background jobs retain their bill request ID even after settlement. A failed
// or canceled job without usage can leave the same row as a sync response.
func responseBindingBlocked(t *model.CustomTask, features []string) bool {
	storageOff := slices.Contains(features, "-storage")
	backgroundOff := slices.Contains(features, "-background")
	switch {
	case t.BillRequestID != "" || t.PollAttempts > 0 || t.NextPollAt != nil ||
		t.BillingState == model.TaskBillingPending || t.BillingState == model.TaskBillingPendingLog || t.BillingState == model.TaskBillingAbandoned:
		return backgroundOff
	case t.BillingState == model.TaskBillingBilled && !isFailureTerminalStatus(t.Status):
		return storageOff
	default:
		return storageOff && backgroundOff
	}
}

func supportsTask(up *Upstream, t *model.CustomTask) bool {
	if !t.Native {
		return up.HasProtocol(model.ProtoCustomJSON) && up.AsyncEndpoints[t.Endpoint]
	}
	name := t.MappingModel
	if name == "" {
		name = t.RequestModel
	}
	// Staged videos support metadata and cleanup even after disabling new
	// uploads. The original account, credential and protocol still must match.
	// A temporary probe conflict must not orphan an existing binding.
	enabled := func(f string) bool {
		return ResolveResponseFeature(up.ResponsesMode, up.ResponsesFeatures, up.MappingFeatures[name], f, up.ResponseCatalog(name)).Enabled
	}
	if t.Endpoint == filesPath && !t.ServerVideo && !enabled("files") || t.Endpoint == responsesPath && !enabled("storage") && !enabled("background") {
		// A previously bound resource outlives its catalog cache (including
		// a restart). Allow follow-up on the same inherited mapping only.
		// Explicit restrictions still take precedence over the binding.
		features := up.MappingFeatures[name]
		if _, mapped := up.Mappings[name]; !mapped || up.Type != model.TypeText || up.HasProtocol(model.ProtoCustomJSON) ||
			up.mapModel(name) != t.UpstreamModel || !InheritsResponseFeatures(features) || len(up.ResponsesFeatures) != 0 {
			return false
		}
		if t.Endpoint == filesPath && slices.Contains(features, "-files") ||
			t.Endpoint == responsesPath && responseBindingBlocked(t, features) {
			return false
		}
	}
	_, _, _, found := up.nativeKey(t)
	return found && up.HasProtocol(model.ProtoOpenAIResponses)
}

func taskUsage(t *model.CustomTask, raw []byte) (convert.Usage, bool) {
	if !t.Native {
		return usageFromAsyncJSON(raw)
	}
	u, ok := usageFromJSON(model.ProtoOpenAIResponses, raw)
	if u.TotalTokens == 0 || u.Partial {
		u.TotalTokens = u.PromptTokens + u.CompletionTokens
	}
	if t.LongCache && !u.CacheWriteSplit {
		u.CacheWriteLongTokens = u.CacheWriteTokens
	}
	return u, ok
}

func taskAnswerFor(t *model.CustomTask, status string, known bool, total int) taskAnswer {
	if t.Native && status == "incomplete" {
		status = "completed"
	}
	return classifyTaskAnswer(status, known, total)
}
