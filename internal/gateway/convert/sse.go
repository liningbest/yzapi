// Package convert translates requests and responses between wire protocols.
package convert

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"strings"
)

// ErrIncomplete is returned when an upstream stream ends without its protocol's
// terminal event ([DONE], message_stop, response.completed ...).
var ErrIncomplete = errors.New("upstream stream ended without a terminal event")

// ErrSSETooLarge is returned when a single SSE line or event exceeds maxSSEEventBytes.
var ErrSSETooLarge = errors.New("upstream SSE event exceeds size limit")

const maxSSEEventBytes = 16 << 20 // 16 MiB cap per line/event

// Event is a parsed server-sent event.
type Event struct {
	Event string
	Data  string
}

// SSEReader yields events from an SSE stream.
type SSEReader struct {
	r     *bufio.Reader
	first func()
}

func NewSSEReader(r io.Reader) *SSEReader {
	s := &SSEReader{r: bufio.NewReaderSize(r, 64*1024)}
	if observer, ok := r.(interface{ OnFirstSSEData() }); ok {
		s.first = observer.OnFirstSSEData
	}
	return s
}

// readLine reads up to '\n' with a hard cap of maxSSEEventBytes so a malformed or hostile
// upstream stream without newlines cannot exhaust memory.
func (s *SSEReader) readLine() (string, error) {
	var buf []byte
	for {
		frag, err := s.r.ReadSlice('\n')
		if len(buf)+len(frag) > maxSSEEventBytes {
			return "", ErrSSETooLarge
		}
		if err == bufio.ErrBufferFull {
			buf = append(buf, frag...)
			continue
		}
		if len(buf) > 0 {
			buf = append(buf, frag...)
			return string(buf), err
		}
		return string(frag), err
	}
}

// Next returns the next event or io.EOF.
func (s *SSEReader) Next() (Event, error) {
	ev, err := s.next()
	if s.first != nil && err == nil && strings.TrimSpace(ev.Data) != "" {
		s.first()
		s.first = nil
	}
	return ev, err
}

func (s *SSEReader) next() (Event, error) {
	var ev Event
	var data []string
	dataBytes := 0
	for {
		line, err := s.readLine()
		if line != "" {
			line = strings.TrimRight(line, "\r\n")
			if line == "" {
				if len(data) > 0 || ev.Event != "" {
					ev.Data = strings.Join(data, "\n")
					return ev, nil
				}
			} else if !strings.HasPrefix(line, ":") {
				if strings.HasPrefix(line, "event:") {
					ev.Event = strings.TrimSpace(line[6:])
				} else if strings.HasPrefix(line, "data:") {
					val := strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " ")
					dataBytes += len(val) + 1
					if dataBytes > maxSSEEventBytes {
						return ev, ErrSSETooLarge
					}
					data = append(data, val)
				}
			}
		}
		if err != nil {
			if err == io.EOF && (len(data) > 0 || ev.Event != "") {
				ev.Data = strings.Join(data, "\n")
				return ev, nil
			}
			return ev, err
		}
	}
}

// WriteSSE formats one event, prefixing each line of multi-line data with "data: ".
func WriteSSE(w io.Writer, event, data string) error {
	var b bytes.Buffer
	if event != "" {
		cleanEv := strings.ReplaceAll(strings.ReplaceAll(event, "\r", ""), "\n", "")
		if cleanEv != "" {
			b.WriteString("event: ")
			b.WriteString(cleanEv)
			b.WriteByte('\n')
		}
	}
	for _, ln := range strings.Split(data, "\n") {
		b.WriteString("data: ")
		b.WriteString(strings.TrimSuffix(ln, "\r"))
		b.WriteByte('\n')
	}
	b.WriteByte('\n')
	_, err := w.Write(b.Bytes())
	return err
}
