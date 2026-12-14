package cachediag

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func set(s *Site, k int64, t time.Time, c int, known bool, b []byte) {
	x := s.Begin(7, k, "demo", t)
	s.Complete(x, Result{Observation: Observation{At: t, Input: 22000, Cached: c}, Known: known}, b)
}
func TestSiteOnlyAdjacentKnownTurns(t *testing.T) {
	s := newSite()
	now := time.Now()
	set(s, 1, now, 20000, true, nil)
	set(s, 1, now.Add(time.Second), 0, false, nil)
	set(s, 1, now.Add(2*time.Second), 0, true, nil)
	if len(s.List(now)) != 0 {
		t.Fatal("missing usage considered zero")
	}
	set(s, 1, now.Add(3*time.Second), 20000, true, nil)
	a := s.Begin(7, 1, "demo", now.Add(4*time.Second))
	b := s.Begin(7, 1, "demo", now.Add(5*time.Second))
	r := Result{Observation: Observation{At: now.Add(6 * time.Second), Input: 22000}, Known: true}
	s.Complete(a, r, nil)
	s.Complete(b, r, nil)
	if len(s.List(now)) != 0 {
		t.Fatal("overlap paired")
	}
	set(s, 1, now.Add(7*time.Second), 20000, true, nil)
	set(s, 2, now.Add(8*time.Second), 0, true, nil)
	if len(s.List(now)) != 0 {
		t.Fatal("cross key paired")
	}
}
func TestSiteRawAsyncLimitsAndOriginal(t *testing.T) {
	t.Setenv("DATA_DIR", t.TempDir())
	s := newSite()
	s.SetRetention(true)
	now := time.Now()
	set(s, 1, now, 20000, true, []byte("older"))
	prior := []byte(" { \"input\": \"first\" }\n")
	wantPrior := bytes.Clone(prior)
	set(s, 1, now, 20000, true, prior)
	prior[0] = 'X'
	if s.memory != len(prior) || len(s.jobs) > 0 {
		t.Fatal("should retain only the last eligible request")
	}
	b := []byte("{\"input\":\"fixture\"}\n")
	want := bytes.Clone(b)
	set(s, 1, now.Add(time.Second), 0, true, b)
	b[0] = 'X'
	set(s, 2, now, 20000, true, b)
	set(s, 2, now.Add(2*time.Second), 0, true, b)
	e := s.List(now)
	if len(e) != 2 || e[0].Raw != "busy" || e[1].Raw != "pending" {
		t.Fatal(e)
	}
	s.write(<-s.jobs)
	e = s.List(now)
	if e[1].Raw != "archived" || s.memory != 0 {
		t.Fatal(e, s.memory)
	}
	dir := filepath.Join(s.dir, e[1].ArchivePath)
	for name, expected := range map[string][]byte{"before.json": wantPrior, "after.json": want} {
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || !bytes.Equal(expected, got) {
			t.Fatal(name, err, string(got))
		}
	}
	var out bytes.Buffer
	ok, err := s.Download(e[1].ID, now, func(int) io.Writer { return &out })
	if !ok || err != nil || !bytes.Equal(want, out.Bytes()) {
		t.Fatal(ok, err, out.String())
	}
	path := filepath.Join(t.TempDir(), "meta.json")
	s.flush(path, now)
	r := newSite()
	r.restore(path, now)
	if e := r.List(now); len(e) != 2 || e[1].Raw != "archived" {
		t.Fatal(e)
	}
	r.flush(path, now.Add(retention+time.Hour))
	if _, err := os.Stat(dir); !os.IsNotExist(err) || len(r.archives) != 0 {
		t.Fatal("raw exceeded retention")
	}
}
func TestSiteBlocked55MiBWriter(t *testing.T) {
	t.Setenv("DATA_DIR", t.TempDir())
	s := newSite()
	s.SetRetention(true)
	now := time.Now()
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	s.pace = func(<-chan struct{}, int) string { close(started); <-release; return "pressure" }
	set(s, 1, now, 20000, true, make([]byte, 55<<20))
	set(s, 3, now, 20000, true, make([]byte, 35<<20))
	ticket := s.Begin(7, 1, "demo", now.Add(time.Second))
	s.Complete(ticket, Result{Observation: Observation{At: now.Add(time.Second), Input: 22000}, Known: true, Owned: true}, make([]byte, 55<<20))
	if s.memory != 110<<20 || len(s.jobs) != 1 {
		t.Fatal("idle snapshot crowded out a confirmed pair")
	}
	go func() { s.write(<-s.jobs); close(done) }()
	<-started
	defer func() { close(release); <-done }()
	second := make(chan struct{})
	go func() {
		set(s, 2, now, 20000, true, []byte("prior"))
		set(s, 2, now.Add(2*time.Second), 0, true, []byte("body"))
		close(second)
	}()
	select {
	case <-second:
	case <-time.After(time.Second):
		t.Fatal("new request waited for writer")
	}
	if s.List(now)[0].Raw != "busy" {
		t.Fatal(s.List(now))
	}
}

func TestRetentionToggleInvalidatesInFlightAndQueuedRequests(t *testing.T) {
	t.Setenv("DATA_DIR", t.TempDir())
	s := newSite()
	now := time.Now()
	body := []byte("private")
	set(s, 1, now, 20000, true, body)
	set(s, 1, now, 0, true, body)
	if s.memory != 0 || len(s.jobs) != 0 || s.events[0].Raw != "disabled" {
		t.Fatal("retained a request before opt-in")
	}
	s.SetRetention(true)
	set(s, 1, now, 0, true, body)
	if s.memory != 0 {
		t.Fatal("retained a cold turn")
	}
	set(s, 1, now, 20000, true, body)
	x := s.Begin(7, 1, "demo", now)
	s.SetRetention(false)
	s.SetRetention(true)
	s.Complete(x, Result{Observation: Observation{At: now, Input: 22000, Cached: 20000}, Known: true}, body)
	if s.memory != 0 {
		t.Fatal("re-enabled an in-flight snapshot")
	}
	set(s, 1, now, 20000, true, body)
	set(s, 1, now, 0, true, body)
	s.SetRetention(false)
	s.write(<-s.jobs)
	if s.memory != 0 || s.events[1].Raw != "disabled" || len(s.archives) > 0 {
		t.Fatal("queued pair survived disable")
	}
}
