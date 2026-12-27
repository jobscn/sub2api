package middleware

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"os"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	hu "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/pkg/sysutil"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/shirou/gopsutil/v4/mem"
)

const (
	unitMiB                 int64 = 1 << 20
	smallUnitsPerMiB        int64 = 8
	leaseKey                      = service.ResponsesBodyLeaseKey
	admissionSampleInterval       = 200 * time.Millisecond
)

func isResponsesPost(c *gin.Context) bool {
	if c.Request == nil || c.Request.Method != http.MethodPost {
		return false
	}
	switch c.FullPath() {
	case "/v1/responses", "/v1/responses/*subpath", "/responses", "/responses/*subpath",
		"/backend-api/codex/responses", "/backend-api/codex/responses/*subpath":
		return true
	}
	return false
}

// ResponsesAdmission returns a single shared pair for all HTTP aliases. It
// neither acquires an account/user slot nor touches WebSocket upgrades.
func ResponsesAdmission(cfg *config.GatewayConfig) (gin.HandlerFunc, gin.HandlerFunc) {
	return ResponsesAdmissionWithSettings(cfg, nil, nil)
}

// ResponsesAdmissionWithSettings attaches the one shared ingress budget.
func ResponsesAdmissionWithSettings(cfg *config.GatewayConfig, svc *service.SettingService, buffer *hu.BodyMemoryBudget) (gin.HandlerFunc, gin.HandlerFunc) {
	limit := cfg.ResponsesAdmissionMiB
	capacity := sysutil.SystemMemoryBytes()
	if limit < 0 {
		limit = 0
		if sysutil.SmallLinuxHost(runtime.GOOS, capacity) {
			limit = 128
		}
	}
	if limit == 0 && svc == nil {
		next := func(c *gin.Context) { c.Next() }
		return next, next
	}
	gate := NewReadGate(max(limit, 1), 8, 16, 8, time.Duration(cfg.ResponsesAdmissionWaitSeconds)*time.Second)
	gate.maxBodyBytes = cfg.MaxBodySize
	gate.baseBudget = limit
	gate.hostMiB = int64(capacity / uint64(unitMiB))
	gate.bufferBytes = cfg.RequestBodyMemoryBudgetBytes
	gate.buffer = buffer
	gate.enabled.Store(limit > 0)
	if runtime.GOOS == "linux" {
		var retiring func() uint64
		if sysutil.SmallLinuxHost(runtime.GOOS, capacity) && os.Getenv(service.SkipStartupSlotCleanupEnv) == "1" {
			// 640 MiB Go soft target plus 128 MiB of transient and non-heap headroom.
			retiring = sysutil.RetiringMemoryReserve(768 << 20)
		}
		gate.available, gate.retiring = hostHeadroom(retiring)
		gate.releasePages = debug.FreeOSMemory
	}
	if svc != nil {
		svc.BindResponsesBudget(gate)
	}
	if gate.enabled.Load() {
		effective, _ := gate.regular.slots.snapshot()
		slog.Info("HTTP Responses memory admission enabled", "budget_mib", effective, "small_request_mib", 8, "max_wait_seconds", cfg.ResponsesAdmissionWaitSeconds)
	}
	return func(c *gin.Context) {
		if !isResponsesPost(c) {
			c.Next()
			return
		}
		if svc != nil {
			svc.RefreshResponsesBudgetIfDue()
		}
		if !gate.enabled.Load() {
			defer gate.observe(c, service.CurrentGatewayClock(c), readCost(c.Request.ContentLength))
			c.Next()
			return
		}
		gate.Before(c)
	}, gate.Settle
}

