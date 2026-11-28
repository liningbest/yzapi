// Package vector wraps an OpenAI-compatible embeddings endpoint and cosine math.
package vector

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"
)

type Client struct {
	BaseURL string
	APIKey  string
	Model   string
	HTTP    *http.Client
}

func New(baseURL, apiKey, model string, hc *http.Client) *Client {
	if hc == nil {
		hc = &http.Client{Timeout: 60 * time.Second}
	}
	return &Client{BaseURL: NormalizeBaseURL(baseURL), APIKey: apiKey, Model: model, HTTP: hc}
}

// NormalizeBaseURL is the one rule for an embedding endpoint's address: surrounding
// whitespace and every trailing slash removed. The client, the runtime identity and
// the upgrade migration all use it, so "http://host/" and "http://host" are the same
// identity everywhere.
func NormalizeBaseURL(s string) string { return strings.TrimRight(strings.TrimSpace(s), "/") }

type embedReq struct {
	Model string   `json:"model"`
	Input []string `json:"input"`
}

type embedResp struct {
	Data []struct {
		Index     int       `json:"index"`
		Embedding []float32 `json:"embedding"`
	} `json:"data"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// Embed returns one vector per input, in order.
func (c *Client) Embed(ctx context.Context, inputs []string) ([][]float32, error) {
	if c == nil || c.BaseURL == "" {
		return nil, errors.New("vector service is not configured")
	}
	if len(inputs) == 0 {
		return nil, nil
	}
	body, _ := json.Marshal(embedReq{Model: c.Model, Input: inputs})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/embeddings", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.APIKey)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, fmt.Errorf("embeddings: read response: %w", err)
	}
	var er embedResp
	if err := json.Unmarshal(raw, &er); err != nil {
		return nil, fmt.Errorf("embeddings: bad response (%d): %s", resp.StatusCode, truncate(string(raw), 200))
	}
	if resp.StatusCode >= 300 {
		msg := truncate(string(raw), 200)
		if er.Error != nil {
			msg = er.Error.Message
		}
		return nil, fmt.Errorf("embeddings: %d %s", resp.StatusCode, msg)
	}
	out := make([][]float32, len(inputs))
	for _, d := range er.Data {
		if d.Index >= 0 && d.Index < len(out) {
			if len(d.Embedding) == 0 || !isFiniteVec(d.Embedding) {
				return nil, errors.New("embeddings: invalid or empty vector in response")
			}
			out[d.Index] = Normalize(d.Embedding)
		}
	}
	for i := range out {
		if len(out[i]) == 0 {
			return nil, errors.New("embeddings: missing vector in response")
		}
	}
	return out, nil
}

func isFiniteVec(v []float32) bool {
	for _, x := range v {
		if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
			return false
		}
	}
	return true
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// Normalize scales v to unit length so dot product == cosine similarity.
func Normalize(v []float32) []float32 {
	var sum float64
	for _, x := range v {
		f := float64(x)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil
		}
		sum += f * f
	}
	if sum == 0 || math.IsInf(sum, 0) {
		return v
	}
	inv := float32(1 / math.Sqrt(sum))
	out := make([]float32, len(v))
	for i, x := range v {
		out[i] = x * inv
	}
	return out
}

// Dot of two unit vectors is their cosine similarity.
func Dot(a, b []float32) float64 {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	var s float64
	for i := 0; i < n; i++ {
		s += float64(a[i]) * float64(b[i])
	}
	return s
}

func Encode(v []float32) []byte {
	buf := make([]byte, 4*len(v))
	for i, x := range v {
		binary.LittleEndian.PutUint32(buf[i*4:], math.Float32bits(x))
	}
	return buf
}

func Decode(b []byte) []float32 {
	n := len(b) / 4
	v := make([]float32, n)
	for i := 0; i < n; i++ {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[i*4:]))
	}
	return v
}
