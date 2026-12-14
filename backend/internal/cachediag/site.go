package cachediag

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	Code        = "PROMPT_CACHE_MISS"
	window      = 30 * time.Minute
	retention   = 24 * time.Hour
	maxSessions = 1024
	maxEvents   = 512
	maxBody     = 64 << 20
	maxMemory   = 144 << 20
	maxStored   = 1 << 30
)

type Observation struct {
	ID     string    `json:"request_id"`
	At     time.Time `json:"at"`
	Input  int       `json:"input"`
	Cached int       `json:"cached"`
}
type Incident struct {
	ID          uint64      `json:"id"`
	Code        string      `json:"code"`
	User        int64       `json:"user_id"`
	Key         int64       `json:"api_key_id"`
	Account     int64       `json:"account_id"`
	Group       int64       `json:"group_id"`
	Model       string      `json:"model"`
	Source      string      `json:"source"`
	Before      Observation `json:"before"`
	After       Observation `json:"after"`
	Raw         string      `json:"raw_status"`
	ArchivePath string      `json:"archive_path,omitempty"`
}
type Ticket struct {
	scope     [32]byte
	seq       uint64
	user, key int64
}

func (t Ticket) Valid() bool { return t.seq != 0 }

type Result struct {
	Observation
	Account, Group int64
	Model, Source  string
	Known, Owned   bool
}
type turn struct {
	seq          uint64
	begin        time.Time
	before, last Observation
	capture      bool
	body         []byte
	missing      string
}
type job struct {
	event         Incident
	before, after []byte
	stop          <-chan struct{}
}
type Site struct {
	mu          sync.Mutex
	turns       map[[32]byte]turn
	seq         uint64
	events      []Incident
	dir         string
	archives    map[uint64]archiveInfo
	memory      int
	stop        chan struct{}
	busy, dirty bool
	jobs        chan job
	pace        func(<-chan struct{}, int) string
	download    chan struct{}
}

func newSite() *Site {
	dir := os.Getenv("DATA_DIR")
	if dir == "" {
		dir = "/app/data"
	}
	return &Site{
		dir: dir, turns: make(map[[32]byte]turn), jobs: make(chan job, 1),
		archives: make(map[uint64]archiveInfo),
		pace:     paceWrite, download: make(chan struct{}, 1),
	}
}

var SiteWide = sync.OnceValue(func() *Site {
	s := newSite()
	s.restore(filepath.Join(s.dir, "prompt-cache-misses-v1.json"), time.Now())
	go s.persist()
	go func() {
		for j := range s.jobs {
			s.write(j)
		}
	}()
	return s
})

// Disabling capture also invalidates in-flight turns, including across a quick re-enable.
func (s *Site) SetRetention(enabled bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if enabled == (s.stop != nil) {
		return
	}
	if enabled {
		s.stop = make(chan struct{})
		return
	}
	close(s.stop)
	s.stop = nil
	for scope, t := range s.turns {
		s.memory -= cap(t.body)
		t.body, t.capture, t.missing = nil, false, ""
		s.turns[scope] = t
	}
}

