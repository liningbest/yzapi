package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"yzapi/internal/model"
)

// Compatibility endpoints for the long tail of coding clients: Anthropic token
// counting, single-model lookup and CORS preflight. Everything here is best-effort
// and must never break the main data-plane paths.

// HandleCountTokens serves POST /v1/messages/count_tokens. When an Anthropic-protocol
// account can serve the model the request is forwarded verbatim (with the mapped
// model), otherwise a size-based estimate is returned so clients that require the
// endpoint (Claude Code's context meter) keep working.
func (g *Gateway) HandleCountTokens(w http.ResponseWriter, r *http.Request) {
	// Same front half as a generation request: auth, body limit and memory budget,
	// model resolution, group authorisation (incl. model groups), then the same
	// concurrency slots. Counting must not be a way around the data-plane limits.
	req := g.newRequest(w, r, model.ProtoAnthropicMessages)
	defer g.releaseBudget(req)
	if e := g.prepare(req); e != nil {
		writeError(w, true, e)
		return
	}
	release, e := g.acquire(req)
	if e != nil {
		writeError(w, true, e)
		return
	}
	defer release()
	cands := []string{req.model}
	if mg := req.snap.GroupByName(req.model); mg != nil {
		cands = mg.Models
	}
	for _, cand := range cands {
		ups := req.snap.UpstreamsFor(cand)
		if len(ups) == 0 {
			ups = req.snap.PassthroughFor(model.TypeText)
		}
		for _, up := range ups {
			if !up.HasProtocol(model.ProtoAnthropicMessages) {
				continue
			}
			// Same per-account slot as a generation request: a full account is skipped,
			// never sent one more request. Check slot before claiming any half-open probe.
			ctr := g.accounts.get(up.ID)
			if !ctr.tryAcquire(int64(up.MaxConcurrency)) {
				continue
			}
			if !g.health.available(up.ID) {
				ctr.release()
				continue
			}
			served := func() bool {
				defer ctr.release()
				probing := g.health.isProbing(up.ID)
				settled := false
				defer func() {
					if probing && !settled {
						g.health.abortProbe(up.ID)
					}
				}()
				out, _ := spliceSameProtoBody(req.body, &req.scan, up.mapModel(cand), false)
				ok := g.proxyCountTokens(w, req, up, out)
				if ok {
					g.health.ok(up.ID)
					settled = true
				}
				return ok
			}()
			if served {
				return
			}
		}
	}
	// No Anthropic upstream: a rough size-based estimate (not a metered value) keeps
	// clients functional and is labelled as such.
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Token-Count-Estimated", "true")
	_ = json.NewEncoder(w).Encode(map[string]any{"input_tokens": req.inputSize() / 4})
}

func (g *Gateway) proxyCountTokens(w http.ResponseWriter, original *request, up *Upstream, body []byte) bool {
	r := original.r
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, up.BaseURL+"/messages/count_tokens", bytes.NewReader(body))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", up.APIKey)
	req.Header.Set("Authorization", "Bearer "+up.APIKey)
	ver := r.Header.Get("anthropic-version")
	if ver == "" {
		ver = "2023-06-01"
	}
	req.Header.Set("anthropic-version", ver)
	if b := r.Header.Get("anthropic-beta"); b != "" {
		req.Header.Set("anthropic-beta", b)
	}
	if original.images != nil && original.images.attach(req, body, false) != nil {
		return false
	}
	resp, err := g.client.Load().Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil || resp.StatusCode >= 500 || resp.StatusCode == 404 {
		return false // try the next account / fall back to the estimate
	}
	if resp.StatusCode >= 400 && g.settings.Get().Operation.PublicMode {
		writeErrorProto(w, model.ProtoAnthropicMessages, publicRejection(resp.StatusCode, out))
		return true
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(out)
	return true
}

// HandleModel serves GET /v1/models/{id} in the OpenAI shape.
func (g *Gateway) HandleModel(w http.ResponseWriter, r *http.Request) {
	p, e := g.authenticate(r)
	if e != nil {
		writeError(w, false, e)
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/v1/models/")
	snap := g.snap.get()
	grp := resolveGroup(snap, p.GroupID)
	if grp == nil {
		writeError(w, false, ErrGroupDisabled)
		return
	}
	canonical, typ, st := snap.ResolveDetail(id, "")
	if st == ResolveAmbiguous {
		writeError(w, false, newErr(400, "model_ambiguous", "Model '"+id+"' matches more than one configured model"))
		return
	}
	if st != ResolveFound || (grp.Allowed != nil && !grp.Allowed[canonical] && !grp.ModelGroupNames[canonical]) || (p.KeyModels != nil && !p.KeyModels[canonical]) {
		writeError(w, false, ErrModelNotFound)
		return
	}
	for _, mi := range snap.Models {
		if mi.Name == canonical {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "private, no-store")
			entry := g.visibleModelEntry(mi, snap.BuiltAt)
			addReasoningFields(entry, mi, snap, grp, r.URL.Query().Get("client_version"))
			if r.Header.Get("Anthropic-Version") != "" {
				addMessagesThinking(entry, mi, snap, grp, g.settings.Get().Basic.ProtocolConversion)
			}
			_ = json.NewEncoder(w).Encode(entry)
			return
		}
	}
	// Pass-through name: report it with the type of the account that would serve it.
	w.Header().Set("Content-Type", "application/json")
	entry := modelEntry(ModelInfo{Name: canonical, Type: typ, Kind: "model"}, snap.BuiltAt)
	if r.Header.Get("Anthropic-Version") != "" {
		entry["lifecycle"] = "active"
	}
	_ = json.NewEncoder(w).Encode(entry)
}

// modelEntry carries both OpenAI (object/created/owned_by) and Anthropic
// (type="model"/display_name/created_at) fields so either SDK's model listing parses
// it. The gateway's own category (text / embedding / image) is exposed as model_type.
func (g *Gateway) visibleModelEntry(mi ModelInfo, at time.Time) map[string]any {
	if g.settings.Get().Operation.HideUpstream() {
		mi.Provider = ""
	}
	return modelEntry(mi, at)
}

func modelEntry(mi ModelInfo, at time.Time) map[string]any {
	owner := mi.Provider
	if owner == "" {
		owner = "yzapi"
	}
	return map[string]any{
		"id": mi.Name, "object": "model", "created": at.Unix(), "owned_by": owner,
		"type": "model", "display_name": mi.Name, "created_at": at.UTC().Format(time.RFC3339),
		"model_type": mi.Type, "kind": mi.Kind,
	}
}

// CORS lets browser-based clients (web IDEs, playgrounds) call the data plane directly.
// Credentials are bearer keys in headers, so a wildcard origin does not widen access.
func CORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if origin := r.Header.Get("Origin"); origin != "" {
			h := w.Header()
			h.Set("Access-Control-Allow-Origin", "*")
			h.Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
			h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, x-api-key, api-key, x-goog-api-key, anthropic-version, anthropic-beta, OpenAI-Beta, OpenAI-Organization, OpenAI-Project, X-YZ-Model, X-YZ-Mode, X-Requested-With")
			h.Set("Access-Control-Expose-Headers", "X-Request-Id, Retry-After, X-Token-Count-Estimated, X-YZ-Continuation, X-YZ-Sampled-Frames")
			h.Set("Access-Control-Max-Age", "600")
			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}
