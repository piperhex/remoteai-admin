package chattraffic

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

// Published grants are immutable. Redis, not the process-local coordinator,
// atomically arbitrates tickets against the durable SQL credit and quota epoch.
type budgetGrant struct {
	value budget
	epoch string
}

type accountBudget struct {
	current atomic.Pointer[budgetGrant]
	renew   contextGate
	// Only the renewal owner can install or promote a single standby grant.
	preparedFor *budgetGrant
	standby     *budgetGrant
}

// Bound retries under rapid exhaustion/fencing; callers can retry ErrState.
const reservationAttempts = 3

type contextGate chan struct{}

func (gate contextGate) lock(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case gate <- struct{}{}:
		if err := ctx.Err(); err != nil {
			gate.unlock()
			return err
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (gate contextGate) tryLock() bool {
	select {
	case gate <- struct{}{}:
		return true
	default:
		return false
	}
}

func (gate contextGate) unlock() { <-gate }

func (meter *Meter) reserveBudget(ctx context.Context, request budgetRequest) reservationResult {
	entry, _ := meter.accounts.LoadOrStore(request.owner, &accountBudget{renew: make(contextGate, 1)})
	account := entry.(*accountBudget)
	ticket := "ticket:" + uuid.NewString()
	for attempt := range reservationAttempts {
		if err := ctx.Err(); err != nil {
			return reservationResult{err: err}
		}
		grant := account.current.Load()
		if grant != nil {
			var requested time.Time
			if request.media {
				requested = time.Now()
			}
			ok, err := meter.take(ctx, grant, request.bytes, ticket)
			if err != nil || ok {
				return reservationResult{value: grant.value, ticket: ticket, requested: requested, err: err}
			}
		}
		if attempt == reservationAttempts-1 {
			return reservationResult{err: ErrState}
		}
		if err := meter.renewBudget(ctx, account, grant, request); err != nil {
			return reservationResult{err: err}
		}
	}
	return reservationResult{err: ErrState}
}

type budgetRequest struct {
	owner string
	bytes int
	media bool
}

func (meter *Meter) renewBudget(ctx context.Context, account *accountBudget,
	previous *budgetGrant, request budgetRequest) error {
	if err := account.renew.lock(ctx); err != nil {
		return err
	}
	if account.current.Load() != previous {
		account.renew.unlock()
		return nil // Another caller already replaced the exhausted or fenced grant.
	}
	if account.standby != nil {
		return meter.promoteMediaBudget(ctx, account, previous)
	}
	defer account.renew.unlock()
	if previous != nil {
		// Redis sealing is atomic with take: a racing take is either rejected or
		// included in pending. Settlement never releases an in-flight ticket.
		if err := meter.retire(ctx, previous.value); err != nil {
			return err
		}
		account.current.Store(nil)
	}
	value, epoch, err := meter.openBudget(ctx, request)
	if err == nil {
		account.current.Store(&budgetGrant{value, epoch})
	}
	return err
}
