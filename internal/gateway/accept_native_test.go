package gateway

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"yzapi/internal/crypto"
	"yzapi/internal/model"
)

func TestReviewCompatChat(t *testing.T) {
	up := jsonUpstream(200, `{"model":"m","choices":[{"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}]}`)
	defer up.Close()
	e := newE2E(t, up.URL)
	for _, fields := range []string{`"input":"hi","tools":[{"type":"web_search"}]`, `"input":"hi","tools":[{"type":"custom","name":"apply_patch"}]`, `"input":"hi","prompt_cache_options":{"ttl":"12h"}`, `"input":[{"role":"user","content":[{"type":"input_file","file_data":"abc"}]}]`} {
		t.Run(fields, func(t *testing.T) { e.native(t, "POST", responsesPath, e.key, `{"model":"m",`+fields+"}", "", 200) })
	}
}
func TestReviewContinue(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if strings.Contains(string(b), "mini") && !strings.Contains(string(b), "previous_response_id") {
			t.Error("lost previous id")
		}
		fmt.Fprint(w, `{"id":"resp_owned","status":"completed",`+nativeUsage+`}`)
	}))
	defer up.Close()
	sp := nativeSpec(up.URL)
	sp.Mappings["mini"] = "mini"
	e := newE2EAccounts(t, sp)
	e.native(t, "POST", responsesPath, e.key, `{"model":"gpt-6.3-astra","input":"hi"}`, "", 200)
	other := e.addUser(t, "new")
	for _, id := range []string{"resp_owned", "resp_legacy"} {
		t.Run(id, func(t *testing.T) {
			e.native(t, "POST", responsesPath, e.key, `{"model":"mini","previous_response_id":"`+id+`"}`, "", 200)
		})
	}
	e.native(t, "POST", responsesPath, other, `{"model":"mini","previous_response_id":"resp_owned"}`, "", 400)
}
func TestReviewBindingOutage(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprint(stream), func(t *testing.T) {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw := `{"id":"resp_db","status":"completed",` + nativeUsage + `}`
				if stream {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, "data: "+`{"type":"response.created","response":{"id":"resp_db","status":"in_progress"}}`+"\n\ndata: "+`{"type":"response.completed","response":`+raw+"}\n\n")
					return
				}
				fmt.Fprint(w, raw)
			}))
			defer up.Close()
			e := newE2EAccounts(t, nativeSpec(up.URL))
			e.nativePricing(t)
			if err := e.db.Exec("ALTER TABLE custom_tasks RENAME TO offline").Error; err != nil {
				t.Fatal(err)
			}
			for _, store := range []bool{true, false} {
				w := e.native(t, "POST", responsesPath, e.key, fmt.Sprintf(`{"model":"gpt-6.3-astra","stream":%t,"store":%t}`, stream, store), "", 200)
				if !strings.Contains(w.Body.String(), "resp_db") {
					t.Error("lost response")
				}
			}
			e.native(t, "POST", responsesPath, e.key, `{"model":"gpt-6.3-astra","background":true}`, "", 503)
			logs := e.waitLogs(t, 3)
			for _, l := range logs[:2] {
				if l.UsageStatus != model.UsageConfirmed || l.TotalTokens != 110 || l.CostMicros != 1164 {
					t.Errorf("lost usage %d %s", l.TotalTokens, l.UsageStatus)
				}
			}
		})
	}
}

