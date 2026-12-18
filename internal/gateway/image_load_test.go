package gateway

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const imageChatReply = `{"id":"chatcmpl-1","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`

func testImageForm(t *testing.T, seed int64, n int) (*bytes.Buffer, string) {
	raw := make([]byte, n)
	rand.New(rand.NewSource(seed)).Read(raw)
	copy(raw, "\x89PNG\r\n\x1a\n")
	return buildForm(t, nil, map[string][]formFile{"file": {{"test.png", "image/png", raw}}})
}

func imageMessage(e *e2e, id string) *httptest.ResponseRecorder {
	content := `"hello"`
	if id != "" {
		content = `[{"type":"image","source":{"type":"file","file_id":"` + id + `"}}]`
	}
	r := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"m","max_tokens":10,"messages":[{"role":"user","content":`+content+`}]}`))
	r.Header.Set("x-api-key", e.key)
	w := httptest.NewRecorder()
	e.g.HandleMessages(w, r)
	return w
}

func checkImageDrained(t *testing.T, g *Gateway) {
	t.Helper()
	for until := time.Now().Add(2 * time.Second); ; {
		used, _ := g.bodyBudget.stats()
		stats := g.images.stats()
		if used == 0 && stats.Active == 0 {
			return
		}
		if time.Now().After(until) {
			t.Fatalf("leaked reservation: body=%d images=%+v", used, stats)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestImagePressureRecovery(t *testing.T) {
	ready := make(chan struct{}, 4)
	hold := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, err := io.Copy(io.Discard, r.Body)
		if err != nil || n != r.ContentLength {
			t.Errorf("read %d/%d: %v", n, r.ContentLength, err)
		}
		if n > 1<<20 {
			select {
			case ready <- struct{}{}:
			default:
			}
			select {
			case <-hold:
			case <-time.After(10 * time.Second):
				t.Error("timed out waiting to release slow upstream")
			}
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, imageChatReply)
	}))
	defer up.Close()
	resume := sync.OnceFunc(func() { close(hold) })
	defer resume()
	e := newE2E(t, up.URL)
	form, ct := testImageForm(t, 1, 2<<20)
	w := imageCall(t, e.g, e.key, "POST", "/files", form.String(), ct, true, 200)
	id := jsonString(jsonObject(w.Body.Bytes()), "id")
	perf := e.g.settings.Get().Performance
	perf.ImageInflightMB = 1
	if err := e.g.settings.SetPerformance(perf); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			if w := imageMessage(e, id); w.Code != 200 {
				t.Errorf("held request %d %s", w.Code, w.Body.String())
			}
		})
	}
	for range 2 {
		select {
		case <-ready:
		case <-time.After(5 * time.Second):
			resume()
			wg.Wait()
			t.Fatal("did not reach upstream")
		}
	}
	var burst sync.WaitGroup
	for i := range 40 {
		burst.Go(func() {
			if i%5 == 0 {
				if w := imageMessage(e, ""); w.Code != 200 {
					t.Errorf("text blocked %d %s", w.Code, w.Body.String())
				}
			} else if w := imageMessage(e, id); w.Code != 503 || w.Header().Get("Retry-After") == "" {
				t.Errorf("missing backpressure %d %s", w.Code, w.Body.String())
			}
		})
	}
	burst.Wait()
	stats := e.g.images.stats()
	if stats.Rejected != 32 || stats.Active > stats.Limit {
		t.Errorf("bad counters %+v", stats)
	}
	resume()
	wg.Wait()
	if w := imageMessage(e, id); w.Code != 200 {
		t.Errorf("failed to recover: %d %s", w.Code, w.Body.String())
	}
	checkImageDrained(t, e.g)
	t.Logf("2 held, 32 rejected with retry, 8 text OK, recovery OK, active at saturation %d/%d", stats.Active, stats.Limit)
}

// YZAPI_IMAGE_LOAD=1 go test ./internal/gateway -run '^TestImageMixedLoad$' -count=1 -v
func TestImageMixedLoad(t *testing.T) {
	if os.Getenv("YZAPI_IMAGE_LOAD") != "1" {
		t.Skip("opt-in load test")
	}
	const files, workers = 64, 128
	rounds := 4
	if v := os.Getenv("YZAPI_IMAGE_ROUNDS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 2000 {
			t.Fatal("YZAPI_IMAGE_ROUNDS must be 1..2000")
		}
		rounds = n
	}
	var pics, text atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, err := io.Copy(io.Discard, r.Body)
		if err != nil || n != r.ContentLength {
			t.Errorf("read %d/%d: %v", n, r.ContentLength, err)
		}
		if n > 1<<20 {
			pics.Add(1)
		} else {
			text.Add(1)
		}
		time.Sleep(40 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, imageChatReply)
	}))
	defer up.Close()
	e := newE2E(t, up.URL)
	perf := e.g.settings.Get().Performance
	perf.MaxBodyMemoryMB = 256
	perf.ImageInflightMB = 64
	perf.ImageCacheMB = 8
	if err := e.g.settings.SetPerformance(perf); err != nil {
		t.Fatal(err)
	}
	ids := make([]string, files)
	var wg sync.WaitGroup
	for worker := range 8 {
		wg.Go(func() {
			for i := worker; i < files; i += 8 {
				form, ct := testImageForm(t, int64(i), 1<<20)
				r := httptest.NewRequest("POST", "/v1/files", form)
				r.Header.Set("x-api-key", e.key)
				r.Header.Set("anthropic-beta", "files-api-2025-04-14")
				r.Header.Set("Content-Type", ct)
				w := httptest.NewRecorder()
				e.g.HandleFiles(w, r)
				ids[i] = jsonString(jsonObject(w.Body.Bytes()), "id")
				if ids[i] == "" || w.Code != 200 {
					t.Errorf("upload %d: %d %s", i, w.Code, w.Body.String())
					return
				}
			}
		})
	}
	wg.Wait()
	if t.Failed() {
		return
	}
	checkImageDrained(t, e.g)
	var m runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&m)
	base, peak := m.HeapAlloc, m.HeapAlloc
	var active, cache int64
	dur := make([]time.Duration, workers*rounds)
	start := time.Now()
	for i := range workers {
		wg.Go(func() {
			for j := range rounds {
				id := ""
				if i%4 != 0 {
					id = ids[(i-i/4+j*17)%files]
				}
				before := time.Now()
				w := imageMessage(e, id)
				dur[i*rounds+j] = time.Since(before)
				if w.Code != 200 {
					t.Errorf("worker %d: %d %s", i, w.Code, w.Body.String())
					return
				}
			}
		})
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	tick := time.NewTicker(3 * time.Millisecond)
	defer tick.Stop()
loop:
	for {
		select {
		case <-done:
			break loop
		case <-tick.C:
			runtime.ReadMemStats(&m)
			peak = max(peak, m.HeapAlloc)
			s := e.g.images.stats()
			active = max(active, s.Active)
			cache = max(cache, s.Memory)
		}
	}
	elapsed := time.Since(start)
	checkImageDrained(t, e.g)
	slices.Sort(dur)
	s := e.g.images.stats()
	if pics.Load() != int64(workers*rounds*3/4) || text.Load() != int64(workers*rounds/4) || s.Disk != files<<20 || s.Memory > 8<<20 || cache > 8<<20 || active > s.Limit || s.Errors+s.Rejected != 0 {
		t.Errorf("unexpected stats %+v", s)
	}
	t.Logf("uploads=%d x 1MiB workers=%d image=%d text=%d elapsed=%v req/s=%.1f p95=%v heapPeakDelta=%.1fMiB activePeak=%.1fMiB cachePeak=%.1fMiB stats=%+v", files, workers, pics.Load(), text.Load(), elapsed, float64(len(dur))/elapsed.Seconds(), dur[len(dur)*95/100], float64(peak-base)/(1<<20), float64(active)/(1<<20), float64(cache)/(1<<20), s)
}

// Block the first read so admitted uploads deliberately hold their buffers.
// Excess uploads must be rejected before a single byte is read.
type heldImageUpload struct {
	io.Reader
	once    sync.Once
	started chan<- struct{}
	release <-chan struct{}
}

func (r *heldImageUpload) Read(b []byte) (int, error) {
	r.once.Do(func() { r.started <- struct{}{}; <-r.release })
	return r.Reader.Read(b)
}

func TestImageUploadPressure(t *testing.T) {
	e := newE2E(t, "http://unused.invalid")
	p := e.g.settings.Get().Performance
	p.ImageInflightMB = 8
	if err := e.g.settings.SetPerformance(p); err != nil {
		t.Fatal(err)
	}
	form, ct := testImageForm(t, 1, (1<<20)-1024)
	const clients = 128
	started := make(chan struct{}, clients)
	release := make(chan struct{})
	results := make(chan int, clients)
	for range clients {
		go func() {
			r := httptest.NewRequest("POST", "/v1/files", bytes.NewReader(form.Bytes()))
			r.Header.Set("Content-Type", ct)
			r.Header.Set("anthropic-version", "2023-06-01")
			r.Header.Set("x-api-key", e.key)
			r.Body = io.NopCloser(&heldImageUpload{Reader: r.Body, started: started, release: release})
			w := httptest.NewRecorder()
			e.g.HandleFiles(w, r)
			if w.Code == 503 && w.Header().Get("Retry-After") == "" {
				t.Error("no retry header")
			}
			results <- w.Code
		}()
	}
	var admitted, rejected int
	timeout := time.NewTimer(10 * time.Second)
	defer timeout.Stop()
	for range clients {
		select {
		case <-started:
			admitted++
		case code := <-results:
			if code != 503 {
				t.Errorf("unexpected response %d", code)
			}
			rejected++
		case <-timeout.C:
			close(release)
			t.Fatal("timed out waiting for upload admission")
		}
	}
	atPeak := e.g.images.stats()
	close(release)
	for range admitted {
		if code := <-results; code != 200 {
			t.Errorf("admitted upload failed %d", code)
		}
	}
	if admitted != 8 || rejected != 120 || atPeak.Active > atPeak.Limit || atPeak.Rejected != 120 {
		t.Fatalf("%d admitted, %d rejected: %+v", admitted, rejected, atPeak)
	}
	imageCall(t, e.g, e.key, "POST", "/files", form.String(), ct, true, 200)
	checkImageDrained(t, e.g)
	t.Logf("128 simultaneous uploads, %d admitted, %d rejected before reading, peak=%d/%d bytes, retry succeeded", admitted, rejected, atPeak.Active, atPeak.Limit)
}

// Inline clients do not opt into temporary files. A saturated image budget
// must not reject their ordinary, body-budgeted Messages -> Chat conversion.
func TestImageInlineConversionBudget(t *testing.T) {
	var forwarded atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil || !bytes.Contains(b, []byte("data:image/png;base64,")) {
			t.Error("missing inline image", err)
		}
		forwarded.Add(1)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, imageChatReply)
	}))
	defer up.Close()
	e := newE2E(t, up.URL)
	p := e.g.settings.Get().Performance
	p.MaxBodyMemoryMB = 256
	p.ImageInflightMB = 1
	if err := e.g.settings.SetPerformance(p); err != nil {
		t.Fatal(err)
	}
	run := func(rawBytes, clients int) {
		data := base64.StdEncoding.EncodeToString(make([]byte, rawBytes))
		body := `{"model":"m","max_tokens":8,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + data + `"}}]}]}`
		var wg sync.WaitGroup
		for range clients {
			wg.Go(func() {
				r := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(body))
				r.Header.Set("x-api-key", e.key)
				w := httptest.NewRecorder()
				e.g.HandleMessages(w, r)
				if w.Code != 200 {
					t.Errorf("%d bytes, got %d %s", rawBytes, w.Code, w.Body.String())
				}
			})
		}
		wg.Wait()
		if n := forwarded.Swap(0); n != int64(clients) {
			t.Fatalf("forwarded %d/%d", n, clients)
		}
	}
	if !e.g.images.reserveWeight(1 << 20) {
		t.Fatal("unable to saturate image budget")
	}
	run(128<<10, 6)
	e.g.images.releaseWeight(1 << 20)
	checkImageDrained(t, e.g)
	if os.Getenv("YZAPI_IMAGE_LOAD") == "1" {
		p.ImageInflightMB = 0
		if err := e.g.settings.SetPerformance(p); err != nil {
			t.Fatal(err)
		}
		for _, n := range []int{8, 12, 14} {
			run(n<<20, 1)
		}
		run(4<<20, 6)
		checkImageDrained(t, e.g)
	}
	if s := e.g.images.stats(); s.Files != 0 || s.Rejected != 0 {
		t.Fatal(s)
	}
}

