package gateway

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"strings"
)

var (
	errDuplicateKey = errors.New("duplicate JSON key")
	errInvalidJSON  = errors.New("invalid JSON")
	errJSONBOM      = errors.New("UTF-8 BOM is not allowed in JSON body")
)

type byteSpan struct {
	start int
	end   int
}

func (s byteSpan) valid() bool { return s.end > s.start }

// jsonScan holds metadata extracted in a single pass over a JSON request body
// without allocating a map[string]json.RawMessage.
type jsonScan struct {
	backgroundOptions                 byteSpan
	closeBrace                        int // index of the root object's closing '}'
	hasFields                         bool
	modelSpan                         byteSpan // byte span of the JSON value for top-level "model" (including quotes)
	model                             string
	hasModel                          bool
	stream                            bool
	streamOptionsSpan                 byteSpan
	includeUsage                      bool
	hasImageRef, hasOtherFileID       bool
	hasPrevRespID                     bool
	previousID                        string
	explicitStore                     bool
	background, noStore, audio, video bool
	fileIDs                           []string
	cacheOptions, tools, maxOutput    byteSpan
	shortTTL, longTTL, defaultTTL     bool
	serviceTierSpan                   byteSpan
	configUpdate                      bool
	reasoningSpan                     byteSpan
	effortSpan                        byteSpan
	thinkingSpan                      byteSpan
	outputConfigSpan                  byteSpan
	generationConfigSpan              byteSpan
	cacheControlSpan                  byteSpan
	hasCacheControl                   bool
	messagesSpan                      byteSpan
	inputSpan                         byteSpan
	contentsSpan                      byteSpan
	systemSpan                        byteSpan
	instructionsSpan                  byteSpan
	metadataSpan                      byteSpan
	promptCacheKey                    string
	sessionID                         string
}

// scanRequestJSON validates JSON syntax, rejects UTF-8 BOM and duplicate keys
// at every nesting depth (preventing billing/allowlist smuggling), and records
// top-level field byte spans for zero-copy passthrough and splice rewriting.
func scanRequestJSON(b []byte) (jsonScan, error) {
	return scanJSONFields(b, true)
}

func scanJSONFields(b []byte, references bool) (jsonScan, error) {
	var res jsonScan
	if len(b) >= 3 && b[0] == 0xEF && b[1] == 0xBB && b[2] == 0xBF {
		return res, errJSONBOM
	}
	sc := jsonScanner{b: b, result: &res, references: references}
	sc.skipWS()
	if sc.pos >= len(b) || b[sc.pos] != '{' {
		return res, errInvalidJSON
	}
	if err := sc.scanObject(0, &res); err != nil {
		return res, err
	}
	sc.skipWS()
	if sc.pos != len(b) {
		return res, errInvalidJSON
	}
	return res, nil
}

// Follow only protocol fields. Schema examples, metadata and tool arguments
// can contain arbitrary JSON with names identical to resource references.
type referenceScope uint8

const (
	scopeNone referenceScope = iota
	scopeItem
	scopeContent
	scopeTool
	scopeContainer
	scopeFile
)

func childScope(depth int, parent referenceScope, k rawKey) referenceScope {
	switch {
	case depth == 0:
		if keyIs(k, "input") || keyIs(k, "messages") {
			return scopeItem
		}
		if keyIs(k, "tools") {
			return scopeTool
		}
	case parent == scopeItem:
		if keyIs(k, "content") || keyIs(k, "output") {
			return scopeContent
		}
	case parent == scopeTool:
		if keyIs(k, "container") {
			return scopeContainer
		}
		if keyIs(k, "tools") {
			return scopeTool
		}
	case parent == scopeContent:
		if keyIs(k, "file") || keyIs(k, "input_audio") || keyIs(k, "input_video_reference") {
			return scopeFile
		}
	}
	return scopeNone
}

type jsonScanner struct {
	result     *jsonScan
	scope      referenceScope
	references bool
	b          []byte
	pos        int
}

const maxJSONDepth = 256

func (s *jsonScanner) skipWS() {
	b := s.b
	p := s.pos
	n := len(b)
	for p < n {
		switch b[p] {
		case ' ', '\t', '\r', '\n':
			p++
		default:
			s.pos = p
			return
		}
	}
	s.pos = p
}

type rawKey struct {
	raw     []byte // raw bytes inside quotes (no escape)
	decoded string // non-empty only when the key had JSON escapes
}

