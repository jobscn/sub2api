// Package cachediag inspects successful OpenAI Responses turns after forwarding.
// It never edits, replays or returns a request to the forwarding path.
package cachediag

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/tidwall/gjson"
)

const maxBody = 64 << 20
const maxMarks = 2048

type mark struct {
	path         string
	offset, line int
	hash         [32]byte
}
type sketch struct {
	fixed                    [5][32]byte
	items                    []mark
	partial, limited, unsafe bool
}

var fixedFields = [...]string{"instructions", "tools", "tool_choice", "text", "reasoning"}

// Walk validated JSON in-place. Do not unmarshal the image strings or retain slices.
// Reading an escaped key costs at most 128 bytes. Unknown keys never reach UI.
type scanner struct {
	data      []byte
	pos, line int
	sk        sketch
	nodes     int
}

func (s *scanner) skip() {
	for s.pos < len(s.data) {
		switch s.data[s.pos] {
		case ' ', '\t', '\r', ',', ':':
		case '\n':
			s.line++
		default:
			return
		}
		s.pos++
	}
}
func (s *scanner) quoted() {
	s.pos++
	for s.pos < len(s.data) {
		end := bytes.IndexByte(s.data[s.pos:], '"')
		if end < 0 {
			s.pos = len(s.data)
			return
		}
		s.pos += end + 1
		escaped := false
		for j := s.pos - 2; j >= 0 && s.data[j] == '\\'; j-- {
			escaped = !escaped
		}
		if !escaped {
			return
		}
	}
}
func (s *scanner) key() string {
	i := s.pos
	s.quoted()
	if s.pos-i > 128 {
		s.sk.unsafe = true
		return ""
	}
	raw := s.data[i:s.pos]
	k := string(raw[1 : len(raw)-1])
	if bytes.IndexByte(raw, '\\') >= 0 {
		_ = json.Unmarshal(raw, &k)
	}
	lower := strings.ToLower(k)
	for _, bad := range []string{"authorization", "cookie", "password", "api_key", "apikey", "api-key", "access_token", "refresh_token", "secret", "headers", "credentials", "private_key"} {
		if strings.Contains(lower, bad) {
			s.sk.unsafe = true
			break
		}
	}
	return k
}
func (s *scanner) add(path string, start, end, line int) {
	if len(s.sk.items) >= maxMarks {
		s.sk.limited = true
		return
	}
	s.sk.items = append(s.sk.items, mark{path, start, line, sha256.Sum256(s.data[start:end])})
}
func (s *scanner) walk(path string, depth int) {
	s.skip()
	if depth > 64 || s.nodes > 50000 {
		s.sk.unsafe = true
		s.sk.limited = true
		s.pos = len(s.data)
		return
	}
	s.nodes++
	i, line := s.pos, s.line
	switch s.data[i] {
	case '[', '{':
		obj := s.data[i] == '{'
		s.pos++
		s.skip()
		for n := 0; s.pos < len(s.data) && s.data[s.pos] != ']' && s.data[s.pos] != '}'; n++ {
			var k, next string
			keyStart := s.pos
			if obj {
				k = s.key()
				s.skip()
			}
			if depth == 0 {
				if k == "input" || k == "messages" {
					next = k
				}
				if k == "previous_response_id" && s.data[s.pos] != 'n' {
					s.sk.partial = true
				}
			} else if path != "" && !s.sk.limited {
				if obj {
					switch k {
					case "role", "type", "content", "text", "image_url", "name", "arguments", "output", "call_id", "id", "detail", "file_id":
						next = path + "." + k
					default:
						next = path + ".*"
					}
					if next != "" {
						s.add(next, keyStart, keyStart+len(k)+1, s.line)
					}
				} else {
					next = fmt.Sprintf("%s[%d]", path, n)
				}
			}
			start := s.pos
			s.walk(next, depth+1)
			if depth == 0 {
				for j, name := range fixedFields {
					if name == k {
						s.sk.fixed[j] = sha256.Sum256(s.data[start:s.pos])
					}
				}
			}
			s.skip()
		}
		if s.pos >= len(s.data) {
			return
		}
		if path != "" && depth > 1 {
			s.add(path, s.pos, s.pos+1, s.line)
		}
		s.pos++
	case '"':
		s.quoted()
		if path == "" {
			return
		}
		if (strings.HasSuffix(path, ".text") || strings.HasSuffix(path, ".content") || path == "input") && s.pos-i < 1<<20 {
			j := i + 1
			l := 1
			for p := j; p < s.pos-1 && !s.sk.limited; p++ {
				if s.data[p] == '\\' {
					p++
					if s.data[p] == 'n' {
						s.add(fmt.Sprintf("%s (text:%d)", path, l), j, p+1, line)
						l++
						j = p + 1
					}
				}
			}
			if !s.sk.limited {
				s.add(fmt.Sprintf("%s (text:%d)", path, l), j, s.pos, line)
			}
			return
		}
		if !s.sk.limited {
			s.add(path, i, s.pos, line)
		}
	default:
		for s.pos < len(s.data) && !bytes.ContainsRune([]byte(",]} \t\n\r"), rune(s.data[s.pos])) {
			s.pos++
		}
		if path != "" {
			s.add(path, i, s.pos, line)
		}
	}
}
func inspect(b []byte) sketch {
	if len(b) > maxBody || !gjson.ValidBytes(b) {
		return sketch{partial: true, unsafe: true}
	}
	s := scanner{data: b, line: 1}
	s.walk("", 0)
	if len(s.sk.items) == 0 {
		s.sk.partial = true
	}
	return s.sk
}

type Difference struct {
	Kind, Path                                   string
	BeforeLine, AfterLine, BeforeByte, AfterByte int
}

func compare(a, b sketch) Difference {
	if a.partial || b.partial {
		return Difference{Kind: "unavailable"}
	}
	for j, k := range fixedFields {
		if a.fixed[j] != b.fixed[j] {
			return Difference{Kind: "field_changed", Path: k}
		}
	}

	for j, x := range a.items {
		if j >= len(b.items) {
			if b.limited {
				return Difference{Kind: "limited"}
			}
			return Difference{Kind: "removed", Path: x.path, BeforeLine: x.line, BeforeByte: x.offset + 1}
		}
		y := b.items[j]
		if x.path != y.path || x.hash != y.hash {
			return Difference{Kind: "changed", Path: x.path, BeforeLine: x.line, AfterLine: y.line, BeforeByte: x.offset + 1, AfterByte: y.offset + 1}
		}
	}
	if a.limited || b.limited {
		return Difference{Kind: "limited"}
	}
	return Difference{Kind: "same_observed_prefix"}
}
