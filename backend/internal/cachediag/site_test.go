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

func TestRollingPairOnlyWritesOnMissAndUsesAdjacentBytes(t *testing.T) {
	s := newSite()
	now := time.Now()
	s.seal = seal
	f := filepath.Join(t.TempDir(), "meta.json")
	older := []byte("discard this older warm turn")
	set(s, 1, now, 21000, true, older)
	prior := []byte(" { \"input\": [1,2] }\n")
	set(s, 1, now.Add(time.Second), 20500, true, prior)
	expectedPrior := bytes.Clone(prior)
	prior[0] = 'X'
	s.flush(f, now.Add(time.Second))
	if len(s.jobs) != 0 || s.bytes != 0 || s.memory != len(prior)+len(older) || len(s.List(now)) != 0 {
		t.Fatal("warm path wrote or did not keep the two adjacent turns")
	}
	if _, err := os.Stat(f); !os.IsNotExist(err) {
		t.Fatalf("warm path wrote metadata: %v", err)
	}
	next := []byte("{\"input\": [1,3]}\n")
	expectedNext := bytes.Clone(next)
	set(s, 1, now.Add(2*time.Second), 0, true, next)
	next[0] = 'Y'
	if len(s.jobs) != 1 || s.memory != len(prior)+len(next) {
		t.Fatal("pair did not queue as one job")
	}
	s.write(<-s.jobs)
	e := s.List(now)[0]
	if e.Raw != "saved" || e.RawBefore != "saved" || s.memory != 0 {
		t.Fatal(e, s.memory)
	}
	for _, tc := range []struct {
		before bool
		want   []byte
	}{{true, expectedPrior}, {false, expectedNext}} {
		var got bytes.Buffer
		ok, err := s.DownloadSide(e.ID, tc.before, now, func(n int) io.Writer {
			if n != len(tc.want) {
				t.Fatal(n)
			}
			return &got
		})
		if !ok || err != nil || !bytes.Equal(got.Bytes(), tc.want) {
			t.Fatal(tc.before, ok, err)
		}
	}
	s.flush(f, now)
	r := newSite()
	r.restore(f, now)
	if e := r.List(now)[0]; e.Raw != "restart" || e.RawBefore != "restart" {
		t.Fatal(e)
	}
	s.flush(f, now.Add(2*time.Hour))
	if s.bytes != 0 || s.memory != 0 {
		t.Fatal("expired buffers were retained")
	}
}

func TestRollingPair55MiBAndBackpressure(t *testing.T) {
	s := newSite()
	now := time.Now()
	x := s.Begin(7, 1, "fixture", now)
	s.Complete(x, Result{Observation: Observation{At: now, Input: 22000, Cached: 21000}, Known: true, Owned: true}, make([]byte, 55<<20))
	x = s.Begin(7, 1, "fixture", now.Add(time.Second))
	s.Complete(x, Result{Observation: Observation{At: now.Add(time.Second), Input: 22000, Cached: 0}, Known: true, Owned: true}, make([]byte, 55<<20))
	j := <-s.jobs
	if len(j.before) != 55<<20 || len(j.after) != 55<<20 || s.memory != 110<<20 {
		t.Fatal("large pair did not fit")
	}
	var calls int
	s.seal = func([]byte) (*sealed, error) { calls++; return nil, errPressure }
	s.write(j)
	e := s.List(now)[0]
	if calls != 1 || e.Raw != "pressure" || e.RawBefore != "pressure" || s.memory != 0 {
		t.Fatal(calls, e, s.memory)
	}
}

func TestRollingSnapshotExpiresAndOverlapDoesNotReuseBody(t *testing.T) {
	s := newSite()
	now := time.Now()
	set(s, 1, now, 21000, true, []byte("baseline"))
	_ = s.Begin(7, 1, "demo", now.Add(time.Second))
	overlap := s.Begin(7, 1, "demo", now.Add(2*time.Second))
	s.Complete(overlap, Result{Observation: Observation{At: now.Add(3 * time.Second), Input: 22000}, Known: true}, []byte("not adjacent"))
	if s.memory != len("not adjacent") || len(s.List(now)) != 0 || len(s.jobs) != 0 {
		t.Fatal("overlap kept wrong baseline")
	}
	set(s, 1, now.Add(4*time.Second), 21000, true, []byte("expires"))
	s.flush(filepath.Join(t.TempDir(), "meta.json"), now.Add(31*time.Minute))
	if s.memory != 0 || len(s.turns) != 0 {
		t.Fatal("expired warm baseline survived")
	}
}