func (k rawKey) equal(other rawKey) bool {
	if k.decoded == "" && other.decoded == "" {
		return bytes.Equal(k.raw, other.raw)
	}
	return k.str() == other.str()
}

func (k rawKey) str() string {
	if k.decoded != "" {
		return k.decoded
	}
	return string(k.raw)
}

func (s *jsonScanner) scanObject(depth int, root *jsonScan) error {
	if depth > maxJSONDepth {
		return errInvalidJSON
	}
	s.pos++ // skip '{'
	s.skipWS()
	if s.pos >= len(s.b) {
		return errInvalidJSON
	}
	if s.b[s.pos] == '}' {
		if depth == 0 && root != nil {
			root.closeBrace = s.pos
		}
		s.pos++
		return nil
	}

	// Fast stack-allocated uniqueness tracker for <=16 keys (0 heap allocations);
	// spills to a map only for larger objects.
	var small [16]rawKey
	smallN := 0
	var large map[string]struct{}

	for {
		if s.pos >= len(s.b) || s.b[s.pos] != '"' {
			return errInvalidJSON
		}
		keyStart := s.pos
		hasEsc, err := s.scanString()
		if err != nil {
			return err
		}
		keyEnd := s.pos
		var rk rawKey
		if hasEsc {
			var dec string
			if err := json.Unmarshal(s.b[keyStart:keyEnd], &dec); err != nil {
				return errInvalidJSON
			}
			rk.decoded = dec
		} else {
			rk.raw = s.b[keyStart+1 : keyEnd-1]
		}

		// Duplicate key detection.
		if large != nil {
			ks := rk.str()
			if _, dup := large[ks]; dup {
				return errDuplicateKey
			}
			large[ks] = struct{}{}
		} else {
			for i := 0; i < smallN; i++ {
				if small[i].equal(rk) {
					return errDuplicateKey
				}
			}
			if smallN < len(small) {
				small[smallN] = rk
				smallN++
			} else {
				large = make(map[string]struct{}, 32)
				for i := 0; i < smallN; i++ {
					large[small[i].str()] = struct{}{}
				}
				large[rk.str()] = struct{}{}
			}
		}

		s.skipWS()
		if s.pos >= len(s.b) || s.b[s.pos] != ':' {
			return errInvalidJSON
		}
		s.pos++ // skip ':'
		s.skipWS()
		valStart := s.pos
		parent := s.scope
		if s.references {
			// Reject ambiguous casing only on protocol control fields.
			if depth == 0 {
				for _, field := range [...]string{"input", "reasoning", "reasoning_effort", "background", "max_output_tokens"} {
					if !keyIs(rk, field) && strings.EqualFold(rk.str(), field) {
						return errInvalidJSON
					}
				}
			}
			if parent == scopeItem && depth == 2 && !keyIs(rk, "type") && strings.EqualFold(rk.str(), "type") {
				return errInvalidJSON
			}
			s.scope = childScope(depth, parent, rk)
		}
		if err := s.scanValue(depth + 1); err != nil {
			return err
		}
		s.scope = parent
		valEnd := s.pos
		if s.result != nil && !s.references && (keyIs(rk, "fileUri") || keyIs(rk, "file_uri")) && valEnd-valStart <= 1200 && s.b[valStart] == '"' {
			uri, _ := decodeJSONStringFast(s.b[valStart:valEnd])
			if strings.HasPrefix(uri, imagePrefix) {
				s.result.hasImageRef = true
			}
		}
		if s.result != nil && keyIs(rk, "file_id") && valEnd-valStart <= 1200 && s.b[valStart] == '"' {
			id, _ := decodeJSONStringFast(s.b[valStart:valEnd])
			if strings.HasPrefix(id, imagePrefix) {
				s.result.hasImageRef = true
			} else {
				s.result.hasOtherFileID = true
			}
		}
		if parent != scopeNone && s.result != nil {
			switch {
			case (parent == scopeItem || parent == scopeContent || parent == scopeFile) && keyIs(rk, "file_id") && s.b[valStart] == '"':
				if len(s.result.fileIDs) >= 128 || valEnd-valStart > 1200 {
					return errInvalidJSON
				}
				id, _ := decodeJSONStringFast(s.b[valStart:valEnd])
				s.result.fileIDs = append(s.result.fileIDs, id)
			case parent == scopeContainer && keyIs(rk, "file_ids") && s.b[valStart] == '[':
				var ids []string
				if valEnd-valStart > 128*1200 || json.Unmarshal(s.b[valStart:valEnd], &ids) != nil || len(ids)+len(s.result.fileIDs) > 128 {
					return errInvalidJSON
				}
				s.result.fileIDs = append(s.result.fileIDs, ids...)
			case (parent == scopeItem || parent == scopeContent) && keyIs(rk, "type") && valEnd-valStart < 128:
				typ, _ := decodeJSONStringFast(s.b[valStart:valEnd])
				if parent == scopeItem && depth == 2 && typ == "configuration_update" {
					s.result.configUpdate = true
				}
				if typ == "input_audio" {
					s.result.audio = true
				}
				if typ == "input_video_reference" {
					s.result.video = true
				}
			case keyIs(rk, "prompt_cache_breakpoint"):
				var bp struct {
					TTL string `json:"ttl"`
				}
				if json.Unmarshal(s.b[valStart:valEnd], &bp) == nil {
					if bp.TTL == "12h" {
						s.result.longTTL = true
					} else if bp.TTL == "30m" {
						s.result.shortTTL = true
					} else {
						s.result.defaultTTL = true
					}
				}
			}
		}

		if depth == 0 && root != nil {
			root.hasFields = true
			recordTopLevelField(root, rk, s.b, valStart, valEnd)
		}

		s.skipWS()
		if s.pos >= len(s.b) {
			return errInvalidJSON
		}
		switch s.b[s.pos] {
		case ',':
			s.pos++
			s.skipWS()
		case '}':
			if depth == 0 && root != nil {
				root.closeBrace = s.pos
			}
			s.pos++
			return nil
		default:
			return errInvalidJSON
		}
	}
}