// The process GC target does not account for a retiring worker or other
// services. Cache one host reading for a short burst. No polling goroutine.
func hostHeadroom(retiring func() uint64) (func() uint64, func() uint64) {
	type reading struct {
		available, reserve uint64
		expires            time.Time
	}
	cgroupFree := sysutil.CgroupHeadroom()
	read := func() *reading {
		var reserve uint64
		if retiring != nil {
			reserve = retiring()
		}
		available := cgroupFree()
		if vm, err := mem.VirtualMemory(); err == nil && vm != nil && vm.Total != 0 {
			available = min(available, vm.Available)
		}
		return &reading{available: available, reserve: reserve, expires: time.Now().Add(admissionSampleInterval)}
	}
	var cached atomic.Pointer[reading]
	var refreshing atomic.Bool
	cached.Store(read())
	return func() uint64 {
		last := cached.Load()
		// A slow procfs read must never serialize unrelated requests.
		if time.Now().Before(last.expires) || !refreshing.CompareAndSwap(false, true) {
			return last.available
		}
		defer refreshing.Store(false)
		next := read()
		cached.Store(next)
		return next.available
	}, func() uint64 { return cached.Load().reserve }
}

type pendingLane struct {
	slots       *readCapacity
	maxPending  int
	maxPerOwner int
	mu          sync.Mutex
	pending     int
	owners      map[int64]int
}

func newPendingLane(capacity int64, waiting, perOwner int) *pendingLane {
	return &pendingLane{slots: &readCapacity{limit: capacity}, maxPending: waiting, maxPerOwner: perOwner, owners: make(map[int64]int)}
}

func (l *pendingLane) register(id int64, extra bool) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	limit := l.maxPending
	if extra {
		limit *= 2
	}
	if l.pending >= limit || l.owners[id] >= l.maxPerOwner {
		return false
	}
	l.pending++
	l.owners[id]++
	return true
}

func (l *pendingLane) unregister(id int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pending--
	l.owners[id]--
	if l.owners[id] == 0 {
		delete(l.owners, id)
	}
}

// One admission may wait for memory, then for lane capacity, then
// recheck memory. Carry a single registration across those transitions:
// a later short upload can occupy an extra position without displacing
// someone who already waited. No queue credit survives into body reads.
type admissionTicket struct {
	lane       *pendingLane
	owner      int64
	registered bool
}

func (t *admissionTicket) enter(g *ReadGate, c *gin.Context, cost int64) bool {
	if !t.registered {
		t.registered = t.lane.register(t.owner, g.canQueueUnread(c, t.lane, cost))
		if !t.registered {
			failBodyOverload(c, overloadQueue)
		}
	}
	return t.registered
}

func (t *admissionTicket) leave() {
	if t.registered {
		t.lane.unregister(t.owner)
		t.registered = false
	}
}

type readLease struct {
	lane *pendingLane
	cost int64

	// The preparation estimate and the full-lifetime lane lease are
	// independent. The estimate expires once the upstream body is ready.
	gate      *ReadGate
	preparing int64
	phaseDone bool
	small     bool
}

func (l *readLease) finishEstimate() {
	if l.preparing != 0 {
		l.gate.preparing.Add(-l.preparing)
		l.preparing = 0
	}
}

// Return a small portion of the working-set reservation after the request
// is serialized. Retain the rest for the full upstream, retry and drain lifetime.
// Calls on later retry attempts must not refund the same credits twice.
// A single body can exceed its lane capacity, so keep full-lane leases intact.
func (l *readLease) FinishBodyPreparation() {
	l.finishEstimate()
	if l.small || l.phaseDone || l.cost < 6 {
		return
	}
	limit, _ := l.lane.slots.snapshot()
	if l.cost >= limit {
		return
	}
	l.phaseDone = true
	n := l.cost / 6
	l.cost -= n
	l.lane.slots.Release(n)
}

func (l *readLease) release() {
	l.finishEstimate()
	if l.cost > 0 {
		if l.gate != nil && l.cost > 1 {
			l.gate.recentBody.Store(true)
		}
		l.lane.slots.Release(l.cost)
		l.cost = 0
	}
}

type ReadGate struct {
	enabled                                        atomic.Bool
	baseBudget, hostMiB, maxBodyBytes, bufferBytes int64
	traffic                                        admissionUsage
	retiring                                       func() uint64
	buffer                                         *hu.BodyMemoryBudget
	regular, small, probes                         *pendingLane
	deadline                                       time.Duration
	available                                      func() uint64
	preparing                                      atomic.Int64

	recentBody   atomic.Bool
	releasePages func()
	releaseMu    sync.Mutex
	lastRelease  time.Time
}

