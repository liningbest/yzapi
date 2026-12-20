package metrics

import (
	"bytes"
	"strings"
	"testing"
)

func TestHistogramRendersCompleteCumulativeBuckets(t *testing.T) {
	h := NewHistogram([]float64{.001, .01})
	h.Observe(.0005)
	h.Observe(.005)
	h.Observe(.02)
	var b bytes.Buffer
	NewWriter(&b).Histogram("latency_seconds", "test", h)
	out := b.String()
	for _, want := range []string{
		`latency_seconds_bucket{le="0.001"} 1`,
		`latency_seconds_bucket{le="0.01"} 2`,
		`latency_seconds_bucket{le="+Inf"} 3`,
		`latency_seconds_count 3`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in %s", want, out)
		}
	}
}
