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
	maxStored   = 144 << 20
	maxRolling  = 144 << 20
)

type Observation struct {
	ID     string    `json:"request_id"`
	At     time.Time `json:"at"`
	Input  int       `json:"input"`
	Cached int       `json:"cached"`
}
type Incident struct {
	ID        uint64      `json:"id"`
	Code      string      `json:"code"`
	User      int64       `json:"user_id"`
	Key       int64       `json:"api_key_id"`
	Account   int64       `json:"account_id"`
	Group     int64       `json:"group_id"`
	Model     string      `json:"model"`
	Source    string      `json:"source"`
	Before    Observation `json:"before"`
	After     Observation `json:"after"`
	Raw       string      `json:"raw_status"`
	RawBefore string      `json:"raw_before_status,omitempty"`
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
	body         []byte
	older        []byte
	bodyStatus   string
}
type job struct {
	id            uint64
	before, after []byte
}
type rawKey struct {
	id     uint64
	before bool
}
type Site struct {
	mu          sync.Mutex
	turns       map[[32]byte]turn
	seq         uint64
	events      []Incident
	raw         map[rawKey]*sealed
	memory      int
	bytes       int
	busy, dirty bool
	jobs        chan job
	seal        func([]byte) (*sealed, error)
}

func newSite() *Site {
	return &Site{turns: map[[32]byte]turn{}, raw: map[rawKey]*sealed{}, jobs: make(chan job, 1), seal: paceSeal}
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
		for k, v := range s.turns {
			s.memory -= len(v.body) + len(v.older)
			delete(s.turns, k)
			break
		}
	}
	s.memory -= len(prior.older)
	s.seq++
	t := turn{seq: s.seq, begin: at}
	if p := prior.last; !p.At.IsZero() && !at.Before(p.At) && at.Sub(p.At) < window {
		t.before = p
		t.body, t.bodyStatus = prior.body, prior.bodyStatus
	} else {
		s.memory -= len(prior.body)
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
func warm(o Observation) bool {
	return o.Cached >= 4096 && o.Cached >= o.Input/2
}

func missingBody(status string) string {
	if status == "" {
		return "unavailable"
	}
	return status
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
		s.memory -= len(p.body) + len(p.older)
		delete(s.turns, k.scope)
		s.mu.Unlock()
		return
	}
	r.ID = cleanText(r.ID)
	before := p.before
	beforeBody, beforeStatus := p.body, missingBody(p.bodyStatus)
	p.before, p.last = Observation{}, r.Observation
	p.body, p.bodyStatus = nil, ""
	s.turns[k.scope] = p
	miss := !before.At.IsZero() && warm(before) && r.Input >= before.Input-before.Input/5 &&
		r.Cached <= before.Cached/5 && before.Cached-r.Cached >= 4096
	if !miss {
		p.older = beforeBody
		switch {
		case len(body) == 0:
			p.bodyStatus = "unavailable"
		case len(body) > maxBody || s.memory+len(body) > maxRolling:
			p.bodyStatus = "limit"
		default:
			// Reserve before cloning to bound concurrent allocs, and never clone while
			// holding the site mutex. A turn that races ahead loses this snapshot.
			n := len(body)
			s.memory += n
			if !r.Owned {
				p.bodyStatus = "unavailable"
				s.turns[k.scope] = p
				s.mu.Unlock()
				body = bytes.Clone(body)
				s.mu.Lock()
				current, present := s.turns[k.scope]
				if !present || current.seq != k.seq {
					s.memory -= n
					s.mu.Unlock()
					return
				}
			}
			p.body, p.bodyStatus = body, "available"
		}
		s.turns[k.scope] = p
		s.mu.Unlock()
		return
	}

	id := uint64(time.Now().UnixNano())
	if n := len(s.events); n > 0 && id <= s.events[n-1].ID {
		id = s.events[n-1].ID + 1
	}
	e := Incident{ID: id, Code: Code, User: k.user, Key: k.key, Account: r.Account, Group: r.Group,
		Model: cleanText(r.Model), Source: r.Source, Before: before, After: r.Observation}
	j := job{id: id}
	budget := maxStored - s.bytes
	// Prefer retaining a complete pair. If a side is unavailable, keep an
	// available side rather than recording neither. Never wait for the writer.
	switch {
	case len(beforeBody) > 0 && len(body) > 0 && len(body) <= maxBody &&
		len(beforeBody)+len(body) <= budget && !s.busy && s.memory+len(body) <= maxRolling:
		j.before, j.after = beforeBody, body
		e.RawBefore, e.Raw = "pending", "pending"
	default:
		// Under pressure preserve the prior public behavior: prefer the miss.
		switch {
		case len(body) == 0:
			e.Raw = "unavailable"
		case len(body) > maxBody || len(body) > budget || s.memory+len(body) > maxRolling:
			e.Raw = "limit"
		case s.busy:
			e.Raw = "busy"
		default:
			e.Raw = "pending"
			j.after = body
			budget -= len(body)
		}
		switch {
		case len(beforeBody) == 0:
			e.RawBefore = beforeStatus
		case len(beforeBody) > budget:
			e.RawBefore = "limit"
		case s.busy:
			e.RawBefore = "busy"
		default:
			e.RawBefore = "pending"
			j.before = beforeBody
		}
	}
	s.memory += len(j.after)
	if len(j.before) == 0 {
		s.memory -= len(beforeBody)
	}
	accepted := len(j.before)+len(j.after) != 0
	if accepted {
		s.busy = true
	}
	if len(s.events) >= maxEvents {
		s.events = s.events[1:]
	}
	s.events = append(s.events, e)
	s.dirty = true
	s.mu.Unlock()
	if accepted {
		if !r.Owned {
			j.after = bytes.Clone(j.after)
		}
		select {
		case s.jobs <- j:
		default:
			s.finish(j, nil, nil, errBusy, errBusy)
		}
	}
}

