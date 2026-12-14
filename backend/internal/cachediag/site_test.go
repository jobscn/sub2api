package cachediag

import (
	"bytes"
	"io"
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
	s := newSite()
	now := time.Now()
	set(s, 1, now, 20000, true, nil)
	b := []byte("{\"input\":\"fixture\"}\n")
	want := bytes.Clone(b)
	set(s, 1, now.Add(time.Second), 0, true, b)
	b[0] = 'X'
	set(s, 2, now, 20000, true, nil)
	set(s, 2, now.Add(2*time.Second), 0, true, b)
	e := s.List(now)
	if len(e) != 2 || e[0].Raw != "busy" || e[1].Raw != "pending" {
		t.Fatal(e)
	}
	s.seal = seal
	s.write(<-s.jobs)
	var out bytes.Buffer
	ok, err := s.Download(e[1].ID, now, func(int) io.Writer { return &out })
	if !ok || err != nil || !bytes.Equal(want, out.Bytes()) {
		t.Fatal(ok, err, out.String())
	}
	path := filepath.Join(t.TempDir(), "meta.json")
	s.flush(path, now)
	r := newSite()
	r.restore(path, now)
	if e := r.List(now); len(e) != 2 || e[1].Raw != "restart" {
		t.Fatal(e)
	}
	s.flush(path, now.Add(2*time.Hour))
	if s.bytes != 0 {
		t.Fatal("raw exceeded retention")
	}
}
func TestSiteBlocked55MiBWriter(t *testing.T) {
	s := newSite()
	now := time.Now()
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	s.seal = func([]byte) (*sealed, error) { close(started); <-release; return nil, errPressure }
	set(s, 1, now, 20000, true, nil)
	ticket := s.Begin(7, 1, "demo", now.Add(time.Second))
	s.Complete(ticket, Result{Observation: Observation{At: now.Add(time.Second), Input: 22000}, Known: true, Owned: true}, make([]byte, 55<<20))
	go func() { s.write(<-s.jobs); close(done) }()
	<-started
	defer func() { close(release); <-done }()
	second := make(chan struct{})
	go func() {
		set(s, 2, now, 20000, true, nil)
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
