package gateway

import (
	"bufio"
	"bytes"
	"container/list"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"yzapi/internal/settings"
)

var (
	errInvalidImageFile = errors.New("invalid temporary image file")
	errImageRead        = newErr(503, "image_unavailable", "Image unavailable. Retry or upload again.")
	errImageFull        = newErr(503, "image_store_full", "Image storage full. Delete old images or send inline images.")
)

// Each private disk file contains one bounded JSON header and exactly Size
// bytes. Only complete files are published. Never index files by client names.
type imageMeta struct {
	ID, Filename, MediaType, Purpose string
	User, Key                        uint
	Owner                            string
	Created, Expires                 time.Time
	Size                             int64
}

type imageFile struct {
	imageMeta
	// All mutable fields below are protected by imageStore.mu.
	disk, removed, hot, loading bool
	refs                        int
	offset                      int64
	data                        []byte
	lru                         *list.Element
}

func (f *imageFile) ownedBy(p *Principal) bool {
	return f.User == p.UserID && f.Key == p.KeyID && f.Owner == p.imageOwner
}

func (f *imageFile) metadata() map[string]any {
	if f.Purpose == "" {
		return map[string]any{"id": f.ID, "type": "file", "filename": f.Filename, "mime_type": f.MediaType, "size_bytes": f.Size, "created_at": f.Created.UTC().Format(time.RFC3339), "downloadable": true}
	}
	return map[string]any{"id": f.ID, "object": "file", "filename": f.Filename, "bytes": f.Size, "created_at": f.Created.Unix(), "expires_at": f.Expires.Unix(), "purpose": f.Purpose, "status": "processed"}
}

type ImageStats struct {
	Files    int   `json:"files"`
	Disk     int64 `json:"disk_bytes"`
	Memory   int64 `json:"memory_bytes"`
	Active   int64 `json:"inflight_bytes"`
	Limit    int64 `json:"inflight_limit_bytes"`
	Rejected int64 `json:"rejected"`
	Hits     int64 `json:"cache_hits"`
	Errors   int64 `json:"storage_errors"`
}

type imageQuota struct {
	bytes, disk int64
	count       int
}

type imageStore struct {
	mu                  sync.Mutex
	dir                 string
	files               map[string]*imageFile
	users               map[uint]imageQuota
	lru                 list.List
	diskLimit, memLimit int64
	memoryOnly          bool
	lastSweep           time.Time
	body                *budget
	ImageStats
}

func (s *imageStore) stats() ImageStats { s.mu.Lock(); defer s.mu.Unlock(); return s.ImageStats }

func (s *imageStore) configure(p settings.Performance) {
	_, b := s.body.stats()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.memoryOnly = p.ImageStorage == "memory"
	s.diskLimit = int64(max(1, min(1048576, p.ImageDiskMB))) << 20
	s.memLimit = int64(max(0, min(256, p.ImageCacheMB))) << 20
	s.Limit = min(b/2, 512<<20)
	if p.ImageInflightMB > 0 {
		s.Limit = min(b, int64(min(65536, p.ImageInflightMB))<<20)
	}
	s.makeRoom(0)
}

func (s *imageStore) init(root string, p settings.Performance, b *budget) {
	s.body = b
	s.files = make(map[string]*imageFile)
	s.users = make(map[uint]imageQuota)
	s.configure(p)
	if root == "" {
		return
	}
	s.dir = filepath.Join(root, "data", "image-files")
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		s.Errors++
		slog.Warn("image index unavailable", "error", err)
		return
	}
	// This directory belongs to one gateway. An unfinished upload was never
	// acknowledged and cannot appear in a list, even after an abrupt restart.
	for _, e := range entries {
		name := e.Name()
		if !e.Type().IsRegular() {
			continue
		}
		if strings.HasPrefix(name, ".yzimg-part-") || strings.HasPrefix(name, ".yzimg-gone-") {
			s.unlink(filepath.Join(s.dir, name))
			continue
		}
		id, ok := strings.CutSuffix(name, ".img")
		if !ok || !strings.HasPrefix(id, imagePrefix) || len(id) != len(imagePrefix)+32 || !validTaskID(id) {
			continue
		}
		path := filepath.Join(s.dir, name)
		f, err := readImageHeader(path, id)
		if err != nil {
			s.Errors++
			slog.Warn("unreadable image header", "id", id)
			// Only discard demonstrably malformed files in our private
			// namespace. Preserve data on permission or transient I/O errors.
			if errors.Is(err, errInvalidImageFile) || errors.Is(err, io.EOF) || errors.Is(err, bufio.ErrBufferFull) {
				s.unlink(path)
			}
			continue
		}
		if !f.Expires.After(time.Now()) {
			s.unlink(path)
			continue
		}
		s.files[id] = f
		s.charge(f, 1)
	}
}