func (s *Site) write(j job) {
	var before, after *sealed
	var be, ae error
	if len(j.before) != 0 {
		before, be = s.seal(j.before)
	}
	if len(j.after) != 0 {
		if be == errPressure {
			ae = errPressure
		} else {
			after, ae = s.seal(j.after)
		}
	}
	s.finish(j, before, after, be, ae)
}

var errPressure = errors.New("resource pressure")
var errBusy = errors.New("writer unavailable")

func (s *Site) finish(j job, before, after *sealed, be, ae error) {
	s.mu.Lock()
	keep := func(old string, key rawKey, snap *sealed, err error) (string, bool) {
		if old != "pending" {
			return old, false
		}
		switch {
		case err == errPressure:
			return "pressure", false
		case err == errBusy:
			return "busy", false
		case err != nil || snap == nil:
			return "io", false
		default:
			s.raw[key] = snap
			s.bytes += snap.size
			return "saved", true
		}
	}
	var a, b bool
	for i := len(s.events) - 1; i >= 0; i-- {
		e := &s.events[i]
		if e.ID != j.id {
			continue
		}
		e.RawBefore, b = keep(e.RawBefore, rawKey{j.id, true}, before, be)
		e.Raw, a = keep(e.Raw, rawKey{j.id, false}, after, ae)
		s.dirty = true
		break
	}
	s.memory -= len(j.before) + len(j.after)
	s.busy = false
	s.mu.Unlock()
	if !b {
		before.close()
	}
	if !a {
		after.close()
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
	return s.DownloadSide(id, false, now, send)
}
func (s *Site) DownloadSide(id uint64, before bool, now time.Time, send func(int) io.Writer) (bool, error) {
	s.mu.Lock()
	var snap *sealed
	for _, e := range s.events {
		if e.ID == id && now.Sub(e.After.At) < retention {
			snap = s.raw[rawKey{id, before}]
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
		if e.RawBefore == "pending" || e.RawBefore == "saved" {
			e.RawBefore = "restart"
		}
		s.events = append(s.events, e)
	}
}
func (s *Site) flush(path string, now time.Time) {
	s.mu.Lock()
	for scope, t := range s.turns {
		observed := t.last.At
		if observed.IsZero() {
			observed = t.begin
		}
		if now.Sub(observed) >= window {
			s.memory -= len(t.body) + len(t.older)
			delete(s.turns, scope)
		}
	}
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
		if !live[id.id] {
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