func keyIs(rk rawKey, literal string) bool {
	if rk.decoded != "" {
		return rk.decoded == literal
	}
	return len(rk.raw) == len(literal) && string(rk.raw) == literal
}

func decodeJSONStringFast(b []byte) (string, bool) {
	if len(b) < 2 || b[0] != '"' || b[len(b)-1] != '"' {
		return "", false
	}
	inner := b[1 : len(b)-1]
	if bytes.IndexByte(inner, '\\') < 0 {
		return string(inner), true
	}
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return "", false
	}
	return s, true
}

func recordTopLevelField(root *jsonScan, rk rawKey, b []byte, start, end int) {
	val := b[start:end]
	switch {
	case keyIs(rk, "model"):
		root.modelSpan = byteSpan{start: start, end: end}
		root.hasModel = true
		if s, ok := decodeJSONStringFast(val); ok {
			root.model = s
		}
	case keyIs(rk, "stream"):
		if bytes.Equal(val, []byte("true")) {
			root.stream = true
		}
	case keyIs(rk, "stream_options"):
		root.streamOptionsSpan = byteSpan{start: start, end: end}
		if len(val) > 0 && val[0] == '{' {
			var opts struct {
				IncludeUsage bool `json:"include_usage"`
			}
			if json.Unmarshal(val, &opts) == nil {
				root.includeUsage = opts.IncludeUsage
			}
		}
	case keyIs(rk, "background_options"):
		root.backgroundOptions = byteSpan{start, end}
	case keyIs(rk, "background"):
		root.background = bytes.Equal(val, []byte("true"))
	case keyIs(rk, "store"):
		root.explicitStore = bytes.Equal(val, []byte("true"))
		root.noStore = bytes.Equal(val, []byte("false"))
	case keyIs(rk, "tools"):
		root.tools = byteSpan{start, end}
	case keyIs(rk, "max_output_tokens"):
		root.maxOutput = byteSpan{start, end}
	case keyIs(rk, "prompt_cache_options"):
		root.cacheOptions = byteSpan{start, end}
	case keyIs(rk, "previous_response_id"):
		root.previousID, _ = decodeJSONStringFast(val)
		if !bytes.Equal(val, []byte("null")) && !bytes.Equal(val, []byte(`""`)) {
			root.hasPrevRespID = true
		}
	case keyIs(rk, "service_tier"):
		root.serviceTierSpan = byteSpan{start: start, end: end}
	case keyIs(rk, "reasoning"):
		root.reasoningSpan = byteSpan{start: start, end: end}
	case keyIs(rk, "reasoning_effort"):
		root.effortSpan = byteSpan{start: start, end: end}
	case keyIs(rk, "thinking"):
		root.thinkingSpan = byteSpan{start: start, end: end}
	case keyIs(rk, "output_config"):
		root.outputConfigSpan = byteSpan{start: start, end: end}
	case keyIs(rk, "generationConfig"):
		root.generationConfigSpan = byteSpan{start: start, end: end}
	case keyIs(rk, "cache_control"):
		root.cacheControlSpan = byteSpan{start: start, end: end}
		root.hasCacheControl = true
	case keyIs(rk, "messages"):
		root.messagesSpan = byteSpan{start: start, end: end}
	case keyIs(rk, "input"):
		root.inputSpan = byteSpan{start: start, end: end}
	case keyIs(rk, "contents"):
		root.contentsSpan = byteSpan{start: start, end: end}
	case keyIs(rk, "system"), keyIs(rk, "systemInstruction"):
		root.systemSpan = byteSpan{start: start, end: end}
	case keyIs(rk, "instructions"):
		root.instructionsSpan = byteSpan{start: start, end: end}
	case keyIs(rk, "metadata"):
		root.metadataSpan = byteSpan{start: start, end: end}
	case keyIs(rk, "prompt_cache_key"):
		if s, ok := decodeJSONStringFast(val); ok {
			root.promptCacheKey = s
		}
	case keyIs(rk, "session_id"):
		if s, ok := decodeJSONStringFast(val); ok {
			root.sessionID = s
		}
	}
}

