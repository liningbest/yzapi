package api

import (
	"encoding/json"
	"strconv"
	"testing"
	"time"

	"yzapi/internal/model"
)

func TestLogDiagnostics(t *testing.T) {
	e := newStage4Env(t)
	for i, ms := range []int64{9999, 10000, 55000, 64999, 65000, 120000, 80000, 60000} {
		l := model.CallLog{RequestID: "diag" + strconv.Itoa(i), AccountID: 4, AccountName: "A", CreatedAt: time.Now().Add(-time.Minute), RequestModel: "m", LatencyMs: ms, StatusCode: 499, FailureStage: "wait_headers"}
		if i == 6 {
			l.StatusCode = 200
			l.HeaderWaitMs = 60100
			l.FirstEventMs = 60200
			l.FirstContentMs = 61000
			l.FailureStage = ""
		}
		if i == 7 {
			l.RequestModel = "other"
		}
		if err := e.db.Create(&l).Error; err != nil {
			t.Fatal(err)
		}
	}
	path := "/api/admin/logs/diagnostics?model=m&page_size=1"
	if e.req("GET", path, "", nil).Code == 200 {
		t.Fatal("missing authentication")
	}
	w := e.req("GET", path, e.adminToken, nil)
	var result struct {
		Stages   []disconnectCounts
		Accounts []accountTiming
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || len(result.Stages) != 1 || len(result.Accounts) != 1 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if result.Stages[0] != (disconnectCounts{"wait_headers", 6, 1, 1, 2, 1, 1}) || result.Accounts[0] != (accountTiming{4, "A", 7, 6, 1, 60100, 1, 1, 60200, 1, 61000}) {
		t.Fatalf("bad counts: %s", w.Body)
	}
}