// NewReadGate counts MiB of work, not TCP connections. Small requests and
// bounded decompression probes do not sit behind a large request.
func NewReadGate(regularMiB, smallMiB int64, waiting, perOwner int, deadline time.Duration) *ReadGate {
	return &ReadGate{
		probes:   newPendingLane(2, waiting, perOwner),
		regular:  newPendingLane(regularMiB, waiting, perOwner),
		small:    newPendingLane(smallMiB*smallUnitsPerMiB, waiting, perOwner),
		deadline: deadline,
	}
}

// Round within the 8 MiB reserve in 128 KiB increments. Tiny subagent
// requests no longer consume the same weight as an entire 1 MiB upload.
func smallCost(n int64) int64 {
	if n <= 0 {
		return 1
	}
	return 1 + (n-1)/(unitMiB/smallUnitsPerMiB)
}

func readCost(bytes int64) int64 {
	if bytes <= 0 {
		return 1
	}
	return 1 + (bytes-1)/unitMiB
}

// Only short known-length jobs still waiting BEFORE the first read can
// borrow extra queue positions. Keep the same per-owner ceiling. Never
// extend the queue for buffered, compressed or unknown-length callers.
func (g *ReadGate) canQueueUnread(c *gin.Context, l *pendingLane, cost int64) bool {
	if l != g.regular || c.Request.ContentLength <= 0 || c.Request.Header.Get("Content-Encoding") != "" {
		return false
	}
	if _, begun := c.Get(leaseKey); begun {
		return false
	}
	limit, _ := l.slots.snapshot()
	return cost <= limit/8
}

func failBusy(c *gin.Context) {
	failBodyOverload(c, overloadBuffer)
}

func failBodyOverload(c *gin.Context, reason string) {
	if c.Request.Context().Err() != nil {
		c.AbortWithStatus(499)
		return
	}
	c.Set(bodyOverloadKey, reason)
	RejectRequestBodyMemoryOverload(c, hu.ErrRequestBodyMemoryBudget)
}

func (g *ReadGate) take(c *gin.Context, w *service.GatewayWaitClock, ticket *admissionTicket, cost int64, until time.Time) bool {
	lane := ticket.lane
	if lane.slots.TryAcquire(cost) {
		return true
	}
	if !ticket.enter(g, c, cost) {
		return false
	}
	finish := w.Track(service.WaitBody)
	ctx, cancel := context.WithDeadline(c.Request.Context(), until)
	defer cancel()
	err := lane.slots.Acquire(ctx, cost)
	finish()
	if err != nil {
		failBodyOverload(c, overloadTimeout)
		return false
	}
	return true
}

// Workers can see the same cached MemAvailable sample for a full burst.
// Charge preparations atomically so a burst cannot spend that sample once per
// request. Six times the decoded size covers the large Codex rewrite measured
// in the stress fixture. This is an estimate, not a limit on the JSON body.
// A nil lease is a non-reserving probe.
func (g *ReadGate) room(small bool, cost int64, lease *readLease) bool {
	if g.available == nil {
		return true
	}
	free := g.available() / uint64(unitMiB)
	if small {
		return free >= 96
	}
	// A sibling can still grow while accepting no new connections. Count
	// only its uncommitted growth, and never take the small reserve away.
	if g.retiring != nil {
		reserve := g.retiring() / uint64(unitMiB)
		free -= min(free, reserve)
	}
	// Uncompressed requests may be as large as gateway.max_body_size (256 MiB
	// by default). The 64 MiB ceiling only applies to *decoded* wire bodies.
	// Count all the bytes, even when the request exclusively owns its lane.
	add := cost
	for {
		busy := g.preparing.Load()
		if free < 128 || uint64(busy+add) > (free-128)/6 {
			return false
		}
		if lease == nil {
			return true
		}
		if g.preparing.CompareAndSwap(busy, busy+add) {
			lease.gate = g
			lease.preparing += add
			return true
		}
	}
}