func TestReviewSchema(t *testing.T) {
	up := jsonUpstream(200, `{"model":"m","choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	defer up.Close()
	spec := chatSpec(up.URL)
	spec.Protocols = append(spec.Protocols, model.ProtoAnthropicMessages)
	e := newE2EAccounts(t, spec)
	for _, tc := range []struct {
		handler http.HandlerFunc
		body    string
	}{
		{e.g.HandleChat, `{"model":"m","messages":[],"tools":[{"type":"function","function":{"parameters":{"examples":[{"file_id":"demo-123"}]}}}]}`},
		{e.g.HandleMessages, `{"model":"m","messages":[],"tools":[{"input_schema":{"examples":[{"file_ids":[{"id":1}]}]}}]}`},
		{e.g.HandleResponses, `{"model":"m","input":"hi","tools":[{"name":"hello","type":"function","parameters":{"examples":[{"type":"input_file","file_id":"demo-123"}]}}]}`},
	} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", "/", strings.NewReader(tc.body))
		r.Header.Set("Authorization", "Bearer "+e.key)
		tc.handler(w, r)
		if w.Code != 200 {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
	}
}
func TestReviewFileModel(t *testing.T) {
	up := jsonUpstream(200, `{"id":"file-m","purpose":"user_data"}`)
	defer up.Close()
	sp := nativeSpec(up.URL)
	sp.Mappings = map[string]string{"mini": "mini", "other": "other"}
	e := newE2EAccounts(t, sp)
	form, ct := buildForm(t, map[string]string{"purpose": "user_data"}, map[string][]formFile{"file": {{"test.wav", "audio/wav", []byte("hi")}}})
	e.native(t, "POST", filesPath, e.key, form.String(), ct, 200)
	for _, m := range []string{"mini", "other"} {
		e.native(t, "POST", responsesPath, e.key, `{"model":"`+m+`","store":false,"input":[{"content":[{"type":"input_audio","file_id":"file-m"}]}]}`, "", 200)
	}
}
func TestReviewDuplicateBinding(t *testing.T) {
	up := jsonUpstream(200, `{"id":"resp_dup","status":"completed",`+nativeUsage+`}`)
	defer up.Close()
	e := newE2EAccounts(t, nativeSpec(up.URL))
	key, hash, _ := crypto.GenerateAPIKey()
	var owner model.APIKey
	e.db.First(&owner)
	e.db.Create(&model.APIKey{UserID: owner.UserID, Name: "second", KeyHash: hash, Enabled: true})
	for _, k := range []string{e.key, key} {
		e.native(t, "POST", responsesPath, k, `{"model":"gpt-6.3-astra"}`, "", 200)
	}
	e.native(t, "GET", "/responses/resp_dup", key, "", "", 404)
	e.native(t, "POST", responsesPath, key, `{"model":"gpt-6.3-astra","previous_response_id":"resp_dup"}`, "", 400)
}
func TestReviewWindow(t *testing.T) {
	for _, deferred := range []bool{false, true} {
		t.Run(fmt.Sprint(deferred), func(t *testing.T) {
			usage := strings.Replace(nativeUsage, `"cache_write_tokens":20`, `"cache_write_tokens":20,"cache_write_tokens_details":{"ttl_30m_tokens":10,"ttl_12h_tokens":10}`, 1)
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if deferred && r.Method == "POST" {
					fmt.Fprint(w, `{"id":"resp_bg","status":"queued"}`)
					return
				}
				fmt.Fprint(w, `{"id":"resp_bg","status":"completed",`+usage+`}`)
			}))
			defer up.Close()
			e := newE2EAccounts(t, nativeSpec(up.URL))
			e.nativePricing(t)
			window, want := "2h", int64(885)
			if deferred {
				window, want = "8h", 758
			}
			e.native(t, "POST", responsesPath, e.key, `{"model":"gpt-6.3-astra","background":true,"store":false,"background_options":{"completion_window":"`+window+`"},"prompt_cache_options":{"ttl":"12h"},"input":[{"prompt_cache_breakpoint":{"ttl":"30m"}}]}`, "", 200)
			var l model.CallLog
			if deferred {
				e.native(t, "GET", "/responses/resp_bg", e.key, "", "", 200)
				logs := settlementLogs(e.waitLogs(t, 3))
				if len(logs) != 1 {
					t.Fatal(len(logs))
				}
				l = logs[0]
			} else {
				l, _ = e.callLog(t)
			}
			if l.CostMicros != want || l.BillMicros != want {
				t.Fatalf("cost=%d bill=%d want=%d %s", l.CostMicros, l.BillMicros, want, l.Attempts)
			}
		})
	}
}

func TestReviewCacheExplicitZero(t *testing.T) {
	usage := strings.Replace(nativeUsage, `"cache_write_tokens":20`, `"cache_write_tokens":20,"cache_write_tokens_details":{"ttl_30m_tokens":20,"ttl_12h_tokens":0}`, 1)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: "+`{"type":"response.completed","response":{"id":"resp_cache","status":"completed",`+usage+`}}`+"\n\n")
	}))
	defer up.Close()
	e := newE2EAccounts(t, nativeSpec(up.URL))
	e.nativePricing(t)
	e.native(t, "POST", responsesPath, e.key, `{"model":"gpt-6.3-astra","stream":true,"prompt_cache_options":{"ttl":"12h"}}`, "", 200)
	log, _ := e.callLog(t)
	if log.CostMicros != 1164 {
		t.Fatalf("cost %d %s", log.CostMicros, log.Attempts)
	}
}