func (s *jsonScanner) scanArray(depth int) error {
	if depth > maxJSONDepth {
		return errInvalidJSON
	}
	s.pos++ // skip '['
	s.skipWS()
	if s.pos >= len(s.b) {
		return errInvalidJSON
	}
	if s.b[s.pos] == ']' {
		s.pos++
		return nil
	}
	for {
		if err := s.scanValue(depth + 1); err != nil {
			return err
		}
		s.skipWS()
		if s.pos >= len(s.b) {
			return errInvalidJSON
		}
		switch s.b[s.pos] {
		case ',':
			s.pos++
			s.skipWS()
		case ']':
			s.pos++
			return nil
		default:
			return errInvalidJSON
		}
	}
}

func (s *jsonScanner) scanValue(depth int) error {
	if s.pos >= len(s.b) {
		return errInvalidJSON
	}
	switch s.b[s.pos] {
	case '{':
		return s.scanObject(depth, nil)
	case '[':
		return s.scanArray(depth)
	case '"':
		_, err := s.scanString()
		return err
	case 't':
		if s.pos+4 <= len(s.b) && string(s.b[s.pos:s.pos+4]) == "true" {
			s.pos += 4
			return nil
		}
		return errInvalidJSON
	case 'f':
		if s.pos+5 <= len(s.b) && string(s.b[s.pos:s.pos+5]) == "false" {
			s.pos += 5
			return nil
		}
		return errInvalidJSON
	case 'n':
		if s.pos+4 <= len(s.b) && string(s.b[s.pos:s.pos+4]) == "null" {
			s.pos += 4
			return nil
		}
		return errInvalidJSON
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		return s.scanNumber()
	default:
		return errInvalidJSON
	}
}

func (s *jsonScanner) scanString() (hasEscape bool, err error) {
	b := s.b
	p := s.pos + 1 // skip opening '"'
	n := len(b)
	for p < n {
		// JSON delimiters and control bytes are ASCII. Skip eight ordinary
		// bytes at a time. A high bit in (x-ones)&^x indicates a zero byte;
		// subtracting 0x20 per lane instead detects control bytes. A borrow
		// can only cause extra scalar checks, never skip a special byte.
		for n-p >= 8 {
			const ones uint64 = 0x0101010101010101
			x := binary.LittleEndian.Uint64(b[p : p+8])
			quote, slash := x^(ones*'"'), x^(ones*'\\')
			if ((quote-ones)&^quote|(slash-ones)&^slash|(x-32*ones)&^x)&(128*ones) != 0 {
				break
			}
			p += 8
		}
		if p == n {
			break
		}
		c := b[p]
		if c == '"' {
			s.pos = p + 1
			return hasEscape, nil
		}
		if c == '\\' {
			hasEscape = true
			p++
			if p >= n {
				return false, errInvalidJSON
			}
			switch b[p] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
				p++
			case 'u':
				if p+4 >= n {
					return false, errInvalidJSON
				}
				for i := 1; i <= 4; i++ {
					if !isHex(b[p+i]) {
						return false, errInvalidJSON
					}
				}
				p += 5
			default:
				return false, errInvalidJSON
			}
			continue
		}
		if c < 0x20 {
			return false, errInvalidJSON
		}
		// Like encoding/json, accept invalid UTF-8 in string values.
		p++
	}
	return false, errInvalidJSON
}

