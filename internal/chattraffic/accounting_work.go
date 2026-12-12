package chattraffic

import (
	"context"
	"time"
)

// Bound abandoned storage operations as well as active ones. go-redis socket
// reads may outlive context cancellation; never create an unbounded worker queue
// or let that delay a cancelled relay caller. No slot is held over a socket write.
const accountingConcurrency = 64

type reservationResult struct {
	value     budget
	ticket    string
	requested time.Time
	err       error
}

func (meter *Meter) reserve(ctx context.Context, owner string, bytes int) (budget, string, error) {
	reservation := meter.reserveRequest(ctx, budgetRequest{owner: owner, bytes: bytes})
	return reservation.value, reservation.ticket, reservation.err
}

func (meter *Meter) reserveRequest(ctx context.Context, request budgetRequest) reservationResult {
	if err := meter.reservations.lock(ctx); err != nil {
		return reservationResult{err: err}
	}
	result := make(chan reservationResult)
	go func() {
		defer meter.reservations.unlock()
		reservation := meter.reserveBudget(ctx, request)
		select {
		case result <- reservation:
		case <-ctx.Done():
			if reservation.err == nil {
				// A confirmed, unattempted ticket can be refunded. An ambiguous
				// take remains pending for conservative, idempotent recovery.
				// Failed refunds follow that same durable recovery path.
				_ = finishReservation(meter.redis, reservation.value, reservation.ticket, false)
			}
		}
	}()
	select {
	case value := <-result:
		return value
	case <-ctx.Done():
		return reservationResult{err: ctx.Err()}
	}
}

func (meter *Meter) complete(ctx context.Context, value budget, ticket string, success bool) error {
	return meter.awaitCompletion(ctx, func() error {
		return finishReservation(meter.redis, value, ticket, success)
	})
}

func (meter *Meter) awaitCompletion(ctx context.Context, finish func() error) error {
	// Start cleanup even if the relay was just cancelled, provided capacity is
	// available. If saturated, the durable pending ticket remains recoverable.
	if !meter.completions.tryLock() {
		if err := meter.completions.lock(ctx); err != nil {
			return err
		}
	}
	result := make(chan error, 1)
	go func() {
		defer meter.completions.unlock()
		result <- finish()
	}()
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Writers have stopped before shutdown, but a cancelled caller may have left
// a confirmed refund or completion running. Give it the settlement grace
// before sealing grants. No accounting slot is held across a socket write.
func (meter *Meter) waitForStorage(ctx context.Context) error {
	if len(meter.reservations)+len(meter.completions) == 0 {
		return nil
	}
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for len(meter.reservations)+len(meter.completions) > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
	return nil
}