// Capture arrival of every eligible turn, even if its eventual usage is missing.
func (s *Site) Begin(user, key int64, session string, at time.Time) Ticket {
	if user <= 0 || key <= 0 || session == "" {
		return Ticket{}
	}
	var scope [16]byte
	binary.BigEndian.PutUint64(scope[:8], uint64(user))
	binary.BigEndian.PutUint64(scope[8:], uint64(key))
	digest := sha256.Sum256([]byte(string(scope[:]) + session))
	s.mu.Lock()
	defer s.mu.Unlock()
	prior, exists := s.turns[digest]
	if !exists && len(s.turns) >= maxSessions {
		for k, v := range s.turns {
			s.memory -= cap(v.body)
			delete(s.turns, k)
			break
		}
	}
	s.seq++
	t := turn{seq: s.seq, begin: at, capture: s.stop != nil}
	if p := prior.last; !p.At.IsZero() && !at.Before(p.At) && at.Sub(p.At) < window {
		t.before = p
		t.body, t.missing = prior.body, prior.missing
	} else {
		s.memory -= cap(prior.body)
	}
	s.turns[digest] = t
	return Ticket{digest, s.seq, user, key}
}
func cleanText(v string) string {
	if len(v) > 256 {
		v = v[:256]
	}
	return strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return -1
		}
		return r
	}, v)
}
func (s *Site) Complete(k Ticket, r Result, body []byte) {
	if !k.Valid() {
		return
	}
	s.mu.Lock()
	p, ok := s.turns[k.scope]
	if !ok || p.seq != k.seq || !p.last.At.IsZero() {
		s.mu.Unlock()
		return
	}
	if !r.Known || r.Input <= 0 || r.Cached < 0 || r.Cached > r.Input || r.At.Before(p.begin) {
		s.memory -= cap(p.body)
		delete(s.turns, k.scope)
		s.mu.Unlock()
		return
	}
	r.ID = cleanText(r.ID)
	before := p.before
	prior, missing := p.body, p.missing
	p.body, p.missing = nil, ""
	p.before = Observation{}
	p.last = r.Observation
	s.turns[k.scope] = p
	miss := !before.At.IsZero() && warm(before) && r.Input >= before.Input-before.Input/5 &&
		r.Cached <= before.Cached/5 && before.Cached-r.Cached >= 4096
	if !miss {
		s.memory -= cap(prior)
		if p.capture && warm(r.Observation) {
			p.missing = s.reserve(body, r.Owned, false)
			if p.missing == "" {
				s.mu.Unlock()
				snapshot := ownBody(body, r.Owned)
				s.mu.Lock()
				current, present := s.turns[k.scope]
				if !present || current.seq != k.seq || !current.capture {
					s.memory -= cap(snapshot)
					s.mu.Unlock()
					return
				}
				p.body = snapshot
			}
		}
		s.turns[k.scope] = p
		s.mu.Unlock()
		return
	}
	id := uint64(time.Now().UnixNano())
	if n := len(s.events); n > 0 && id <= s.events[n-1].ID {
		id = s.events[n-1].ID + 1
	}
	e := Incident{ID: id, Code: Code, User: k.user, Key: k.key, Account: r.Account, Group: r.Group, Model: cleanText(r.Model), Source: r.Source, Before: before, After: r.Observation}
	switch {
	case !p.capture:
		e.Raw = "disabled"
	case missing != "":
		e.Raw = missing
	case len(prior) == 0:
		e.Raw = "unavailable"
	case s.busy:
		e.Raw = "busy"
	default:
		e.Raw = s.reserve(body, r.Owned, true)
	}
	stop := s.stop
	if e.Raw == "" {
		e.Raw = "pending"
		s.busy = true
	} else {
		s.memory -= cap(prior)
	}
	if len(s.events) >= maxEvents {
		s.events = s.events[1:]
	}
	s.events = append(s.events, e)
	s.dirty = true
	s.mu.Unlock()
	if e.Raw == "pending" {
		// busy is held until the single writer finishes, so the slot is reserved.
		s.jobs <- job{event: e, before: prior, after: ownBody(body, r.Owned), stop: stop}
	}
}

func warm(o Observation) bool {
	return o.Cached >= 4096 && o.Cached >= o.Input/2
}

func ownBody(body []byte, owned bool) []byte {
	if owned {
		return body
	}
	b := make([]byte, len(body))
	copy(b, body)
	return b
}

