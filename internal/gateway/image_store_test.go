package gateway

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"yzapi/internal/settings"
)

func testDiskImage(i int, size int64) *imageFile {
	return &imageFile{imageMeta: imageMeta{
		ID: fmt.Sprintf("%s%032x", imagePrefix, i), Owner: "owner", User: 1, Key: 2,
		MediaType: "image/png", Size: size, Created: time.Now(), Expires: time.Now().Add(time.Hour),
	}}
}

func TestImageStoreRestartAndPinnedDelete(t *testing.T) {
	dir := t.TempDir()
	cfg := settings.Defaults().Performance
	b := newBudget(32 << 20)
	var original, store, after imageStore
	original.init(dir, cfg, b)
	f := testDiskImage(1, 12345)
	raw := bytes.Repeat([]byte{0xf2}, int(f.Size))
	if e := original.put(f, bytes.NewReader(raw)); e != nil {
		t.Fatal(e)
	}
	if stat, err := os.Stat(original.path(f)); err != nil || stat.Mode().Perm()&0077 != 0 {
		t.Fatal("missing private file", err)
	}
	tmp := filepath.Join(original.dir, ".yzimg-part-stale")
	if err := os.WriteFile(tmp, raw, 0600); err != nil {
		t.Fatal(err)
	}
	store.init(dir, cfg, b)
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Fatal("unfinished upload survived restart")
	}
	owner := &Principal{UserID: 1, KeyID: 2, imageOwner: "owner"}
	other := *owner
	other.imageOwner = "replacement"
	if _, err := store.get(&other, f.ID, false); err == nil {
		t.Fatal("reused key id could read previous data")
	}
	pin, e := store.get(owner, f.ID, false)
	if e != nil || store.stats().Memory != 0 {
		t.Fatal(e, store.stats())
	}
	if _, e = store.get(owner, f.ID, true); e != nil {
		t.Fatal(e)
	}
	if _, e = store.get(owner, f.ID, false); e == nil {
		t.Fatal("deleted file remains accessible")
	}
	if _, err := os.Stat(store.path(pin)); !os.IsNotExist(err) {
		t.Fatal("deleted file would reappear at restart")
	}
	for range 3 {
		r, err := store.reader(pin)
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(r)
		r.Close()
		if err != nil || !bytes.Equal(raw, data) {
			t.Fatal("pinned data changed", err)
		}
	}
	if s := store.stats(); s.Memory != pin.Size || s.Hits != 1 {
		t.Fatal(s)
	}
	store.release(pin)
	if s := store.stats(); s.Files != 0 || s.Disk+s.Memory != 0 {
		t.Fatal(s)
	}
	after.init(dir, cfg, b)
	if after.stats().Files != 0 {
		t.Fatal("deleted file restored")
	}
}

