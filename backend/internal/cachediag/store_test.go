package cachediag

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var old = []byte("{\n\"input\":[{\"role\":\"user\",\"content\":[{\"text\":\"first\\nold\"}]}]}")
var next = []byte("{\n\"input\":[{\"role\":\"user\",\"content\":[{\"text\":\"first\\nnew\"}]},{\"role\":\"user\",\"content\":\"extra\"}]}")

func samples() (Sample, Sample) {
	now := time.Now()
	a := Sample{Scope: Scope{9, 2, "conversation-1"}, Turn: Turn{now, "ws_first", 281498, 277000}, Started: now.Add(-3 * time.Second), Model: "test", Account: 4}
	b := a
	b.Cached = 0
	b.Input = 282227
	b.Started = now.Add(time.Second)
	b.At = now.Add(time.Minute)
	b.Stage = "ws_before_request"
	return a, b
}
func TestPair(t *testing.T) {
	a, b := samples()
	s := New("")
	s.Set(9, true, a.Started)
	before, after := bytes.Clone(old), bytes.Clone(next)
	b.Account++
	b.Model = "new"
	b.Route = "changed"
	s.Observe(a, before)
	s.Observe(b, after)
	if !bytes.Equal(before, old) || !bytes.Equal(after, next) {
		t.Fatal("mutated")
	}
	st := s.List(9, b.At)
	if len(st.Events) != 1 || st.Pair == "" || len(s.List(5, b.At).Events) != 0 {
		t.Fatal(st)
	}
	e := st.Events[0]
	d := e.Diff
	if e.Code != Code || d.Kind != "changed" || d.Path != "input[0].content[0].text (text:2)" || d.BeforeLine != 2 || string(old[d.BeforeByte-1:d.BeforeByte+2]) != "old" || !e.ModelChanged || !e.AccountChanged || !e.RouteChanged {
		t.Fatal(e)
	}
	for side, want := range map[string][]byte{"before": old, "after": next} {
		var w bytes.Buffer
		send := func(n int) io.Writer { return &w }
		if s.Download(5, st.Pair, side, b.At, send) || !s.Download(9, st.Pair, side, b.At, send) || !bytes.Equal(w.Bytes(), want) {
			t.Fatal(side)
		}
	}
	if s.Download(9, st.Pair, "before", a.At.Add(captureTTL), func(n int) io.Writer { return io.Discard }) {
		t.Fatal("expired")
	}
}
func TestDoNotPair(t *testing.T) {
	for _, modify := range []func(*Sample){func(b *Sample) { b.Owner++ }, func(b *Sample) { b.Key++ }, func(b *Sample) { b.Session += "2" }, func(b *Sample) { b.Session = "" }, func(b *Sample) { b.At = b.At.Add(time.Hour) }, func(b *Sample) { b.Input = 4000 }, func(b *Sample) { b.Started = b.Started.Add(-time.Minute) }, func(b *Sample) { b.Cached = 200000 }} {
		a, b := samples()
		modify(&b)
		s := New("")
		s.Observe(a, old)
		s.Observe(b, next)
		if len(s.events) > 0 {
			t.Fatal(b)
		}
	}
}
func TestAppendOrIncremental(t *testing.T) {
	for body, want := range map[string]string{strings.Replace(string(next), "new", "old", 1): "same_observed_prefix", `{"previous_response_id":"x","input":[1]}`: "unavailable", `{"tools":[1],"input":[1]}`: "field_changed", `{"input":[]}`: "unavailable", `{"input":[1]}`: "changed"} {
		d := compare(inspect(old), inspect([]byte(body)))
		if d.Kind != want {
			t.Fatal(body, d)
		}
	}
}
func TestNoRaw(t *testing.T) {
	for _, opt := range []bool{false, true} {
		a, b := samples()
		s := New("")
		if opt {
			s.Set(9, true, a.Started)
		}
		body := old
		if opt {
			body = []byte(`{"input":[{"api\u005fkey":"private"}]}`)
		}
		s.Observe(a, body)
		s.Observe(b, next)
		state := s.List(9, b.At)
		raw, _ := json.Marshal(state)
		if len(state.Events) != 1 || state.Pair != "" || bytes.Contains(raw, []byte("private")) || bytes.Contains(raw, []byte("conversation-1")) {
			t.Fatal(state)
		}
		s.Set(9, false, b.At)
		if len(s.captures) > 0 {
			t.Fatal("consent")
		}
	}
}
func TestSealed(t *testing.T) {
	b := bytes.Repeat([]byte("image"), 100000)
	r, e := seal(b)
	if e != nil {
		t.Fatal(e)
	}
	defer r.close()
	var w bytes.Buffer
	if err := r.write(&w); err != nil || !bytes.Equal(b, w.Bytes()) {
		t.Fatal(err)
	}
	r.f.WriteAt(make([]byte, 100), chunk)
	if r.write(io.Discard) == nil {
		t.Fatal("tampered")
	}
}
func TestJournal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.json")
	s := New(path)
	a, b := samples()
	s.Observe(a, old)
	s.Observe(b, next)
	s.flush()
	raw, err := os.ReadFile(path)
	if err != nil || bytes.Contains(raw, []byte("conversation-1")) || bytes.Contains(raw, []byte("first")) && !bytes.Contains(raw, []byte("ws_first")) || len(New(path).List(9, b.At).Events) != 1 {
		t.Fatal(err, string(raw))
	}
}
func Test55MiB(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}
	b := make([]byte, 0, 56<<20)
	b = append(b, `{"input":[{"image_url":"`...)
	for len(b) < 55<<20 {
		b = append(b, 'A')
	}
	b = append(b, `"}]}`...)
	a, z := samples()
	s := New("")
	s.Set(9, true, a.Started)
	started := time.Now()
	s.Observe(a, b)
	s.Observe(z, b)
	st := s.List(9, z.At)
	if st.Pair == "" || st.Events[0].Diff.Kind != "same_observed_prefix" {
		t.Fatal(st)
	}
	t.Log("two 55MiB frames including encrypted writes", time.Since(started))
	s.Set(9, false, z.At)
}
func TestCaptureConsentRevokedDuringWrite(t *testing.T) {
	a, b := samples()
	s := New("")
	s.Set(a.Owner, true, a.Started)
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	s.seal = func(body []byte) (*sealed, error) { close(started); <-release; return seal(body) }
	go func() { s.Observe(a, old); close(done) }()
	<-started
	// This must not wait for encryption or disk, and old consent cannot revive.
	s.Set(a.Owner, false, a.At)
	s.Set(a.Owner, true, a.At)
	c := a
	c.Owner++
	s.Observe(c, old)
	c = b
	c.Owner++
	s.Observe(c, next)
	if len(s.List(c.Owner, b.At).Events) != 1 {
		t.Fatal("other user blocked")
	}
	close(release)
	<-done
	s.Observe(b, next)
	if s.List(a.Owner, b.At).Pair != "" {
		t.Fatal("capture resurrected")
	}
}
func TestDownloadAbortsOnCorruptChunk(t *testing.T) {
	a, b := samples()
	s := New("")
	s.Set(9, true, a.Started)
	s.Observe(a, old)
	s.Observe(b, next)
	c := s.captures[9]
	defer s.Set(9, false, b.At)
	_, _ = c.before.f.WriteAt(make([]byte, 20), 0)
	if s.Download(9, c.pair, "before", b.At, func(_ int) io.Writer { return io.Discard }) {
		t.Fatal("corrupt file reported complete")
	}
}
func TestBoundedPreview(t *testing.T) {
	a, b := samples()
	s := New("")
	s.Set(9, true, a.Started)
	defer s.Set(9, false, b.At)
	body := []byte(`{"input":"` + strings.Repeat("abcdefghij", 20000) + `"}`)
	s.Observe(a, body)
	s.Observe(b, next)
	id := s.List(9, b.At).Pair
	var buf bytes.Buffer
	send := func(n int) io.Writer {
		if n > 16384 {
			t.Fatal(n)
		}
		return &buf
	}
	at := 65533
	if s.Read(10, id, "before", b.At, at, send) || s.Read(9, id, "before", b.At, len(body), send) || !s.Read(9, id, "before", b.At, at, send) || !bytes.Equal(buf.Bytes(), body[at:at+16384]) {
		t.Fatal("bad range")
	}
}