func readImageHeader(path, id string) (*imageFile, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	line, err := bufio.NewReaderSize(file, 8192).ReadSlice('\n')
	if err != nil {
		return nil, err
	}
	f := &imageFile{disk: true, offset: int64(len(line))}
	st, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if json.Unmarshal(line, &f.imageMeta) != nil || f.ID != id || f.Size <= 0 || f.Size > 128<<20 || f.Size+f.offset != st.Size() || f.Owner == "" {
		return nil, errInvalidImageFile
	}
	switch f.MediaType {
	case "image/jpeg", "image/png", "image/gif", "image/webp":
	default:
		return nil, errInvalidImageFile
	}
	return f, nil
}

// Account for pending uploads and deleted images still being transmitted.
func (s *imageStore) charge(f *imageFile, delta int) {
	q := s.users[f.User]
	q.bytes += f.Size * int64(delta)
	q.count += delta
	if f.disk {
		q.disk += f.Size * int64(delta)
	}
	if q.count == 0 {
		delete(s.users, f.User)
	} else {
		s.users[f.User] = q
	}
	s.Files += delta
	if f.disk {
		s.Disk += f.Size * int64(delta)
	} else {
		s.Memory += f.Size * int64(delta)
	}
}

func (s *imageStore) put(f *imageFile, r io.Reader) *GatewayError {
	s.mu.Lock()
	f.disk = !s.memoryOnly
	fits := func() bool {
		q := s.users[f.User]
		if q.bytes+f.Size > 128<<20 || q.count >= 1024 || s.Files >= 8192 {
			return false
		}
		if f.disk {
			// Leave space for other users even on small volumes. The
			// absolute 128 MiB user limit also applies across mode changes.
			return q.disk+f.Size <= s.diskLimit/4 && s.Disk+f.Size <= s.diskLimit
		}
		// Only memory-only files consume a user's RAM quota. Disk files
		// and their evictable cache entries must not count against it.
		return q.bytes-q.disk+f.Size <= s.memLimit/4 && s.makeRoom(f.Size)
	}
	// Reclaim expired files on demand, without scanning the entire index for
	// every rejected upload during a burst.
	ok := fits()
	if !ok && time.Since(s.lastSweep) >= time.Second {
		s.pruneLocked(time.Now())
		ok = fits()
	}
	if !ok {
		s.Rejected++
		s.mu.Unlock()
		return errImageFull
	}
	s.charge(f, 1)
	s.mu.Unlock()
	var err error
	if f.disk {
		err = s.writeDisk(f, r)
	} else {
		f.data = make([]byte, f.Size)
		_, err = io.ReadFull(r, f.data)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.charge(f, -1)
		s.Errors++
		slog.Warn("image write failed", "error", err)
		return errImageRead
	}
	s.files[f.ID] = f
	return nil
}

func (s *imageStore) path(f *imageFile) string { return filepath.Join(s.dir, f.ID+".img") }

func (s *imageStore) writeDisk(f *imageFile, r io.Reader) error {
	if s.dir == "" {
		return errors.New("missing data directory")
	}
	if err := os.MkdirAll(s.dir, 0700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.dir, ".yzimg-part-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	header, err := json.Marshal(f.imageMeta)
	if err == nil {
		header = append(header, '\n')
		f.offset = int64(len(header))
		_, err = tmp.Write(header)
	}
	if err == nil {
		_, err = io.CopyN(tmp, r, f.Size)
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), s.path(f))
}

// Only unpinned cache entries may be evicted. Memory-only originals are
// never evicted to admit a new upload.
func (s *imageStore) makeRoom(n int64) bool {
	for e := s.lru.Back(); s.Memory+n > s.memLimit && e != nil; {
		prev := e.Prev()
		f := e.Value.(*imageFile)
		if f.refs == 0 {
			s.dropCache(f)
		}
		e = prev
	}
	return s.Memory+n <= s.memLimit
}