// After a burst the Go heap can be idle yet still counted against the host.
// A quiet process may not allocate again to trigger its next GC, leaving all
// subsequent admissions waiting for the periodic sweep. Only help a real,
// stalled waiter after work has drained. Coalesce calls, never run GC on a
// request goroutine, and never keep forcing GC under external pressure.
func (g *ReadGate) reclaimIfIdle() {
	if g.releasePages == nil || !g.recentBody.Load() || g.preparing.Load() != 0 || !g.releaseMu.TryLock() {
		return
	}
	if time.Since(g.lastRelease) < 2*time.Second || !g.recentBody.Swap(false) {
		g.releaseMu.Unlock()
		return
	}
	g.lastRelease = time.Now()
	go func() {
		defer g.releaseMu.Unlock()
		g.releasePages()
	}()
}

func (g *ReadGate) waitForRoom(c *gin.Context, w *service.GatewayWaitClock, ticket *admissionTicket, small bool, cost int64, until time.Time, lease *readLease) bool {
	if g.room(small, cost, lease) {
		return true
	}
	if !ticket.enter(g, c, cost) {
		return false
	}
	ctx, cancel := context.WithDeadline(c.Request.Context(), until)
	defer cancel()
	finish := w.Track(service.WaitBody)
	defer finish()
	tick := time.NewTicker(admissionSampleInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			failBodyOverload(c, overloadTimeout)
			return false
		case <-tick.C:
			if ctx.Err() == nil {
				if g.room(small, cost, lease) {
					return true
				}
				g.reclaimIfIdle()
			}
		}
	}
}

func (g *ReadGate) probe(c *gin.Context, w *service.GatewayWaitClock, owner int64, until time.Time) (bool, bool) {
	ticket := admissionTicket{lane: g.probes, owner: owner}
	defer ticket.leave()
	if !g.take(c, w, &ticket, 1, until) {
		return false, false
	}
	defer g.probes.slots.Release(1)
	r := c.Request
	if r.Context().Err() != nil {
		failBusy(c)
		return false, false
	}
	if !g.waitForRoom(c, w, &ticket, true, 1, until, nil) {
		return false, false
	}
	ticket.leave()
	r.Body = http.MaxBytesReader(c.Writer, r.Body, r.ContentLength)
	tiny, e := hu.TrySmallEncodedBody(r)
	if e != nil {
		if !RejectRequestBodyReadError(c, "read_gate", e) {
			AbortWithRequestBodyReadFailure(c, "read_gate", e)
		}
		return false, false
	}
	return tiny, true
}

type growingRead struct {
	io.ReadCloser
	lease *readLease
	seen  int64
}

// No queueing after a partial read. The separate shared body budget has
// already charged this chunk before Read is called. If there is no spare
// capacity, use the original overload path, never invent a new size limit.
func (r *growingRead) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	r.seen += int64(n)
	if err != nil && err != io.EOF {
		return n, err
	}
	need := readCost(r.seen)
	if extra := need - r.lease.cost; extra > 0 {
		if !r.lease.lane.slots.tryGrow(r.lease.cost, extra) {
			return n, hu.ErrRequestBodyMemoryBudget
		}
		if g := r.lease.gate; g != nil && !g.room(false, extra, r.lease) {
			r.lease.lane.slots.Release(extra)
			return n, hu.ErrRequestBodyMemoryBudget
		}
		r.lease.cost = need
	}
	return n, err
}