func TestImageStoreLimitsAndFailure(t *testing.T) {
	dir := t.TempDir()
	cfg := settings.Defaults().Performance
	cfg.ImageDiskMB = 4
	cfg.ImageCacheMB = 1
	var store imageStore
	store.init(dir, cfg, newBudget(32<<20))
	raw := make([]byte, 1<<20)
	put := func(f *imageFile) *GatewayError { return store.put(f, bytes.NewReader(raw)) }
	f := testDiskImage(1, 1<<20)
	f.Expires = time.Now().Add(-time.Minute)
	if e := put(f); e != nil {
		t.Fatal(e)
	}
	if e := put(testDiskImage(2, 1<<20)); e != nil {
		t.Fatal("expired file took up quota", e)
	}
	if e := put(testDiskImage(3, 1)); e != errImageFull {
		t.Fatal(e)
	}
	store.prune(time.Now().Add(2 * time.Hour))
	if e := store.put(testDiskImage(4, 10), strings.NewReader("short")); e != errImageRead {
		t.Fatal(e)
	}
	if files, err := os.ReadDir(store.dir); err != nil || len(files) != 0 {
		t.Fatal(files, err)
	}
	store.dir = filepath.Join(dir, "unavailable")
	if err := os.WriteFile(store.dir, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if e := put(testDiskImage(5, 10)); e != errImageRead {
		t.Fatal(e)
	}
	if s := store.stats(); s.Files != 0 || s.Memory+s.Disk != 0 || s.Errors != 2 {
		t.Fatal(s)
	}
	cfg.ImageStorage = "memory"
	store.configure(cfg)
	for i := range 4 {
		f := testDiskImage(6+i, 256<<10)
		f.User = uint(i + 1)
		if e := put(f); e != nil {
			t.Fatal(e)
		}
	}
	extra := testDiskImage(10, 1)
	extra.User = 5
	if e := put(extra); e != errImageFull {
		t.Fatal(e)
	}
	if s := store.stats(); s.Memory != 1<<20 || s.Disk != 0 {
		t.Fatal(s)
	}
}

func TestImageStreamRetryAndCancel(t *testing.T) {
	var store imageStore
	store.init(t.TempDir(), settings.Defaults().Performance, newBudget(32<<20))
	f := testDiskImage(1, 128<<10)
	raw := bytes.Repeat([]byte{0xff}, int(f.Size))
	if e := store.put(f, bytes.NewReader(raw)); e != nil {
		t.Fatal(e)
	}
	owner := &Principal{UserID: 1, KeyID: 2, imageOwner: "owner"}
	pin, e := store.get(owner, f.ID, false)
	if e != nil {
		t.Fatal(e)
	}
	plan := imagePlan{store: &store, files: []*imageFile{pin}, marker: []byte("MARK")}
	if !plan.reserve(1 << 20) {
		t.Fatal("budget")
	}
	body := []byte(`{"image":"MARK0000"}`)
	if _, err := plan.wire(nil); err == nil {
		t.Fatal("lost image accepted")
	}
	if _, err := plan.wire(bytes.Repeat(body, 2)); err == nil {
		t.Fatal("duplicate accepted")
	}
	want := `{"image":"` + base64.StdEncoding.EncodeToString(raw) + `"}`
	for _, compressed := range []bool{true, false} {
		r := new(http.Request)
		if err := plan.attach(r, body, compressed); err != nil {
			t.Fatal(err)
		}
		var src io.ReadCloser = r.Body
		if compressed {
			gz, err := gzip.NewReader(src)
			if err != nil {
				t.Fatal(err)
			}
			src = gz
		} else if r.ContentLength != int64(len(want)) {
			t.Fatal("wrong Content-Length")
		}
		got, err := io.ReadAll(src)
		src.Close()
		r.Body.Close()
		if err != nil || string(got) != want {
			t.Fatal(err, len(got))
		}
	}
	r := new(http.Request)
	if err := plan.attach(r, body, false); err != nil {
		t.Fatal(err)
	}
	plan.release()
	if store.stats().Active == 0 {
		t.Fatal("writer lost reservation")
	}
	r.Body.Close()
	for until := time.Now().Add(time.Second); store.stats().Active != 0; {
		if time.Now().After(until) {
			t.Fatal("writer leaked budget")
		}
		time.Sleep(time.Millisecond)
	}
	if used, _ := store.body.stats(); used != 0 {
		t.Fatal(used)
	}
}

func TestImageUploadBudget(t *testing.T) {
	e := newE2E(t, "http://unused.invalid")
	perf := e.g.settings.Get().Performance
	perf.ImageInflightMB = 1
	if err := e.g.settings.SetPerformance(perf); err != nil {
		t.Fatal(err)
	}
	form, ct := testImageForm(t, 1, 1<<20)
	for _, anthropic := range []bool{true, false} {
		w := imageCall(t, e.g, e.key, "POST", "/files", form.String(), ct, anthropic, 503)
		if w.Header().Get("Retry-After") == "" {
			t.Fatal("no retry hint")
		}
		checkImageDrained(t, e.g)
	}
	if stats := e.g.images.stats(); stats.Rejected != 2 || stats.Files != 0 {
		t.Fatal(stats)
	}
}

func TestImageMissingBeforeForward(t *testing.T) {
	e := newE2E(t, "http://unused.invalid")
	form, ct := testImageForm(t, 7, 1024)
	w := imageCall(t, e.g, e.key, "POST", "/files", form.String(), ct, true, 200)
	id := jsonString(jsonObject(w.Body.Bytes()), "id")
	for range 2 {
		imageCall(t, e.g, e.key, "GET", "/files/"+id+"/content", "", "", true, 200)
	}
	if err := os.Truncate(filepath.Join(e.g.images.dir, id+".img"), 0); err != nil {
		t.Fatal(err)
	}
	w = imageMessage(e, id)
	if w.Code != 503 || e.g.images.stats().Errors != 1 {
		t.Fatal(w.Code, w.Body.String())
	}
	w = imageCall(t, e.g, e.key, "GET", "/files/"+id+"/content", "", "", true, 503)
	if w.Header().Get("Content-Length") != "" || w.Header().Get("Content-Type") == "image/png" {
		t.Fatal(w.Header())
	}
	checkImageDrained(t, e.g)
}

func TestImageDiskQuotaPerUser(t *testing.T) {
	var s imageStore
	cfg := settings.Defaults().Performance
	cfg.ImageDiskMB = 16
	s.init(t.TempDir(), cfg, newBudget(256<<20))
	raw := make([]byte, 2<<20)
	for i, user := range []uint{1, 1, 1, 2} {
		f := testDiskImage(i, int64(len(raw)))
		f.User = user
		f.Key = uint(i + 1)
		err := s.put(f, bytes.NewReader(raw))
		if i == 2 {
			if err != errImageFull {
				t.Fatal("third upload from same user should fail", err)
			}
		} else if err != nil {
			t.Fatal(i, err)
		}
	}
	if st := s.stats(); st.Files != 3 || st.Disk != 6<<20 || st.Rejected != 1 {
		t.Fatal(st)
	}
	s.prune(time.Now().Add(2 * time.Hour))
	if err := s.put(testDiskImage(10, int64(len(raw))), bytes.NewReader(raw)); err != nil {
		t.Fatal("quota was not released", err)
	}
}

func TestImageMemoryQuotaPerUser(t *testing.T) {
	var s imageStore
	cfg := settings.Defaults().Performance
	cfg.ImageCacheMB = 16
	cfg.ImageStorage = "memory"
	s.init(t.TempDir(), cfg, newBudget(32<<20))
	raw := make([]byte, 2<<20)
	put := func(key, user int, want *GatewayError) {
		t.Helper()
		f := testDiskImage(key, int64(len(raw)))
		f.User, f.Key = uint(user), uint(key)
		if got := s.put(f, bytes.NewReader(raw)); got != want {
			t.Fatalf("user %d key %d: got %v, want %v", user, key, got, want)
		}
	}
	put(1, 1, nil)
	put(2, 1, nil)
	put(3, 1, errImageFull)
	put(4, 1, errImageFull)
	put(5, 2, nil)
	if st := s.stats(); st.Files != 3 || st.Memory != 6<<20 || st.Disk != 0 || st.Rejected != 2 {
		t.Fatal(st)
	}
	// Existing images survive a decrease. Disk and RAM have separate
	// proportional limits even when a user has images in both stores.
	cfg.ImageCacheMB = 8
	s.configure(cfg)
	put(6, 1, errImageFull)
	cfg.ImageStorage = "disk"
	cfg.ImageDiskMB = 8
	s.configure(cfg)
	put(7, 1, nil)
	cfg.ImageStorage = "memory"
	cfg.ImageCacheMB = 24
	s.configure(cfg)
	put(8, 1, nil)
	put(9, 1, errImageFull)
	if st := s.stats(); st.Memory != 8<<20 || st.Disk != 2<<20 || st.Files != 5 {
		t.Fatal(st)
	}
	s.prune(time.Now().Add(2 * time.Hour))
	put(10, 1, nil)
	if st := s.stats(); st.Files != 1 || st.Memory != 2<<20 || st.Disk != 0 {
		t.Fatal(st)
	}
}