// Reserve before copying. A WS snapshot already owns its entire backing allocation.
func (s *Site) reserve(body []byte, owned, confirmed bool) string {
	n := len(body)
	if n == 0 {
		return "unavailable"
	}
	if owned {
		n = cap(body)
	}
	if len(body) > maxBody || n > maxMemory {
		return "limit"
	}
	// A confirmed drop takes priority over speculative snapshots of idle sessions.
	// In-flight turns and the writer keep their reservations.
	if confirmed && n > maxMemory-s.memory {
		for scope, t := range s.turns {
			if t.last.At.IsZero() || t.body == nil {
				continue
			}
			s.memory -= cap(t.body)
			t.body, t.missing = nil, "limit"
			s.turns[scope] = t
			if n <= maxMemory-s.memory {
				break
			}
		}
	}
	if n > maxMemory-s.memory {
		return "limit"
	}
	s.memory += n
	return ""
}
func (s *Site) List(now time.Time) []Incident {
	s.mu.Lock()
	out := make([]Incident, 0, len(s.events))
	for _, e := range s.events {
		if now.Sub(e.After.At) < retention {
			out = append(out, e)
		}
	}
	s.mu.Unlock()
	slices.SortStableFunc(out, func(a, b Incident) int { return b.After.At.Compare(a.After.At) })
	return out
}
func (s *Site) persist() {
	path := filepath.Join(s.dir, "prompt-cache-misses-v1.json")
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for now := range ticker.C {
		s.flush(path, now)
	}
}
func (s *Site) restore(path string, now time.Time) {
	var old []Incident
	if f, err := os.Open(path); err == nil {
		if json.NewDecoder(io.LimitReader(f, 2<<20)).Decode(&old) != nil || len(old) > maxEvents {
			old = nil
		}
		f.Close()
	}
	// Runs at startup before the site is published.
	archives := s.readArchives(now)
	for _, e := range old {
		if _, found := archives[e.ID]; found || now.Sub(e.After.At) >= retention {
			continue
		}
		e.ArchivePath = ""
		if e.Raw == "pending" || e.Raw == "saved" {
			e.Raw = "restart"
		} else if e.Raw == "archived" {
			e.Raw = "unavailable"
		}
		s.events = append(s.events, e)
	}
	for _, e := range archives {
		s.events = append(s.events, e)
	}
	slices.SortFunc(s.events, func(a, b Incident) int { return a.After.At.Compare(b.After.At) })
	if len(s.events) > maxEvents {
		s.events = s.events[len(s.events)-maxEvents:]
	}
}
func (s *Site) flush(path string, now time.Time) {
	s.mu.Lock()
	for scope, t := range s.turns {
		at := t.last.At
		if at.IsZero() {
			at = t.begin
		}
		if now.Sub(at) >= window {
			s.memory -= cap(t.body)
			delete(s.turns, scope)
		}
	}
	keep := s.events[:0]
	for _, e := range s.events {
		if now.Sub(e.After.At) >= retention {
			s.dirty = true
			continue
		}
		keep = append(keep, e)
	}
	s.events = keep
	need := s.dirty
	var snapshot []Incident
	if need {
		snapshot = slices.Clone(s.events)
		s.dirty = false
	}
	s.mu.Unlock()
	s.cleanup(now)
	if !need {
		return
	}
	data, err := json.Marshal(snapshot)
	if err == nil {
		err = writeMeta(path, data)
	}
	if err != nil {
		s.mu.Lock()
		s.dirty = true
		s.mu.Unlock()
	}
}
func writeMeta(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".cache-miss-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}
func paceWrite(stop <-chan struct{}, offset int) string {
	if offset != 0 {
		select {
		case <-stop:
			return "disabled"
		case <-time.After(125 * time.Millisecond):
		}
	}
	if offset%(4<<20) == 0 {
		for _, q := range []struct {
			file, kind string
			limit      float64
		}{{"io", "full", 3}, {"memory", "some", 5}} {
			data, _ := os.ReadFile("/proc/pressure/" + q.file)
			for _, line := range strings.Split(string(data), "\n") {
				f := strings.Fields(line)
				if len(f) < 2 || f[0] != q.kind {
					continue
				}
				if n, e := strconv.ParseFloat(strings.TrimPrefix(f[1], "avg10="), 64); e == nil && n >= q.limit {
					return "pressure"
				}
			}
		}
	}
	return ""
}
