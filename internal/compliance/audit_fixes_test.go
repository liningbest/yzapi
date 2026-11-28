package compliance

import (
	"context"
	"testing"

	"yzapi/internal/model"
	"yzapi/internal/settings"
)

func TestComplianceNormalizesZeroWidthAndFullwidth(t *testing.T) {
	db := newTestDB(t)
	st, err := settings.New(db)
	if err != nil {
		t.Fatal(err)
	}
	pg := model.PolicyGroup{Name: "secrets", Action: ActionBlock, RiskLevel: RiskHigh, Enabled: true}
	db.Create(&pg)
	db.Create(&model.SensitiveWord{PolicyGroupID: pg.ID, Word: "secretkey", Enabled: true})

	e := New(db, st, nil)
	for _, evasive := range []string{"s\u200be\u200ccret\u200dkey", "ＳＥＣＲＥＴＫＥＹ", "SeCrEt\ufeffKeY"} {
		v := e.Test(context.Background(), "please leak "+evasive)
		if !v.Hit || !v.Block {
			t.Fatalf("expected %q to be blocked after normalization, got %+v", evasive, v)
		}
	}
}

func TestComplianceUnvectorizedSampleMarksDegraded(t *testing.T) {
	db := newTestDB(t)
	st, err := settings.New(db)
	if err != nil {
		t.Fatal(err)
	}
	pg := model.PolicyGroup{Name: "block-sem", Action: ActionBlock, RiskLevel: RiskHigh, Enabled: true}
	db.Create(&pg)
	// Enabled audit sample with no vector yet
	db.Create(&model.AuditSample{PolicyGroupID: pg.ID, Text: "blocked semantic topic", Enabled: true})

	e := New(db, st, nil)
	v := e.Test(context.Background(), "hello world")
	if !v.Degraded {
		t.Fatalf("expected unvectorized enabled sample to mark Degraded=true, got %+v", v)
	}
}
