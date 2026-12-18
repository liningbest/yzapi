package convert

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestAgentGeminiBlobs(t *testing.T) {
	var req GeminiRequest
	err := json.Unmarshal([]byte(`{"contents":[
 {"role":"user","parts":[{"inlineData":{"mime_type":"image/png","data":"-_8="}},{"inline_data":{"mime_type":"image/jpeg","data":"-_8"}},{"file_data":{"file_uri":"https://example.invalid/a.png"}}]},
 {"role":"model","parts":[{"function_call":{"name":"shot","args":{}}}]},
 {"role":"user","parts":[{"function_response":{"name":"shot","response":{"ok":true},"parts":[{"inlineData":{"mimeType":"image/webp","data":"+/8="}}]}}]}]}`), &req)
	if err != nil {
		t.Fatal(err)
	}
	chat, err := GeminiToChatRequest(&req, "m")
	if err != nil {
		t.Fatal(err)
	}
	if len(chat.Messages) != 4 || chat.Messages[2].Role != "tool" || chat.Messages[3].Role != "user" || chat.Messages[1].ToolCalls[0].ID != chat.Messages[2].ToolCallID {
		t.Fatal(chat.Messages)
	}
	for _, want := range []string{"data:image/png;base64,+/8=", "data:image/jpeg;base64,+/8=", "https://example.invalid/a.png"} {
		if !strings.Contains(string(chat.Messages[0].Content), want) {
			t.Fatal(string(chat.Messages[0].Content))
		}
	}
	if !strings.Contains(string(chat.Messages[3].Content), "data:image/webp;base64,+/8=") {
		t.Fatal(string(chat.Messages[3].Content))
	}
}

func TestAgentToolScreenshots(t *testing.T) {
	raw := json.RawMessage(`[{"type":"text","text":"ok"},{"type":"image","mimeType":"image/png","data":"-_8="},{"type":"image_url","image_url":"data:image/png;base64,AAAA"}]`)
	chat := ChatRequest{Messages: []ChatMessage{
		{Role: "tool", ToolCallID: "a", Content: raw},
		{Role: "tool", ToolCallID: "b", Content: json.RawMessage(`"second"`)},
		{Role: "user", Content: json.RawMessage(`"continue"`)},
	}}
	chat.PreserveToolImages()
	if len(chat.Messages) != 4 || chat.Messages[1].ToolCallID != "b" || chat.Messages[2].Role != "user" || chatContentText(chat.Messages[0].Content) != "ok" || string(chat.Messages[3].Content) != `"continue"` {
		t.Fatal(chat.Messages)
	}
	for _, proto := range []string{"messages", "responses", "gemini"} {
		var payload any
		var err error
		switch proto {
		case "messages":
			payload, err = ChatToAnthropicRequest(&chat, "m")
		case "responses":
			payload, err = ChatToResponsesRequest(&chat, "m")
		case "gemini":
			payload, err = ChatToGeminiRequest(&chat)
		}
		b, _ := json.Marshal(payload)
		if err != nil || strings.Count(string(b), "image/png") != 2 || !strings.Contains(string(b), "+/8=") || !strings.Contains(string(b), "AAAA") {
			t.Fatal(proto, err, string(b))
		}
	}
	content, pics := toolResultContent(raw)
	if string(content) != `"ok"` || len(pics) != 2 {
		t.Fatal(string(content), pics)
	}
}

func TestAgentImageURLForms(t *testing.T) {
	for _, u := range []string{`"data:image/png;base64,AAAA"`, `{"url":"data:image/png;base64,AAAA","detail":"high"}`} {
		raw := json.RawMessage(`[{"type":"image_url","image_url":` + u + `}]`)
		a, err := chatUserContentToBlocks(raw)
		if err != nil || len(a) != 1 || a[0].Source.Data != "AAAA" {
			t.Fatal(err, a)
		}
		if p := chatContentParts(raw); len(p) != 1 || p[0]["inlineData"] == nil {
			t.Fatal(p)
		}
		b := responsesContentToChat(json.RawMessage(`[{"type":"input_image","image_url":` + u + `,"detail":"high"}]`))
		if !strings.Contains(string(b), `"detail":"high"`) || !strings.Contains(string(b), "AAAA") {
			t.Fatal(string(b))
		}
	}
}
