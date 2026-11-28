package convert

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestResponsesStreamToChatFailedAndCachedTokens(t *testing.T) {
	// 1. response.failed must return an error, not nil/stop
	failedSSE := "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\",\"error\":{\"message\":\"upstream boom\"}}}\n\n"
	var out bytes.Buffer
	_, err := ResponsesStreamToChat(strings.NewReader(failedSSE), &out, func() {}, "gpt-5", true)
	if err == nil || !strings.Contains(err.Error(), "upstream boom") {
		t.Fatalf("expected response.failed error, got err=%v out=%s", err, out.String())
	}

	// 2. response.completed must preserve cached_tokens in usage
	okSSE := "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"usage\":{\"input_tokens\":1000,\"output_tokens\":50,\"total_tokens\":1050,\"input_tokens_details\":{\"cached_tokens\":800}}}}\n\n"
	out.Reset()
	u, err := ResponsesStreamToChat(strings.NewReader(okSSE), &out, func() {}, "gpt-5", true)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if u == nil || u.PromptTokensDetails == nil || u.PromptTokensDetails.CachedTokens != 800 {
		t.Fatalf("expected CachedTokens=800, got %+v", u)
	}
}

func TestChatStreamToAnthropicSubtractsCachedTokens(t *testing.T) {
	sse := strings.Join([]string{
		`data: {"id":"1","choices":[{"index":0,"delta":{"content":"hi"}}]}`,
		``,
		`data: {"id":"1","choices":[],"usage":{"prompt_tokens":1000,"completion_tokens":20,"total_tokens":1020,"prompt_tokens_details":{"cached_tokens":700}}}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n")
	var out bytes.Buffer
	_, err := ChatStreamToAnthropic(strings.NewReader(sse), &out, func() {}, "claude-sonnet-4-5")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	// Parse message_delta event from output
	rd := NewSSEReader(strings.NewReader(out.String()))
	found := false
	for {
		ev, err := rd.Next()
		if err != nil {
			break
		}
		if ev.Event == "message_delta" {
			var body struct {
				Usage struct {
					InputTokens          int `json:"input_tokens"`
					CacheReadInputTokens int `json:"cache_read_input_tokens"`
					OutputTokens         int `json:"output_tokens"`
				} `json:"usage"`
			}
			if err := json.Unmarshal([]byte(ev.Data), &body); err != nil {
				t.Fatal(err)
			}
			if body.Usage.InputTokens != 300 || body.Usage.CacheReadInputTokens != 700 || body.Usage.OutputTokens != 20 {
				t.Fatalf("expected input=300 cached=700 output=20, got %+v", body.Usage)
			}
			found = true
		}
	}
	if !found {
		t.Fatalf("message_delta not found in output:\n%s", out.String())
	}
}

func TestSSEEOFWithoutTrailingNewlineAndMultiLineWrite(t *testing.T) {
	// Final data line without trailing '\n' must still be yielded on EOF.
	rd := NewSSEReader(strings.NewReader("data: [DONE]"))
	ev, err := rd.Next()
	if err != nil || ev.Data != "[DONE]" {
		t.Fatalf("expected [DONE] without trailing newline, got ev=%+v err=%v", ev, err)
	}

	// Multi-line data written with WriteSSE must round-trip cleanly through SSEReader.
	var buf bytes.Buffer
	if err := WriteSSE(&buf, "msg", "line1\nline2"); err != nil {
		t.Fatal(err)
	}
	rd2 := NewSSEReader(&buf)
	ev2, err := rd2.Next()
	if err != nil || ev2.Event != "msg" || ev2.Data != "line1\nline2" {
		t.Fatalf("multi-line SSE round-trip failed: ev=%+v err=%v raw=%q", ev2, err, buf.String())
	}
}
