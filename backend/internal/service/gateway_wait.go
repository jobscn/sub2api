package service

import (
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

const (
	waitClockKey          = "gateway.wait_clock"
	ResponsesBodyLeaseKey = "gateway.responses_body_lease"
)

// CompleteBodyPreparation allows the authenticated read middleware to release
// transient capacity without coupling the service to its implementation.
func CompleteBodyPreparation(c *gin.Context) {
	if c == nil {
		return
	}
	v, ok := c.Get(ResponsesBodyLeaseKey)
	if !ok {
		return
	}
	if lease, ok := v.(interface{ FinishBodyPreparation() }); ok {
		lease.FinishBodyPreparation()
	}
}

type GatewayWaitKind uint8

const (
	WaitBody GatewayWaitKind = iota
	WaitUser
	WaitAccount
)

type GatewayTimes struct {
	Body    time.Duration
	User    time.Duration
	Account time.Duration
	First   time.Duration
}

func (t GatewayTimes) Waiting() time.Duration { return t.Body + t.User + t.Account }

type GatewayWaitClock struct {
	mu    sync.Mutex
	start time.Time
	times GatewayTimes
}

// BeginGatewayClock starts once, before authentication and request buffering.
func BeginGatewayClock(c *gin.Context) *GatewayWaitClock {
	if w := CurrentGatewayClock(c); w != nil {
		return w
	}
	w := &GatewayWaitClock{start: time.Now()}
	c.Set(waitClockKey, w)
	return w
}

func CurrentGatewayClock(c *gin.Context) *GatewayWaitClock {
	if c == nil {
		return nil
	}
	x, _ := c.Get(waitClockKey)
	w, _ := x.(*GatewayWaitClock)
	return w
}

// Only call after a failed non-blocking attempt. Never count immediate successes,
// parsing, upstream work or SSE heartbeats as separate waits.
func (w *GatewayWaitClock) Track(k GatewayWaitKind) func() {
	if w == nil {
		return func() {}
	}
	since := time.Now()
	var once sync.Once
	return func() {
		once.Do(func() {
			delta := time.Since(since)
			w.mu.Lock()
			defer w.mu.Unlock()
			if w.times.First != 0 {
				return
			}
			switch k {
			case WaitBody:
				w.times.Body += delta
			case WaitUser:
				w.times.User += delta
			case WaitAccount:
				w.times.Account += delta
			default:
				return
			}
		})
	}
}

func (w *GatewayWaitClock) MarkFirst() {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.times.First == 0 {
		w.times.First = time.Since(w.start)
	}
}

func (w *GatewayWaitClock) Snapshot() GatewayTimes {
	if w == nil {
		return GatewayTimes{}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.times
}

// UsageTimes returns a value snapshot before handing usage to a background task.
// Prefer the precise streaming marker. For other Responses transports, anchor
// their existing first-output measurement to the beginning of this attempt.
func (w *GatewayWaitClock) UsageTimes(attempt time.Time, firstMs *int) GatewayTimes {
	if w == nil {
		return GatewayTimes{}
	}
	t := w.Snapshot()
	if t.Waiting() <= 0 {
		return GatewayTimes{}
	}
	if t.First == 0 && firstMs != nil && *firstMs >= 0 && !attempt.Before(w.start) {
		t.First = attempt.Sub(w.start) + time.Duration(*firstMs)*time.Millisecond
	}
	return t
}

// Preserve the upstream and scheduler TTFT. Only queued rows need additional
// timing fields. A positive sub-millisecond wait rounds up to one millisecond.
func (t GatewayTimes) applyTo(l *UsageLog) {
	if waited := t.Waiting(); waited > 0 {
		ms := max(1, int(waited.Milliseconds()))
		l.SystemWaitMs = &ms
		if t.First > 0 {
			first := max(ms, int(t.First.Milliseconds()))
			l.GatewayFirstTokenMs = &first
		}
	}
}
