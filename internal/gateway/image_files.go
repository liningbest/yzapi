package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"yzapi/internal/model"
)

// Apply an inactivity deadline only to the Messages upload path. A large
// progressing upload can take longer. A partial body can never become a file.
type uploadReader struct {
	io.Reader
	controller       *http.ResponseController
	idle             time.Duration
	received         int64
	active, timedOut bool
}

func (r *uploadReader) Read(b []byte) (int, error) {
	r.active = r.controller.SetReadDeadline(time.Now().Add(r.idle)) == nil
	n, err := r.Reader.Read(b)
	r.received += int64(n)
	var ne net.Error
	r.timedOut = errors.As(err, &ne) && ne.Timeout()
	return n, err
}

const imagePrefix = "file_yzimg_"

func messagesFiles(r *http.Request) bool {
	return r.Header.Get("anthropic-version") != "" || strings.Contains(r.Header.Get("anthropic-beta"), "files-api-") || DetectClient(r.Header) == "deepseek-harness"
}

func (r *request) markFileRequest() {
	r.log.APIType = "files"
	if messagesFiles(r.r) || r.r.Method == http.MethodGet && (r.r.URL.Query().Has("after_id") || r.r.URL.Query().Has("before_id")) {
		r.anthropic = true
		r.log.ClientProtocol = model.ProtoAnthropicMessages
	}
}

func (r *request) hasNativeFileRoute() bool {
	names := []string{r.model}
	if mg := r.snap.GroupByName(r.model); mg != nil {
		names = mg.Models
	}
	for _, name := range names {
		ups := r.snap.UpstreamsFor(name)
		if len(ups) == 0 {
			ups = r.snap.PassthroughFor(model.TypeText)
		}
		for _, u := range ups {
			if route, _ := u.uploadRoute(name, r.upload); route != noUpload {
				return true
			}
		}
	}
	return false
}

func (s *imageStore) list(req *request, asc bool) []*imageFile {
	q := req.r.URL.Query()
	purpose := q.Get("purpose")
	now := time.Now()
	s.mu.Lock()
	var out []*imageFile
	for _, f := range s.files {
		if !f.removed && f.ownedBy(req.principal) && f.Expires.After(now) && (f.Purpose == "") == req.anthropic && (purpose == "" || purpose == f.Purpose) {
			out = append(out, f)
		}
	}
	s.mu.Unlock()
	slices.SortFunc(out, func(a, b *imageFile) int {
		if !asc {
			a, b = b, a
		}
		if c := a.Created.Compare(b.Created); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

func (g *Gateway) storeImage(req *request) {
	if req.reserved > 0 {
		if !g.images.chargeWeight(req.reserved, true) {
			req.w.Header().Set("Retry-After", "1")
			g.fail(req, ErrMemoryBudget)
			return
		}
		req.imageWeight, req.reserved = req.reserved, 0
	}
	release, e := g.acquire(req)
	if e != nil {
		g.fail(req, e)
		return
	}
	defer release()
	u := req.upload
	ttl := max(1, g.settings.Get().Performance.ImageTTLSeconds)
	if u.hasExpiry {
		seconds, err := strconv.Atoi(u.seconds)
		if err != nil || seconds < 1 || seconds > 2592000 || u.anchor != "created_at" {
			g.fail(req, newErr(400, "invalid_expiry", "Use expires_after[anchor]=created_at and 1 to 2592000 seconds"))
			return
		}
		ttl = seconds
	}
	if len(u.filename) > 512 {
		g.fail(req, newErr(400, "invalid_upload", "Image filename too long"))
		return
	}
	if u.filename == "" {
		u.filename = "image." + strings.TrimPrefix(u.imageType, "image/")
	}
	if req.anthropic || u.purpose == "" {
		u.purpose = ""
		req.anthropic = true
		req.log.ClientProtocol = model.ProtoAnthropicMessages
	}
	// Reuse the bounded multipart request. Stream the part directly into
	// the selected store without a second full-size allocation in disk mode.
	_, params, _ := mime.ParseMediaType(req.form.outContentType)
	mr := multipart.NewReader(bytes.NewReader(req.body), params["boundary"])
	for {
		part, err := mr.NextRawPart()
		if err != nil {
			g.fail(req, newErr(400, "invalid_upload", "Incomplete image part"))
			return
		}
		if part.FormName() != "file" {
			continue
		}
		now := time.Now()
		f := &imageFile{imageMeta: imageMeta{
			ID:       imagePrefix + strings.ReplaceAll(uuid.NewString(), "-", ""),
			Filename: u.filename, MediaType: u.imageType, Purpose: u.purpose,
			User: req.principal.UserID, Key: req.principal.KeyID, Owner: req.principal.imageOwner,
			Created: now, Expires: now.Add(time.Duration(ttl) * time.Second), Size: u.size,
		}}
		if err := g.images.put(f, part); err != nil {
			req.w.Header().Set("Retry-After", "2")
			g.fail(req, err)
			return
		}
		g.fileJSON(req, f.metadata())
		return
	}
}

func (g *Gateway) fileJSON(req *request, v any) {
	req.w.Header().Set("Content-Type", "application/json")
	req.w.Header().Set("Cache-Control", "no-store")
	err := json.NewEncoder(req.w).Encode(v)
	g.finishTaskCall(req, 200, err)
}

func (g *Gateway) imageResource(req *request, id, sub string) {
	release := g.admitFileRead(req)
	if release == nil {
		return
	}
	defer release()
	deleting := req.r.Method == http.MethodDelete
	if deleting && sub != "" {
		g.fail(req, ErrEndpointNotFound)
		return
	}
	f, e := g.images.get(req.principal, id, deleting)
	if e != nil {
		g.fail(req, e)
		return
	}
	if !deleting {
		defer g.images.release(f)
	}
	switch {
	case deleting:
		if f.Purpose == "" {
			g.fileJSON(req, map[string]any{"id": id, "type": "file_deleted"})
		} else {
			g.fileJSON(req, map[string]any{"id": id, "object": "file", "deleted": true})
		}
	case sub == "/content":
		if !g.images.available(f) {
			g.fail(req, errImageRead)
			return
		}
		req.w.Header().Set("Cache-Control", "no-store")
		req.w.Header().Set("X-Content-Type-Options", "nosniff")
		src, err := g.images.reader(f)
		if err != nil {
			g.fail(req, errImageRead)
			return
		}
		defer src.Close()
		req.w.Header().Set("Content-Length", strconv.FormatInt(f.Size, 10))
		req.w.Header().Set("Content-Type", f.MediaType)
		req.w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": f.Filename}))
		_, err = io.CopyN(req.w, src, f.Size)
		g.finishTaskCall(req, 200, err)
	case sub == "":
		g.fileJSON(req, f.metadata())
	default:
		g.fail(req, ErrEndpointNotFound)
	}
}
