package cachediag

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const Code = "PROMPT_CACHE_MISS"
const window = 30 * time.Minute
const retention = time.Hour
const captureTTL = 10 * time.Minute
const maxSessions = 64
const maxEvents = 128

type Scope struct {
	Owner, Key int64
	Session    string
}
type Turn struct {
	At            time.Time
	Stage         string
	Input, Cached int
}
type Sample struct {
	Scope
	Turn
	Started      time.Time
	Account      int64
	Model, Route string
}
type Event struct {
	ID, Code                                   string
	Key                                        int64
	Before, After                              Turn
	Diff                                       Difference
	ModelChanged, AccountChanged, RouteChanged bool
}
type record struct {
	Owner int64
	Event Event
}
type State struct {
	Events       []Event
	CaptureUntil time.Time
	Pair         string
	Capturing    bool
	Notice       string
}
type fingerprint [32]byte
type baseline struct {
	owner        int64
	turn         Turn
	account      int64
	model, route fingerprint
	sk           sketch
	raw          *sealed
}
type consent struct {
	from, until   time.Time
	pair, notice  string
	before, after *sealed
	written       int
}
type Store struct {
	mu       sync.Mutex
	last     map[fingerprint]baseline
	events   []record
	captures map[int64]*consent
	path     string
	persist  chan struct{}
	sealing  bool
	seal     func([]byte) (*sealed, error)
}

func New(path string) *Store {
	s := &Store{seal: seal, last: make(map[fingerprint]baseline), captures: make(map[int64]*consent), path: path, persist: make(chan struct{}, 1)}
	if path != "" {
		if f, e := os.Open(path); e == nil {
			defer f.Close()
			var events []record
			if json.NewDecoder(io.LimitReader(f, 1<<20)).Decode(&events) == nil && len(events) <= maxEvents {
				s.events = events
			}
		}
	}
	return s
}

// The metadata journal never stores session identifiers, prompt hashes or bodies.
func (s *Store) run() {
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	for {
		select {
		case now := <-t.C:
			s.mu.Lock()
			s.expire(now)
			s.mu.Unlock()
		case <-s.persist:
			s.flush()
		}
	}
}
func (s *Store) flush() {
	s.mu.Lock()
	b, e := json.Marshal(s.events)
	s.mu.Unlock()
	if e != nil || s.path == "" {
		return
	}
	f, e := os.CreateTemp(filepath.Dir(s.path), ".cache-diag-")
	if e != nil {
		return
	}
	_, e = f.Write(b)
	err := f.Close()
	if e == nil && err == nil {
		_ = os.Rename(f.Name(), s.path)
	}
	os.Remove(f.Name())
}

var Default = sync.OnceValue(func() *Store {
	dir := os.Getenv("DATA_DIR")
	if dir == "" {
		dir = "/app/data"
	}
	s := New(filepath.Join(dir, "prompt-cache-events.json"))
	go s.run()
	return s
})

func (s *Store) dirty() {
	select {
	case s.persist <- struct{}{}:
	default:
	}
}
func (s *Store) expire(now time.Time) {
	for k, v := range s.last {
		if !now.Before(v.turn.At.Add(window)) {
			v.raw.close()
			delete(s.last, k)
		}
	}
	for k, c := range s.captures {
		if !now.Before(c.until) {
			s.clear(k)
		}
	}
	n := len(s.events)
	keep := n
	for keep > 0 && !now.Before(s.events[keep-1].Event.After.At.Add(retention)) {
		keep--
	}
	if n != keep {
		s.events = s.events[:keep]
		s.dirty()
	}
}
func (s *Store) clear(owner int64) {
	if c := s.captures[owner]; c != nil {
		c.before.close()
		c.after.close()
		delete(s.captures, owner)
	}
	for k, v := range s.last {
		if v.owner == owner {
			v.raw.close()
			v.raw = nil
			s.last[k] = v
		}
	}
}
func (s *Store) Set(owner int64, on bool, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expire(now)
	s.clear(owner)
	if on {
		if owner <= 0 || len(s.captures) >= 2 {
			return false
		}
		s.captures[owner] = &consent{from: now, until: now.Add(captureTTL)}
	}
	return true
}
func (s *Store) List(owner int64, now time.Time) State {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expire(now)
	out := State{Events: []Event{}}
	if c := s.captures[owner]; c != nil {
		out.Capturing = true
		out.CaptureUntil = c.until
		out.Pair = c.pair
		out.Notice = c.notice
	}
	for _, v := range s.events {
		if v.Owner == owner {
			out.Events = append(out.Events, v.Event)
		}
	}
	return out
}
func (s *Store) Download(owner int64, id, side string, now time.Time, send func(size int) io.Writer) bool {
	return s.Read(owner, id, side, now, -1, send)
}

