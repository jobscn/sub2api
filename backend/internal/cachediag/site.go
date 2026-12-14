package cachediag

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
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
	retention   = time.Hour
	maxSessions = 1024
	maxEvents   = 512
	maxBody     = 64 << 20
	maxStored   = 96 << 20
)

type Observation struct {
	ID     string    `json:"request_id"`
	At     time.Time `json:"at"`
	Input  int       `json:"input"`
	Cached int       `json:"cached"`
}
type Incident struct {
	ID      uint64      `json:"id"`
	Code    string      `json:"code"`
	User    int64       `json:"user_id"`
	Key     int64       `json:"api_key_id"`
	Account int64       `json:"account_id"`
	Group   int64       `json:"group_id"`
	Model   string      `json:"model"`
	Source  string      `json:"source"`
	Before  Observation `json:"before"`
	After   Observation `json:"after"`
	Raw     string      `json:"raw_status"`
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
}
type job struct {
	id   uint64
	body []byte
}
type Site struct {
	mu          sync.Mutex
	turns       map[[32]byte]turn
	seq         uint64
	events      []Incident
	raw         map[uint64]*sealed
	bytes       int
	busy, dirty bool
	jobs        chan job
	seal        func([]byte) (*sealed, error)
}

func newSite() *Site {
	return &Site{turns: map[[32]byte]turn{}, raw: map[uint64]*sealed{}, jobs: make(chan job, 1), seal: paceSeal}
}

var SiteWide = sync.OnceValue(func() *Site {
	s := newSite()
	go s.persist()
	go func() {
		for j := range s.jobs {
			s.write(j)
		}
	}()
	return s
})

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
		for k := range s.turns {
			delete(s.turns, k)
			break
		}
	}
	s.seq++
	t := turn{seq: s.seq, begin: at}
	if p := prior.last; !p.At.IsZero() && !at.Before(p.At) && at.Sub(p.At) < window {
		t.before = p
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
		delete(s.turns, k.scope)
		s.mu.Unlock()
		return
	}
	r.ID = cleanText(r.ID)
	before := p.before
	p.before = Observation{}
	p.last = r.Observation
	s.turns[k.scope] = p
	if before.At.IsZero() || before.Cached < 4096 || before.Cached < before.Input/2 ||
		r.Input < before.Input-before.Input/5 || r.Cached > before.Cached/5 || before.Cached-r.Cached < 4096 {
		s.mu.Unlock()
		return
	}
	id := uint64(time.Now().UnixNano())
	if n := len(s.events); n > 0 && id <= s.events[n-1].ID {
		id = s.events[n-1].ID + 1
	}
	e := Incident{ID: id, Code: Code, User: k.user, Key: k.key, Account: r.Account, Group: r.Group, Model: cleanText(r.Model), Source: r.Source, Before: before, After: r.Observation}
	accepted := false
	switch {
	case len(body) == 0:
		e.Raw = "unavailable"
	case len(body) > maxBody || s.bytes+len(body) > maxStored:
		e.Raw = "limit"
	case s.busy:
		e.Raw = "busy"
	default:
		e.Raw = "pending"
		s.busy = true
		accepted = true
	}
	if len(s.events) >= maxEvents {
		s.events = s.events[1:]
	}
	s.events = append(s.events, e)
	s.dirty = true
	s.mu.Unlock()
	if accepted {
		if !r.Owned {
			body = bytes.Clone(body)
		}
		select {
		case s.jobs <- job{id, body}:
		default:
			s.finish(id, nil, errBusy)
		}
	}
}
func (s *Site) write(j job) { snap, err := s.seal(j.body); s.finish(j.id, snap, err) }

var errPressure = errors.New("resource pressure")
var errBusy = errors.New("writer unavailable")

func (s *Site) finish(id uint64, snap *sealed, err error) {
	s.mu.Lock()
	saved := false
	for i := len(s.events) - 1; i >= 0; i-- {
		e := &s.events[i]
		if e.ID != id {
			continue
		}
		switch {
		case err == errPressure:
			e.Raw = "pressure"
		case err == errBusy:
			e.Raw = "busy"
		case err != nil || snap == nil:
			e.Raw = "io"
		default:
			e.Raw = "saved"
			s.raw[id] = snap
			s.bytes += snap.size
			saved = true
		}
		s.dirty = true
		break
	}
	s.busy = false
	s.mu.Unlock()
	if !saved {
		snap.close()
	}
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
func (s *Site) Download(id uint64, now time.Time, send func(int) io.Writer) (bool, error) {
	s.mu.Lock()
	var snap *sealed
	for _, e := range s.events {
		if e.ID == id && now.Sub(e.After.At) < retention {
			snap = s.raw[id]
			break
		}
	}
	s.mu.Unlock()
	if snap == nil {
		return false, nil
	}
	return true, snap.write(send(snap.size))
}
func (s *Site) persist() {
	dir := os.Getenv("DATA_DIR")
	if dir == "" {
		dir = "/app/data"
	}
	path := filepath.Join(dir, "prompt-cache-misses-v1.json")
	s.restore(path, time.Now())
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for now := range ticker.C {
		s.flush(path, now)
	}
}
func (s *Site) restore(path string, now time.Time) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	var old []Incident
	if json.NewDecoder(io.LimitReader(f, 2<<20)).Decode(&old) != nil || len(old) > maxEvents {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.events) != 0 {
		return
	}
	for _, e := range old {
		if now.Sub(e.After.At) >= retention {
			continue
		}
		if e.Raw == "pending" || e.Raw == "saved" {
			e.Raw = "restart"
		}
		s.events = append(s.events, e)
	}
}
func (s *Site) flush(path string, now time.Time) {
	s.mu.Lock()
	live := make(map[uint64]bool, len(s.events))
	keep := s.events[:0]
	for _, e := range s.events {
		if now.Sub(e.After.At) >= retention {
			s.dirty = true
			continue
		}
		keep = append(keep, e)
		live[e.ID] = true
	}
	s.events = keep
	var retired []*sealed
	for id, r := range s.raw {
		if !live[id] {
			delete(s.raw, id)
			s.bytes -= r.size
			retired = append(retired, r)
		}
	}
	need := s.dirty
	var snapshot []Incident
	if need {
		snapshot = slices.Clone(s.events)
		s.dirty = false
	}
	s.mu.Unlock()
	for _, r := range retired {
		r.close()
	}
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
func paceSeal(b []byte) (*sealed, error) {
	time.Sleep(500 * time.Millisecond)
	return sealPaced(b, func(i int) error {
		if i%(1<<20) != 0 {
			return nil
		}
		if i != 0 {
			time.Sleep(250 * time.Millisecond)
		}
		if i%(4<<20) != 0 {
			return nil
		}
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
					return errPressure
				}
			}
		}
		return nil
	})
}
