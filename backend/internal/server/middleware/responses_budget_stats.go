package middleware

import (
	"sync"
	"time"

	hu "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

const (
	overloadQueue   = "queue_full"
	overloadTimeout = "timeout"
	overloadBuffer  = "buffer"
	bodyOverloadKey = "gateway.request_body_overload"
	budgetMinutes   = 10
)

type budgetMinute struct {
	queueFull, timedOut                 int64
	minute                              int64
	requests, queued, rejected, maxWait int64
	low                                 int64
	hasSample                           bool
	weights                             [258]int64 // MiB, last bucket includes everything over 256
}

type admissionUsage struct {
	mu      sync.Mutex
	buckets [budgetMinutes]budgetMinute
}

func (g *ReadGate) SetResponsesBudget(opts service.ResponsesBudgetOptions) {
	weight, buffer := opts.BudgetMiB, opts.BufferMiB*unitMiB
	if weight == 0 {
		weight = g.baseBudget
	}
	if buffer == 0 {
		buffer = g.bufferBytes
	}
	g.buffer.SetLimit(buffer)
	if weight > 0 {
		g.regular.slots.resize(weight)
	}
	g.enabled.Store(weight > 0)
}

func (g *ReadGate) freeMiB() *int64 {
	if g.available == nil {
		return nil
	}
	n := g.available()
	if n == ^uint64(0) {
		return nil
	}
	m := int64(n / uint64(unitMiB))
	return &m
}

func (g *ReadGate) observe(c *gin.Context, w *service.GatewayWaitClock, cost int64) {
	if body, ok := c.Request.Body.(*hu.PrereadBody); ok {
		cost = readCost(int64(len(body.Bytes())))
	}
	waited := w.Snapshot().Body
	g.traffic.record(time.Now().Unix()/60, cost, waited, c.GetString(bodyOverloadKey), g.freeMiB())
}

func (u *admissionUsage) record(minute, weight int64, waited time.Duration, reason string, free *int64) {
	u.mu.Lock()
	defer u.mu.Unlock()
	v := &u.buckets[minute%budgetMinutes]
	if v.minute != minute {
		*v = budgetMinute{minute: minute}
	}
	v.requests++
	v.weights[min(max(weight, 1), 257)]++
	if waited > 0 {
		v.queued++
		v.maxWait = max(v.maxWait, max(1, waited.Milliseconds()))
	}
	if reason != "" {
		v.rejected++
		switch reason {
		case overloadQueue:
			v.queueFull++
		case overloadTimeout:
			v.timedOut++
		}
	}
	if free != nil && (!v.hasSample || *free < v.low) {
		v.low = *free
		v.hasSample = true
	}
}

func (u *admissionUsage) fill(minute int64, r *service.ResponsesBudgetStats) {
	u.mu.Lock()
	defer u.mu.Unlock()
	var hist [258]int64
	for i := range u.buckets {
		v := &u.buckets[i]
		if v.minute > minute || v.minute <= minute-budgetMinutes || v.requests == 0 {
			continue
		}
		r.Requests += v.requests
		r.Queued += v.queued
		r.Rejected += v.rejected
		r.QueueFull += v.queueFull
		r.TimedOut += v.timedOut
		r.MaxWaitMs = max(r.MaxWaitMs, v.maxWait)
		if v.hasSample && (r.LowMiB == nil || v.low < *r.LowMiB) {
			low := v.low
			r.LowMiB = &low
		}
		for j, n := range v.weights {
			hist[j] += n
		}
	}
	if r.Requests > 0 {
		need := (95*r.Requests + 99) / 100
		for j, n := range hist {
			need -= n
			if need <= 0 {
				r.P95WeightMiB = int64(j)
				break
			}
		}
	}
}

func (g *ReadGate) ResponsesBudgetStats() service.ResponsesBudgetStats {
	r := service.ResponsesBudgetStats{DefaultMiB: g.baseBudget, CapacityMiB: g.hostMiB, AvailableMiB: g.freeMiB(), DefaultBufferBytes: g.bufferBytes, WindowMinutes: budgetMinutes, WaitSeconds: int64(g.deadline / time.Second)}
	if g.retiring != nil {
		r.RetiringReserveMiB = int64(g.retiring() / uint64(unitMiB))
	}
	r.EffectiveMiB, r.UsedMiB = g.regular.slots.snapshot()
	small, smallUsed := g.small.slots.snapshot()
	r.SmallReserveMiB = small / smallUnitsPerMiB
	r.SmallUsedMiB = float64(smallUsed) / float64(smallUnitsPerMiB)
	if !g.enabled.Load() {
		r.EffectiveMiB = 0
		r.SmallReserveMiB = 0
	}
	r.BufferLimitBytes, r.BufferUsedBytes = g.buffer.Usage()
	for _, lane := range []*pendingLane{g.regular, g.small, g.probes} {
		lane.mu.Lock()
		r.Pending += lane.pending
		lane.mu.Unlock()
	}
	g.traffic.fill(time.Now().Unix()/60, &r)
	recommendBudget(&r)
	return r
}

// Advisory only. One-sixteenth of effective RAM (rounded up in 16 MiB
// steps) reproduces the measured 128 MiB tier on a nominal 2 GiB system.
// Do not propose spending memory already in use or increasing in a recent
// pressure window. P95 is descriptive: one huge upload must not raise limits.
func recommendBudget(r *service.ResponsesBudgetStats) {
	if r.AvailableMiB == nil || r.CapacityMiB <= 0 {
		r.Recommendation = "unknown"
		return
	}
	tier := min(int64(4096), ((r.CapacityMiB+255)/256)*16)
	allowance := max(int64(0), *r.AvailableMiB-128-r.RetiringReserveMiB) / 6
	r.Recommendation = "capacity"
	if allowance < tier {
		r.Recommendation = "available"
	}
	n := min(tier, allowance)
	if r.LowMiB != nil && *r.LowMiB < 128 {
		r.Recommendation = "pressure"
		n = min(n, tier*3/4)
		if r.EffectiveMiB > 0 {
			n = min(n, r.EffectiveMiB)
		}
	} else if r.Queued > 0 && n > r.EffectiveMiB && r.EffectiveMiB > 0 && r.Rejected == 0 {
		r.Recommendation = "queue"
	}
	if r.BufferLimitBytes > 0 && r.BufferLimitBytes/unitMiB < n {
		n = r.BufferLimitBytes / unitMiB
		r.Recommendation = "buffer"
	}
	n = n / 8 * 8
	if n < 8 {
		r.Recommendation = "low"
		return
	}
	r.RecommendedMiB = n
}