func isHex(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func (s *jsonScanner) scanNumber() error {
	b := s.b
	p := s.pos
	n := len(b)
	if p < n && b[p] == '-' {
		p++
	}
	if p >= n {
		return errInvalidJSON
	}
	if b[p] == '0' {
		p++
	} else if b[p] >= '1' && b[p] <= '9' {
		p++
		for p < n && b[p] >= '0' && b[p] <= '9' {
			p++
		}
	} else {
		return errInvalidJSON
	}
	if p < n && b[p] == '.' {
		p++
		if p >= n || b[p] < '0' || b[p] > '9' {
			return errInvalidJSON
		}
		for p < n && b[p] >= '0' && b[p] <= '9' {
			p++
		}
	}
	if p < n && (b[p] == 'e' || b[p] == 'E') {
		p++
		if p < n && (b[p] == '+' || b[p] == '-') {
			p++
		}
		if p >= n || b[p] < '0' || b[p] > '9' {
			return errInvalidJSON
		}
		for p < n && b[p] >= '0' && b[p] <= '9' {
			p++
		}
	}
	s.pos = p
	return nil
}

// spliceSameProtoBody produces the upstream body for a same-protocol request
// without unmarshaling or re-marshaling the entire JSON payload.
// When neither model nor stream_options changes, it returns body zero-copy.
func spliceSameProtoBody(body []byte, scan *jsonScan, upstreamModel string, injectStreamOpts bool) ([]byte, bool) {
	needModel := !scan.hasModel || scan.model != upstreamModel
	if !needModel && !injectStreamOpts {
		return body, false
	}

	var quotedModel []byte
	if needModel {
		quotedModel, _ = json.Marshal(upstreamModel)
	}

	const streamOptsKV = `"stream_options":{"include_usage":true}`

	// Collect replacements/insertions as ordered byte patches:
	//   [start, end) replaced with repl.
	type patch struct {
		start int
		end   int
		repl  []byte
	}
	var patches [3]patch
	np := 0

	if needModel && scan.modelSpan.valid() {
		patches[np] = patch{start: scan.modelSpan.start, end: scan.modelSpan.end, repl: quotedModel}
		np++
	}
	if injectStreamOpts && scan.streamOptionsSpan.valid() {
		patches[np] = patch{start: scan.streamOptionsSpan.start, end: scan.streamOptionsSpan.end, repl: []byte(`{"include_usage":true}`)}
		np++
	}

	// Additions appended right before scan.closeBrace.
	var tail []byte
	addKV := func(k, v []byte) {
		if len(tail) > 0 || scan.hasFields {
			tail = append(tail, ',')
		}
		tail = append(tail, k...)
		tail = append(tail, ':')
		tail = append(tail, v...)
	}
	if needModel && !scan.modelSpan.valid() {
		addKV([]byte(`"model"`), quotedModel)
	}
	if injectStreamOpts && !scan.streamOptionsSpan.valid() {
		if len(tail) > 0 || scan.hasFields {
			tail = append(tail, ',')
		}
		tail = append(tail, streamOptsKV...)
	}
	if len(tail) > 0 {
		patches[np] = patch{start: scan.closeBrace, end: scan.closeBrace, repl: tail}
		np++
	}

	// Sort up to 3 patches by start offset.
	for i := 1; i < np; i++ {
		for j := i; j > 0 && patches[j].start < patches[j-1].start; j-- {
			patches[j], patches[j-1] = patches[j-1], patches[j]
		}
	}

	newLen := len(body)
	for i := 0; i < np; i++ {
		newLen += len(patches[i].repl) - (patches[i].end - patches[i].start)
	}
	out := make([]byte, 0, newLen)
	cur := 0
	for i := 0; i < np; i++ {
		out = append(out, body[cur:patches[i].start]...)
		out = append(out, patches[i].repl...)
		cur = patches[i].end
	}
	out = append(out, body[cur:]...)
	return out, injectStreamOpts
}
