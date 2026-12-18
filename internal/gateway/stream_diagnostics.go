package gateway

import (
	"context"
	"io"
	"net/http"
	"sync/atomic"
	"time"
)

func (g *Gateway) callWithHeaders(ctx context.Context, req *request, c *upstreamCall) (*http.Response, error) {
	c.images = req.images
	return g.waitHeaders(req, c.stream, func() (*http.Response, error) { return g.doUpstream(ctx, c) })
}

// waitHeaders is the only owner of the client writer during the upstream call.
// Join the heartbeat before touching the final headers, including on retry.
func (g *Gateway) waitHeaders(req *request, stream bool, call func() (*http.Response, error)) (*http.Response, error) {
	req.log.FirstByteMs, req.log.HeaderWaitMs = 0, 0
	if stream {
		perf := g.settings.Get().Performance
		if perf.PreHeaderKeepalive && perf.SSEKeepaliveSec > 0 && req.r.ProtoAtLeast(1, 1) && req.r.Context().Value(http.ServerContextKey) != nil {
			defer startHints(req.r.Context(), req.w, time.Duration(perf.SSEKeepaliveSec)*time.Second)()
		}
	}
	start := time.Now()
	resp, err := call()
	if err == nil {
		now := time.Now()
		req.log.FirstByteMs = max(1, now.Sub(req.start).Milliseconds())
		req.log.HeaderWaitMs = max(1, now.Sub(start).Milliseconds())
	}
	return resp, err
}

func startHints(ctx context.Context, w http.ResponseWriter, interval time.Duration) func() {
	// Gin tracks only the final status. net/http sends 103 immediately. An
	// explicit Flush here would silently commit 200 and prevent failover.
	for {
		wrapper, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			break
		}
		w = wrapper.Unwrap()
	}
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(interval)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-stop:
				return
			case <-tick.C:
				w.WriteHeader(http.StatusEarlyHints)
			}
		}
	}()
	return func() { close(stop); <-done }
}

// streamInput is read by the first decoder only, including two-stage conversions.
type streamInput struct {
	io.Reader
	req     *request
	stopped atomic.Bool
}

func (s *streamInput) OnFirstSSEData() {
	s.req.log.FirstEventMs = max(1, time.Since(s.req.start).Milliseconds())
}
func (s *streamInput) Read(p []byte) (int, error) {
	if s.stopped.Load() {
		return 0, io.EOF
	}
	return s.Reader.Read(p)
}

// On a failed client write, abort generation but let the parser account for
// events already in its buffer. Never initiate another read or write.
type streamOutput struct {
	dst    io.Writer
	input  *streamInput
	cancel context.CancelFunc
	failed bool
}

func (s *streamOutput) Write(p []byte) (int, error) {
	if !s.failed {
		if n, err := s.dst.Write(p); err != nil || n != len(p) {
			s.failed = true
			s.input.stopped.Store(true)
			s.cancel()
		}
	}
	return len(p), nil
}

func (r *request) streamFailureStage() string {
	switch {
	case r.log.FirstEventMs == 0:
		return "wait_event"
	case r.log.FirstContentMs == 0:
		return "wait_content"
	default:
		return "stream"
	}
}