func (s *imageStore) dropCache(f *imageFile) {
	if f.lru != nil {
		s.Memory -= f.Size
		s.lru.Remove(f.lru)
		f.lru = nil
		f.data = nil
	}
}

func (s *imageStore) unlink(path string) bool {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		s.Errors++
		slog.Warn("image cleanup failed", "error", err)
		return false
	}
	return true
}

func (s *imageStore) tombstone(f *imageFile) string {
	return filepath.Join(s.dir, ".yzimg-gone-"+f.ID)
}

// A deleted file stays readable to pinned requests, but cannot be restored
// into the live index after a restart.
func (s *imageStore) remove(f *imageFile) bool {
	if f.disk {
		if f.refs > 0 {
			if !f.removed {
				if err := os.Rename(s.path(f), s.tombstone(f)); err != nil && !errors.Is(err, os.ErrNotExist) {
					s.Errors++
					return false
				}
			}
		} else {
			path := s.path(f)
			if f.removed {
				path = s.tombstone(f)
			}
			if !s.unlink(path) {
				return false
			}
		}
	}
	f.removed = true
	if f.refs == 0 {
		delete(s.files, f.ID)
		s.dropCache(f)
		s.charge(f, -1)
	}
	return true
}

func (s *imageStore) prune(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(now)
}

func (s *imageStore) pruneLocked(now time.Time) {
	s.lastSweep = now
	for _, f := range s.files {
		if f.removed || !f.Expires.After(now) {
			s.remove(f)
		}
	}
}

func (s *imageStore) get(p *Principal, id string, remove bool) (*imageFile, *GatewayError) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.files[id]
	if f == nil || f.removed || !f.ownedBy(p) || !f.Expires.After(time.Now()) {
		return nil, ErrEndpointNotFound
	}
	if remove {
		if !s.remove(f) {
			return nil, errImageRead
		}
	} else {
		f.refs++
	}
	return f, nil
}

func (s *imageStore) release(f *imageFile) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f.refs--
	if f.refs == 0 && f.removed {
		s.remove(f)
	}
	if s.Memory > s.memLimit {
		s.makeRoom(0)
	}
}

// Validate even a warm disk file before committing download headers or
// contacting the upstream. A cached copy can outlive the disk payload.
func (s *imageStore) available(f *imageFile) bool {
	if !f.disk {
		return true
	}
	info, err := os.Stat(s.path(f))
	if errors.Is(err, os.ErrNotExist) {
		info, err = os.Stat(s.tombstone(f))
	}
	if err == nil && info.Mode().IsRegular() && info.Size() == f.offset+f.Size {
		return true
	}
	s.mu.Lock()
	s.Errors++
	s.mu.Unlock()
	return false
}

// The caller pins f until the reader is closed. First reads stream from
// disk. A second read can promote a small file; concurrent readers never
// allocate a second cache entry or hold the store lock during data transfer.
func (s *imageStore) reader(f *imageFile) (io.ReadCloser, error) {
	s.mu.Lock()
	if f.data != nil {
		if f.lru != nil {
			s.lru.MoveToFront(f.lru)
			s.Hits++
		}
		src := bytes.NewReader(f.data)
		s.mu.Unlock()
		return io.NopCloser(src), nil
	}
	load := f.hot && !f.loading && f.Size <= min(4<<20, s.memLimit/4) && s.makeRoom(f.Size)
	f.hot = true
	if load {
		f.loading = true
		s.Memory += f.Size
	}
	s.mu.Unlock()
	file, err := os.Open(s.path(f))
	if errors.Is(err, os.ErrNotExist) {
		// A concurrent delete may have renamed the pinned file.
		file, err = os.Open(s.tombstone(f))
	}
	if err == nil {
		_, err = file.Seek(f.offset, io.SeekStart)
	}
	if err == nil && !load {
		return file, nil
	}
	var data []byte
	if err == nil {
		data = make([]byte, f.Size)
		_, err = io.ReadFull(file, data)
	}
	if file != nil {
		file.Close()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if load {
		f.loading = false
	}
	if err != nil {
		if load {
			s.Memory -= f.Size
		}
		s.Errors++
		return nil, err
	}
	f.data = data
	f.lru = s.lru.PushFront(f)
	return io.NopCloser(bytes.NewReader(data)), nil
}
