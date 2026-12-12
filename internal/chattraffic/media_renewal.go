package chattraffic

import (
	"context"
	"time"
)

const maxBackgroundRenewals = accountingConcurrency / 8

// Keep the current and speculative grants together within the original
// 256 KiB envelope, even on loss of Redis state during a process crash.
const mediaGrantBytes = budgetBytes / 2
const mediaLowWatermark = mediaGrantBytes * 3 / 4

// Extra work must fit inside the existing storage cap. A busy meter falls back
// to normal synchronous renewal, leaving room for non-media reservations.
func (meter *Meter) startBackgroundRenewal() bool {
	if !meter.background.tryLock() {
		return false
	}
	if !meter.reservations.tryLock() {
		meter.background.unlock()
		return false
	}
	return true
}

func (meter *Meter) finishBackgroundRenewal() {
	meter.reservations.unlock()
	meter.background.unlock()
}

func (meter *Meter) prepareMediaBudget(value budget, remaining int64) {
	if remaining > mediaLowWatermark || value.Bytes != mediaGrantBytes || !time.Now().Before(value.ExpiresAt) {
		return
	}
	entry, ok := meter.accounts.Load(value.UserID)
	if !ok {
		return
	}
	account := entry.(*accountBudget)
	if !account.renew.tryLock() {
		return
	}
	current := account.current.Load()
	if current == nil || current.value.ID != value.ID || current == account.preparedFor ||
		!meter.startBackgroundRenewal() {
		account.renew.unlock()
		return
	}
	account.preparedFor = current
	go func() {
		defer account.renew.unlock()
		defer meter.finishBackgroundRenewal()
		ctx, cancel := context.WithTimeout(context.Background(), mediaAccountingTimeout)
		defer cancel()
		// Leave partial last grants to on-demand allocation. SQL includes all
		// outstanding chat, media and bulk reservations under the user lock.
		request := budgetRequest{owner: value.UserID, bytes: int(mediaGrantBytes), media: true}
		next, epoch, err := meter.openBudget(ctx, request)
		if err == nil {
			account.standby = &budgetGrant{next, epoch}
		}
	}()
}

// Called with renew held. Publication only makes a grant eligible for Redis
// take, which still checks process identity, quota epoch and expiry. The old
// grant remains durably reserved until settlement (or maintenance recovery).
func (meter *Meter) promoteMediaBudget(ctx context.Context, account *accountBudget, old *budgetGrant) error {
	account.current.Store(account.standby)
	account.standby = nil
	if !meter.startBackgroundRenewal() {
		defer account.renew.unlock()
		return meter.retire(ctx, old.value)
	}
	go func() {
		defer account.renew.unlock()
		defer meter.finishBackgroundRenewal()
		timeout, cancel := context.WithTimeout(context.Background(), mediaAccountingTimeout)
		defer cancel()
		// No retry can refund a pending ticket. Flush recovers failed retirements.
		_ = meter.retire(timeout, old.value)
	}()
	return nil
}
