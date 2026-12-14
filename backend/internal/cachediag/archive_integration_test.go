//go:build integration

package cachediag

import (
	"bytes"
	"crypto/sha256"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPacedArchiveLargePair(t *testing.T) {
	t.Setenv("DATA_DIR", t.TempDir())
	s := newSite()
	s.SetRetention(true)
	start := time.Now()
	body := bytes.Repeat([]byte(" "), 55<<20)
	copy(body, `{"input":"before"}`)
	before := sha256.Sum256(body)
	set(s, 1, start, 20000, true, body)
	copy(body, `{"input":"after"} `)
	after := sha256.Sum256(body)
	set(s, 1, time.Now(), 0, true, body)
	clear(body)
	if s.memory != 110<<20 || len(s.jobs) != 1 {
		t.Fatal("pair did not fit in the shared budget")
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.write(<-s.jobs)
	}()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	var longest time.Duration
	var calls int
loop:
	for {
		select {
		case <-done:
			break loop
		case <-tick.C:
			at := time.Now()
			set(s, 2, at, 20000, true, []byte(`{"input":"test"}`))
			longest = max(longest, time.Since(at))
			calls++
		}
	}
	t.Logf("elapsed %s, concurrent observations %d, longest observation %s", time.Since(start), calls, longest)
	if calls == 0 || longest > time.Second {
		t.Fatal("observations stalled")
	}
	restored := newSite()
	restored.restore(filepath.Join(s.dir, "prompt-cache-misses-v1.json"), time.Now())
	events := restored.List(time.Now())
	if len(events) != 1 || events[0].Raw != "archived" {
		t.Fatal("missing pair after restart", s.List(time.Now()))
	}
	for name, want := range map[string][32]byte{"before.json": before, "after.json": after} {
		f, err := os.Open(filepath.Join(s.dir, events[0].ArchivePath, name))
		if err != nil {
			t.Fatal(err)
		}
		hash := sha256.New()
		n, err := io.Copy(hash, f)
		f.Close()
		if err != nil || n != 55<<20 || !bytes.Equal(hash.Sum(nil), want[:]) {
			t.Fatal(name, n, err)
		}
	}
}
