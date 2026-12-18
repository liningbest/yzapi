package gateway

import (
	"bytes"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strings"
)

// multipartBody is a parsed multipart/form-data request (image edits / variations):
// every part is kept byte-for-byte so it can be re-encoded toward the upstream with
// only the "model" field replaced.
type multipartBody struct {
	parts          []formPart
	outContentType string // media type of the last encode() result (new boundary)
}

type formPart struct {
	name     string
	filename string
	header   textproto.MIMEHeader // original part headers (Content-Type etc.)
	data     []byte
}

func isMultipart(contentType string) bool {
	mt, _, err := mime.ParseMediaType(contentType)
	return err == nil && mt == "multipart/form-data"
}

// parseMultipart reads the whole form. The body is already bounded by the request
// body limit, so parts are held in memory.
func parseMultipart(body []byte, contentType string) (*multipartBody, error) {
	_, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return nil, err
	}
	boundary := params["boundary"]
	if boundary == "" {
		return nil, errors.New("missing boundary")
	}
	mr := multipart.NewReader(bytes.NewReader(body), boundary)
	f := &multipartBody{}
	for {
		// NextRawPart: NextPart would transparently decode quoted-printable bodies and
		// strip the Content-Transfer-Encoding header, which breaks the "bytes and headers
		// unchanged" contract. Raw parts are forwarded exactly as received.
		p, err := mr.NextRawPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		data, err := io.ReadAll(p)
		if err != nil {
			return nil, err
		}
		f.parts = append(f.parts, formPart{name: p.FormName(), filename: p.FileName(), header: p.Header, data: data})
	}
	if len(f.parts) == 0 {
		return nil, errors.New("empty form")
	}
	return f, nil
}

// field returns the first non-file part with the given name, trimmed.
func (f *multipartBody) field(name string) string {
	for _, p := range f.parts {
		if p.name == name && p.filename == "" {
			return strings.TrimSpace(string(p.data))
		}
	}
	return ""
}

// encode re-serialises the form with a fresh boundary. The "model" field is written
// with the upstream name (or appended when the client omitted it); every other part
// keeps its name, filename, headers and bytes.
func (f *multipartBody) encode(upstreamModel string) ([]byte, error) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	wroteModel := false
	for _, p := range f.parts {
		if p.name == "model" {
			if wroteModel {
				continue // collapse all "model" parts (including file-typed ones) into the rewritten field
			}
			if err := w.WriteField("model", upstreamModel); err != nil {
				return nil, err
			}
			wroteModel = true
			continue
		}
		h := textproto.MIMEHeader{}
		for k, v := range p.header {
			h[k] = append([]string(nil), v...)
		}
		if h.Get("Content-Disposition") == "" {
			cd := `form-data; name="` + escapeQuotes(p.name) + `"`
			if p.filename != "" {
				cd += `; filename="` + escapeQuotes(p.filename) + `"`
			}
			h.Set("Content-Disposition", cd)
		}
		pw, err := w.CreatePart(h)
		if err != nil {
			return nil, err
		}
		if _, err := pw.Write(p.data); err != nil {
			return nil, err
		}
	}
	if !wroteModel {
		if err := w.WriteField("model", upstreamModel); err != nil {
			return nil, err
		}
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	f.outContentType = w.FormDataContentType()
	return buf.Bytes(), nil
}

var quoteEscaper = strings.NewReplacer("\\", "\\\\", `"`, "\\\"")

func escapeQuotes(s string) string { return quoteEscaper.Replace(s) }

// validateUpload inspects the buffered multipart body without making another
// full copy of a potentially large recording. Forward the original boundary.
func validateUpload(body []byte, ct string, info *uploadInfo) *GatewayError {
	_, params, err := mime.ParseMediaType(ct)
	invalid := newErr(400, "invalid_upload", "Expected one non-empty file. Use purpose=user_data for native Files or upload a PNG, JPEG, GIF or WebP image")
	if err != nil || params["boundary"] == "" {
		return invalid
	}
	mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	seen := map[string]bool{}
	for {
		p, err := mr.NextRawPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return invalid
		}
		name := p.FormName()
		if seen[name] || p.Header.Get("Content-Transfer-Encoding") != "" {
			return invalid
		}
		seen[name] = true
		switch name {
		case "file":
			var prefix [16]byte
			count, err := io.ReadFull(p, prefix[:])
			if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
				return invalid
			}
			n, err := io.Copy(io.Discard, p)
			info.size = n + int64(count)
			info.mp4 = strings.HasSuffix(strings.ToLower(p.FileName()), ".mp4") || strings.EqualFold(p.Header.Get("Content-Type"), "video/mp4")
			info.filename = p.FileName()
			switch mimeType := http.DetectContentType(prefix[:count]); mimeType {
			case "image/png", "image/jpeg", "image/gif", "image/webp":
				info.imageType = mimeType
			}
			info.ftyp = count >= 12 && string(prefix[4:8]) == "ftyp"
			// SDK uploads can omit the extension and use application/octet-stream.
			if info.ftyp {
				switch string(prefix[8:12]) {
				case "isom", "iso2", "iso3", "iso4", "iso5", "iso6", "iso7", "iso8", "iso9", "mp41", "mp42", "avc1", "M4V ", "dash":
					info.mp4 = true
				}
			}
			if err != nil || info.size == 0 || p.FileName() == "" && info.imageType == "" {
				return invalid
			}
		case "purpose", "expires_after[anchor]", "expires_after[seconds]", "expires_in_seconds":
			data, err := io.ReadAll(io.LimitReader(p, 128))
			if err != nil || len(data) == 128 || p.FileName() != "" {
				return invalid
			}
			switch name {
			case "purpose":
				info.purpose = string(data)
			case "expires_after[anchor]":
				info.anchor = string(data)
			case "expires_after[seconds]", "expires_in_seconds":
				info.seconds = string(data)
			}
		default:
			return invalid
		}
	}
	info.hasExpiry = seen["expires_after[anchor]"] || seen["expires_after[seconds]"]
	if seen["expires_in_seconds"] {
		// Anthropic Files uses a single relative expiry. Keep OpenAI
		// and video forms unambiguous and preserve native upload routing.
		if info.hasExpiry || info.imageType == "" || seen["purpose"] {
			return invalid
		}
		info.hasExpiry, info.anchor = true, "created_at"
	}
	if !seen["file"] {
		return invalid
	}
	if info.purpose == "user_data" && info.filename != "" {
		return nil
	}
	if info.imageType == "" || seen["purpose"] && info.purpose != "vision" && info.purpose != "assistants" && info.purpose != "user_data" {
		return invalid
	}
	info.local = true
	return nil
}