// Before runs only on authenticated Responses POST handlers
// before any group/model/field checks that can read the request body.
func (g *ReadGate) Before(c *gin.Context) {
	r := c.Request
	if r.Method != http.MethodPost || r.Body == nil || r.Body == http.NoBody {
		c.Next()
		return
	}
	// Authentication and its error envelope remain owned by the existing
	// auth chain. Missing subjects share the zero-owner queue allowance.
	owner, _ := GetAuthSubjectFromContext(c)
	w := service.BeginGatewayClock(c)
	encoding := strings.TrimSpace(r.Header.Get("Content-Encoding"))
	compressed := encoding != "" && !strings.EqualFold(encoding, "identity")
	untrustedSize := compressed || r.ContentLength <= 0
	cost := readCost(r.ContentLength)
	// Compressed requests have the existing 64MiB decoded ceiling.
	// Charge unknown-length identity requests in increments instead of
	// serializing their entire lifetime, without imposing a new wire limit.
	if compressed {
		cost = max(cost, 64)
	} else if untrustedSize {
		cost = 8
	}
	small := !untrustedSize && cost <= 1
	lane := g.regular
	if small {
		lane = g.small
		cost = smallCost(r.ContentLength)
	}
	ctx := r.Context()
	if ctx.Err() != nil {
		c.AbortWithStatus(499)
		return
	}
	if g.maxBodyBytes > 0 && r.ContentLength > g.maxBodyBytes {
		AbortWithRequestBodyReadFailure(c, "read_gate", &http.MaxBytesError{Limit: g.maxBodyBytes})
		return
	}
	defer g.observe(c, w, readCost(r.ContentLength))
	until := time.Now().Add(g.deadline)
	// A small wire size alone never allows entry as a small request.
	// Verify the full bounded decoded payload first. The probe itself is capped.

	claimed := g.room(small, cost, nil) && lane.slots.TryAcquire(cost)
	if !claimed && compressed && r.ContentLength > 0 && r.ContentLength <= hu.TinyWireLimit {
		tiny, ok := g.probe(c, w, owner.UserID, until)
		if !ok {
			return
		}
		if tiny {
			lane = g.small
			small = true
			cost = smallCost(r.ContentLength)
			claimed = lane.slots.TryAcquire(cost)
		}
	}
	// Reserve the small lane for subagents, but let bursts of small
	// requests borrow idle regular credits. Use normal MiB accounting and
	// headroom for borrowed slots, without jumping existing regular waiters.
	if !claimed && small && g.room(false, 1, nil) && g.regular.slots.TryAcquire(1) {
		claimed = true
		lane = g.regular
		cost = 1
		small = false
	}
	// A large body which cannot fit in physical memory should not prevent
	// smaller regular requests from using the entire lane while it waits.
	ticket := admissionTicket{lane: lane, owner: owner.UserID}
	defer ticket.leave()
	if !claimed && !g.waitForRoom(c, w, &ticket, small, cost, until, nil) {
		return
	}
	if !claimed && !g.take(c, w, &ticket, cost, until) {
		return
	}
	lease := &readLease{lane: lane, cost: cost, small: small}
	defer lease.release()
	if !g.waitForRoom(c, w, &ticket, small, cost, until, lease) {
		return
	}
	if ctx.Err() != nil {
		failBusy(c)
		return
	}
	ticket.leave()
	if !untrustedSize {
		hu.AllowAdmittedBodyBuffer(r)
	} else if r.ContentLength <= 0 {
		r.Body = &growingRead{ReadCloser: r.Body, lease: lease}
	}
	c.Set(leaseKey, lease)
	c.Next()
}

// Run just after the first preread. Never wait while holding a partial body.
func (g *ReadGate) Settle(c *gin.Context) {
	raw, ok := c.Get(leaseKey)
	if !ok {
		c.Next()
		return
	}
	l := raw.(*readLease)
	if body, ok := c.Request.Body.(*hu.PrereadBody); ok {
		actual := readCost(int64(len(body.Bytes())))
		if l.small {
			actual = smallCost(int64(len(body.Bytes())))
		}
		if actual > l.cost {
			failBusy(c)
			return
		}
		if refund := l.cost - actual; refund > 0 {
			if l.preparing > actual {
				l.gate.preparing.Add(actual - l.preparing)
				l.preparing = actual
			}
			l.cost = actual
			l.lane.slots.Release(refund)
		}
		if !g.prepareStructured(c, l, body.Bytes()) {
			return
		}
	}
	c.Next()
}