// Compare the encoded image on every connection without buffering 24
// expanded requests in the mock upstream.
func TestImageConcurrentWireIntegrity(t *testing.T) {
	if os.Getenv("YZAPI_IMAGE_LOAD") != "1" {
		t.Skip("opt-in load test")
	}
	const size = 6 << 20
	raw := make([]byte, size)
	rand.New(rand.NewSource(42)).Read(raw)
	copy(raw, "\x89PNG\r\n\x1a\n")
	want := sha256.Sum256(raw)
	var exact atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const marker = "data:image/png;base64,"
		var prefix [1024]byte
		_, err := io.ReadFull(r.Body, prefix[:])
		i := bytes.Index(prefix[:], []byte(marker))
		if err != nil || i < 0 {
			t.Error("missing image", err)
			w.WriteHeader(400)
			return
		}
		src := io.MultiReader(bytes.NewReader(prefix[i+len(marker):]), r.Body)
		encoded := io.LimitReader(src, int64(base64.StdEncoding.EncodedLen(size)))
		h := sha256.New()
		n, err := io.Copy(h, base64.NewDecoder(base64.StdEncoding, encoded))
		if err != nil || n != size || !bytes.Equal(h.Sum(nil), want[:]) {
			t.Error("wrong payload", n, err)
			w.WriteHeader(400)
			return
		}
		io.Copy(io.Discard, src)
		exact.Add(1)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, imageChatReply)
	}))
	defer up.Close()
	e := newE2E(t, up.URL)
	form, ct := buildForm(t, nil, map[string][]formFile{"file": {{"test.png", "image/png", raw}}})
	w := imageCall(t, e.g, e.key, "POST", "/files", form.String(), ct, true, 200)
	id := jsonString(jsonObject(w.Body.Bytes()), "id")
	var wg sync.WaitGroup
	for range 24 {
		wg.Go(func() {
			if w := imageMessage(e, id); w.Code != 200 {
				t.Errorf("response %d %s", w.Code, w.Body.String())
			}
		})
	}
	wg.Wait()
	if exact.Load() != 24 {
		t.Fatal("verified", exact.Load())
	}
	checkImageDrained(t, e.g)
}