// offset is a zero-based preview start; -1 requests the full download.
func (s *Store) Read(owner int64, id, side string, now time.Time, offset int, send func(size int) io.Writer) bool {
	s.mu.Lock()
	s.expire(now)
	c := s.captures[owner]
	if c == nil || id == "" || id != c.pair || (side != "before" && side != "after") {
		s.mu.Unlock()
		return false
	}
	raw := c.before
	if side == "after" {
		raw = c.after
	}
	s.mu.Unlock()
	// Closing a snapshot aborts an in-progress read; no locks around network I/O.
	if raw == nil {
		return false
	}
	if offset == -1 {
		return raw.write(send(raw.size)) == nil
	}
	if offset < 0 || offset >= raw.size {
		return false
	}
	end := min(raw.size, offset+16*1024)
	return raw.writeRange(send(end-offset), offset, end) == nil
}
func (s *Store) Observe(a Sample, b []byte) {
	if a.Owner <= 0 || a.Key <= 0 || a.Session == "" || len(b) == 0 || a.Input <= 0 || a.Cached < 0 || a.Cached > a.Input || a.Started.IsZero() {
		return
	}
	k := sha256.Sum256([]byte(fmt.Sprintf("%d:%d:%s", a.Owner, a.Key, a.Session)))
	warm := a.Cached >= 4096 && a.Cached >= a.Input/2
	s.mu.Lock()
	s.expire(a.At)
	_, exists := s.last[k]
	s.mu.Unlock()
	if !warm && !exists {
		return
	}
	sk := inspect(b)
	cur := baseline{owner: a.Owner, turn: a.Turn, account: a.Account, model: sha256.Sum256([]byte(a.Model)), route: sha256.Sum256([]byte(a.Route)), sk: sk}
	s.mu.Lock()
	defer s.mu.Unlock()
	prev, ok := s.last[k]
	if ok && a.Started.Before(prev.turn.At) {
		prev.raw.close()
		delete(s.last, k)
		return
	}
	if ok {
		delete(s.last, k)
	}
	miss := ok && a.Input >= prev.turn.Input*8/10 && a.Cached <= prev.turn.Cached/5 && prev.turn.Cached-a.Cached >= 4096
	var id string
	if miss {
		id = rand.Text()
		ev := Event{ID: id, Code: Code, Key: a.Key, Before: prev.turn, After: cur.turn, Diff: compare(prev.sk, sk), ModelChanged: prev.model != cur.model, RouteChanged: prev.route != cur.route, AccountChanged: prev.account != cur.account}
		s.events = append([]record{{a.Owner, ev}}, s.events[:min(len(s.events), maxEvents-1)]...)
		s.dirty()
	}
	if warm {
		if len(s.last) >= maxSessions {
			var oldest fingerprint
			var at time.Time
			for key, v := range s.last {
				if at.IsZero() || v.turn.At.Before(at) {
					oldest = key
					at = v.turn.At
				}
			}
			s.last[oldest].raw.close()
			delete(s.last, oldest)
		}
		s.last[k] = cur
	}

	c := s.captures[a.Owner]
	if c == nil || c.pair != "" || a.Started.Before(c.from) || !a.At.Before(c.until) || !(warm || miss && prev.raw != nil) {
		prev.raw.close()
		return
	}
	if !miss {
		prev.raw.close()
		prev.raw = nil
	}
	defer func() { prev.raw.close() }()
	switch {
	case s.sealing:
		c.notice = "busy"
		return
	case len(b) > maxBody || c.written+len(b) > 512<<20:
		c.notice = "quota"
		return
	case sk.unsafe:
		c.notice = "sensitive"
		return
	}
	// A single nonblocking reservation. Never hold the process-wide lock
	// while scanning sensitive markers, encrypting or writing the request.
	s.sealing = true
	c.written += len(b)
	s.mu.Unlock()
	var snap *sealed
	var err error
	sensitive := bytes.Contains(b, []byte("Bearer ")) || bytes.Contains(b, []byte("sk-")) || bytes.Contains(b, []byte("PRIVATE KEY"))
	if !sensitive {
		snap, err = s.seal(b)
	}
	s.mu.Lock()
	s.sealing = false
	if s.captures[a.Owner] != c || !time.Now().Before(c.until) {
		snap.close()
		return
	}
	if sensitive {
		c.notice = "sensitive"
		return
	}
	if err != nil || snap == nil {
		c.notice = "io"
		return
	}
	if warm {
		if current, ok := s.last[k]; !ok || !current.turn.At.Equal(a.At) {
			snap.close()
			return
		}
	}
	// A consent holds only the newest warm baseline or one complete incident.
	for other, v := range s.last {
		if v.owner == a.Owner && v.raw != nil {
			v.raw.close()
			v.raw = nil
			s.last[other] = v
		}
	}
	c.notice = ""
	if miss {
		c.before = prev.raw
		c.after = snap
		prev.raw = nil
		c.pair = id
	} else {
		cur.raw = snap
		s.last[k] = cur
	}
}
