package api

import "testing"

func TestImageStorageSettings(t *testing.T) {
	s := auditServer(t)
	p := s.st.Get().Performance
	if p.ImageStorage != "disk" || p.ImageCacheMB != 32 || p.ImageDiskMB != 2048 || p.ImageTTLSeconds != 3600 {
		t.Fatal(p)
	}
	for _, v := range []map[string]any{
		{"image_storage": "bogus"}, {"image_storage": "memory", "image_cache_mb": 0},
		{"image_disk_mb": 0}, {"image_cache_mb": 257}, {"image_ttl_seconds": 0}, {"image_inflight_mb": -1},
	} {
		if w := auditCall(s.putPerformance, nil, 0, v); w.Code != 400 {
			t.Fatalf("%v: %d", v, w.Code)
		}
	}
	p.ImageCacheMB = 0
	p.ImageInflightMB = 16
	if w := auditCall(s.putPerformance, nil, 0, p); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := auditCall(s.putPerformance, nil, 0, map[string]any{"max_body_memory_mb": 256}); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	got := s.st.Get().Performance
	if got.ImageStorage != "disk" || got.ImageCacheMB != 0 || got.ImageInflightMB != 16 || got.MaxBodyMemoryMB != 256 {
		t.Fatal(got)
	}
}
