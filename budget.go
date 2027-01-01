package main

import (
	"math"
	"sync"
)

// BudgetSnapshot is a point-in-time view of a run's spending and reservations.
type BudgetSnapshot struct {
	Limit        float64 `json:"limit"`
	SessionLimit float64 `json:"session_limit"`
	Spent        float64 `json:"spent"`
	Reserved     float64 `json:"reserved"`
	Unknown      int     `json:"unknown"`
	Tainted      bool    `json:"tainted"`
}

// Exhausted reports whether no further budget can be spent for a run.
func (s BudgetSnapshot) Exhausted() bool {
	if s.Tainted {
		return true
	}
	return s.Limit > 0 && s.Spent >= s.Limit
}

// Reservation is an active hold on a portion of a run's Budget.
type Reservation struct {
	ID     uint64
	Limit  float64
	active bool
}

// Budget tracks per-run spend, active session reservations, and unknown-usage tainting safely
// across concurrent goroutines.
type Budget struct {
	mu                sync.Mutex
	limit             float64
	sessionLimit      float64
	spent             float64
	reserved          float64
	unknown           int
	tainted           bool
	nextReservationID uint64
}

// NewBudget constructs a Budget with an optional run limit (0 = unlimited) and default session cap.
func NewBudget(limit, sessionLimit float64) *Budget {
	if limit < 0 || math.IsNaN(limit) || math.IsInf(limit, 0) {
		limit = 0
	}
	if sessionLimit < 0 || math.IsNaN(sessionLimit) || math.IsInf(sessionLimit, 0) {
		sessionLimit = 0
	}
	return &Budget{limit: limit, sessionLimit: sessionLimit}
}

// Seed restores previously recorded spend and unknown-usage counts (e.g. on resume).
func (b *Budget) Seed(spent float64, unknown int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if spent > 0 && !math.IsNaN(spent) && !math.IsInf(spent, 0) {
		b.spent = spent
	}
	if unknown > 0 {
		b.unknown = unknown
		b.tainted = true
	}
}

// Reserve holds up to sessionCap (defaulting to the budget's sessionLimit if <= 0) from the
// remaining run budget. It fails if the budget is tainted or exhausted.
func (b *Budget) Reserve(sessionCap float64) (*Reservation, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.tainted {
		return nil, false
	}
	if sessionCap <= 0 {
		sessionCap = b.sessionLimit
	}
	effective := sessionCap
	if b.limit > 0 {
		remaining := b.limit - b.spent - b.reserved
		if remaining <= 0 {
			return nil, false
		}
		if effective <= 0 || effective > remaining {
			effective = remaining
		}
	}
	b.nextReservationID++
	b.reserved += effective
	return &Reservation{ID: b.nextReservationID, Limit: effective, active: true}, true
}

// Commit releases res, adds actual cost (when known), and taints the budget if usage was unknown.
// Double-commit or nil reservations are ignored.
func (b *Budget) Commit(res *Reservation, actual float64, known bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if res == nil || !res.active {
		return
	}
	res.active = false
	b.reserved -= res.Limit
	if b.reserved < 1e-12 {
		b.reserved = 0
	}
	if !known {
		b.unknown++
		b.tainted = true
		return
	}
	if actual > 0 && !math.IsNaN(actual) && !math.IsInf(actual, 0) {
		b.spent += actual
	}
}

// Spend records direct or out-of-graph spending without a prior reservation.
func (b *Budget) Spend(actual float64, known bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !known {
		b.unknown++
		b.tainted = true
		return
	}
	if actual > 0 && !math.IsNaN(actual) && !math.IsInf(actual, 0) {
		b.spent += actual
	}
}

// Tainted reports whether any unknown usage has been recorded.
func (b *Budget) Tainted() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.tainted
}

// Snapshot returns a consistent copy of the budget counters.
func (b *Budget) Snapshot() BudgetSnapshot {
	b.mu.Lock()
	defer b.mu.Unlock()
	return BudgetSnapshot{
		Limit:        b.limit,
		SessionLimit: b.sessionLimit,
		Spent:        b.spent,
		Reserved:     b.reserved,
		Unknown:      b.unknown,
		Tainted:      b.tainted,
	}
}
