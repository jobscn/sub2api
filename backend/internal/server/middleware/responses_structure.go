package middleware

import (
	"bytes"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// The ordinary body multiplier covers a few long values (e.g. screenshots).
// Many short JSON objects cost more when materialized into maps, slices and
// interface values. Estimate their temporary weight without copying the body.
// The values are weights used with the same sixfold working-set estimate as
// admission, not byte-accurate allocator sizes.
func preparationWeight(body []byte) int64 {
	base := readCost(int64(len(body)))
	if len(body) < 16<<10 {
		return base
	}
	// Fast negative on ordinary sparse payloads. This upper bound may count
	// characters from strings, so it is never used for a positive decision.
	const object, array, element int64 = 192, 64, 24
	maximum := int64(bytes.Count(body, []byte{'{'}))*object + int64(bytes.Count(body, []byte{'['}))*array + int64(bytes.Count(body, []byte{','}))*element
	if maximum <= base*unitMiB {
		return base
	}
	var weight int64
	quoted := false
	for i := 0; i < len(body); i++ {
		b := body[i]
		if quoted {
			switch b {
			case '\\':
				i++
			case '"':
				quoted = false
			}
			continue
		}
		switch b {
		case '"':
			quoted = true
		case '{':
			weight += object
		case '[':
			weight += array
		case ',':
			weight += element
		}
	}
	if quoted {
		return base
	}
	return max(base, readCost(weight))
}

// Only complete, already budgeted bodies can wait here, before model
// decoding or any user/account slot. Release the original preparation
// estimate first. Competing dense bodies must never all hold partial
// preparation credits while waiting for one another. Retain the ingress
// weight throughout so buffered data stays bounded.
func (g *ReadGate) prepareStructured(c *gin.Context, l *readLease, body []byte) bool {
	if g.available == nil {
		return true
	}
	n := preparationWeight(body)
	if n <= readCost(int64(len(body))) {
		return true
	}
	l.finishEstimate()
	w := service.CurrentGatewayClock(c)
	remaining := max(time.Duration(0), g.deadline-w.Snapshot().Body)
	owner, _ := GetAuthSubjectFromContext(c)
	ticket := admissionTicket{lane: l.lane, owner: owner.UserID}
	defer ticket.leave()
	if !g.waitForRoom(c, w, &ticket, false, n, time.Now().Add(remaining), l) {
		return false
	}
	if c.Request.Context().Err() != nil {
		failBusy(c)
		return false
	}
	return true
}
