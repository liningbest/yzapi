package api

import (
	"encoding/json"
	"testing"
	"time"
	"yzapi/internal/logstore"
	"yzapi/internal/model"
)

func TestFileOperationsReportedSeparately(t *testing.T) {
	s := auditServer(t)
	admin := auditUser(s, "boss")
	entries := []*model.CallLog{
		{RequestID: "upload", APIType: "files", Client: "deepseek-harness", Result: "client_error", CreatedAt: time.Now()},
		{RequestID: "message", APIType: "text", Client: "deepseek-harness", Result: "success", TotalTokens: 17, CreatedAt: time.Now()},
	}
	if err := s.db.Create(&entries).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Create(logstore.Aggregate(entries)).Error; err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		q              string
		failed, tokens int64
	}{{"", 0, 17}, {"&api_type=files", 1, 0}, {"&api_type=text", 0, 17}} {
		w := billingGet(s.adminUsage, admin, "/api/admin/usage?range=24h"+tc.q)
		var rep struct {
			Summary struct {
				Requests, Failed int64
				Tokens           int64 `json:"total_tokens"`
			}
			Clients []dist `json:"by_client"`
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &rep) != nil || rep.Summary.Requests != 1 || rep.Summary.Failed != tc.failed || rep.Summary.Tokens != tc.tokens || len(rep.Clients) != 1 || rep.Clients[0].Requests != 1 {
			t.Fatalf("query %s: %s", tc.q, w.Body.String())
		}
	}
}
