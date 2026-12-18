package gateway

import (
	"bytes"
	"encoding/base64"
	"io"
	"strings"
	"testing"
	"time"

	"yzapi/internal/settings"
)

// Stored image ownership is independent of the model discovery cache.
// Restart with a fresh index and a new memory budget, retaining only the disk.
func TestImageReviewRestartAndOwnership(t *testing.T) {
	data, err := base64.StdEncoding.DecodeString(pixelPNG)
	if err != nil {
		t.Fatal(err)
	}
	for _, storage := range []string{"disk", "memory"} {
		t.Run(storage, func(t *testing.T) {
			dir := t.TempDir()
			open := func() *imageStore {
				s := new(imageStore)
				s.init(dir, settings.Performance{ImageStorage: storage, ImageDiskMB: 8, ImageCacheMB: 1}, newBudget(32<<20))
				return s
			}
			user := Principal{UserID: 1, KeyID: 2, imageOwner: "test-owner"}
			id := imagePrefix + strings.Repeat("a", 32)
			f := &imageFile{imageMeta: imageMeta{ID: id, Filename: "test.png", MediaType: "image/png", Size: int64(len(data)), User: user.UserID, Key: user.KeyID, Owner: user.imageOwner, Created: time.Now(), Expires: time.Now().Add(time.Hour)}}
			s := open()
			if e := s.put(f, bytes.NewReader(data)); e != nil {
				t.Fatal(e)
			}
			s = open()
			if storage == "memory" {
				if _, e := s.get(&user, id, false); e == nil {
					t.Fatal("memory-only image survived restart")
				}
				return
			}
			for _, other := range []Principal{{UserID: 2, KeyID: 2, imageOwner: user.imageOwner}, {UserID: 1, KeyID: 3, imageOwner: user.imageOwner}, {UserID: 1, KeyID: 2, imageOwner: "different"}} {
				for _, remove := range []bool{false, true} {
					if _, e := s.get(&other, id, remove); e != ErrEndpointNotFound {
						t.Fatal("unexpected image visibility", e)
					}
				}
			}
			pinned, e := s.get(&user, id, false)
			if e != nil {
				t.Fatal(e)
			}
			if _, e := s.get(&user, id, true); e != nil {
				t.Fatal(e)
			}
			if _, e := s.get(&user, id, false); e == nil {
				t.Fatal("deleted image still available")
			}
			r, err := s.reader(pinned)
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(r)
			r.Close()
			s.release(pinned)
			if err != nil || !bytes.Equal(got, data) {
				t.Fatal("in-flight read lost image", err)
			}
			if s.stats().Files != 0 || open().stats().Files != 0 {
				t.Fatal("deleted image came back after restart")
			}
		})
	}
}
