package gateway

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// A plan pins each referenced file, including during retries. HTTP transports
// may read a body asynchronously after Do returns, so writers own a reference.
type imagePlan struct {
	store            *imageStore
	marker           []byte
	files            []*imageFile
	expanded, weight int64
	writers          atomic.Int64
}

func (r *request) inputSize() int64 {
	if r.expandedBytes != 0 {
		return r.expandedBytes
	}
	return int64(len(r.body))
}

func (s *imageStore) reserveWeight(n int64) bool {
	return s.chargeWeight(n, false)
}

// Some multipart requests can only be identified as local images after
// validation. Transfer their existing body reservation without double billing.
func (s *imageStore) chargeWeight(n int64, bodyReserved bool) bool {
	if n <= 0 {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if n > s.Limit-s.Active || (!bodyReserved && !s.body.tryReserve(n)) {
		s.Rejected++
		return false
	}
	s.Active += n
	return true
}

func (s *imageStore) releaseWeight(n int64) {
	if n == 0 {
		return
	}
	s.mu.Lock()
	s.Active -= n
	s.mu.Unlock()
	s.body.release(n)
}

func (p *imagePlan) reserve(n int64) bool {
	if !p.store.reserveWeight(n) {
		return false
	}
	p.weight = n
	return true
}

func (p *imagePlan) release() {
	// The request's own reference is implicit (zero additional writers).
	if p.writers.Add(-1) != -1 {
		return
	}
	for _, f := range p.files {
		p.store.release(f)
	}
	p.store.releaseWeight(p.weight)
}

// Reserve extra work only for local file expansion. Inline clients have
// already queued on the normal body budget and must retain that admission.
func (g *Gateway) reserveImageConversion(r *request, proto, baseURL string) bool {
	if r.images == nil {
		return true
	}
	var weight int64
	if r.proto != proto {
		weight = 8 * int64(len(r.body))
	}
	if shouldGzipHost(baseURL, g.settings.Get().Performance.UpstreamGzipHosts) {
		weight += 2 << 20
	}
	if weight <= r.imageWeight {
		return true
	}
	if !g.images.reserveWeight(weight - r.imageWeight) {
		return false
	}
	r.imageWeight = weight
	return true
}

func appendIndex(dst []byte, i int) []byte {
	// Four ASCII hex digits are safe in JSON strings and data URLs.
	const digits = "0123456789abcdef"
	return append(dst, digits[i>>12], digits[i>>8&15], digits[i>>4&15], digits[i&15])
}

type wirePart struct {
	prefix []byte
	file   *imageFile
}

type imageWire struct {
	parts  []wirePart
	tail   []byte
	length int64
}

// Recompute offsets *after* protocol conversion and model rewriting. Fail
// closed if a converter has lost or duplicated an image.
func (p *imagePlan) wire(body []byte) (imageWire, error) {
	wire := imageWire{length: int64(len(body))}
	seen := make([]bool, len(p.files))
	invalid := errors.New("image reference lost during protocol conversion")
	for {
		i := bytes.Index(body, p.marker)
		if i < 0 {
			break
		}
		end := i + len(p.marker) + 4
		if end > len(body) {
			return wire, invalid
		}
		idx, err := strconv.ParseUint(string(body[end-4:end]), 16, 16)
		if err != nil || int(idx) >= len(p.files) || seen[idx] {
			return wire, invalid
		}
		seen[idx] = true
		f := p.files[idx]
		wire.parts = append(wire.parts, wirePart{body[:i], f})
		wire.length += int64(base64.StdEncoding.EncodedLen(int(f.Size)) - len(p.marker) - 4)
		body = body[end:]
	}
	if len(wire.parts) != len(p.files) {
		return wire, invalid
	}
	wire.tail = body
	return wire, nil
}

func (p *imagePlan) write(out io.Writer, wire imageWire) error {
	w := bufio.NewWriterSize(out, 32<<10)
	for _, piece := range wire.parts {
		if _, err := w.Write(piece.prefix); err != nil {
			return err
		}
		src, err := p.store.reader(piece.file)
		if err != nil {
			return err
		}
		enc := base64.NewEncoder(base64.StdEncoding, w)
		_, err = io.CopyN(enc, src, piece.file.Size)
		src.Close()
		if err != nil {
			return err
		}
		if err = enc.Close(); err != nil {
			return err
		}
	}
	if _, err := w.Write(wire.tail); err != nil {
		return err
	}
	return w.Flush()
}

func (p *imagePlan) attach(req *http.Request, body []byte, compressed bool) error {
	wire, err := p.wire(body)
	if err != nil {
		return err
	}
	reader, writer := io.Pipe()
	req.Body = reader
	req.GetBody = nil
	req.ContentLength = wire.length
	if compressed {
		req.ContentLength = -1
	}
	p.writers.Add(1)
	go func() {
		defer p.release()
		var out io.Writer = writer
		var gz *gzip.Writer
		if compressed {
			gz = gzipWriterPool.Get().(*gzip.Writer)
			gz.Reset(writer)
			out = gz
		}
		err := p.write(out, wire)
		if gz != nil {
			if e := gz.Close(); err == nil {
				err = e
			}
			gz.Reset(io.Discard)
			gzipWriterPool.Put(gz)
		}
		writer.CloseWithError(err)
	}()
	return nil
}

func writeImageWS(ctx context.Context, c *websocket.Conn, body []byte, p *imagePlan) error {
	if p == nil {
		return writeWS(ctx, c, body)
	}
	wire, err := p.wire(body)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	w, err := c.Writer(ctx, websocket.MessageText)
	if err != nil {
		return err
	}
	if err = p.write(w, wire); err != nil {
		c.CloseNow()
		return err
	}
	return w.Close()
}
