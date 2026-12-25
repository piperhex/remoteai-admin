package accounts

import (
	"math"

	"gorm.io/gorm"
)

type storedQuotaDecline struct {
	AccountID    string
	QuotaWindow  quotaWindow
	Phase        quotaDecline `gorm:"embedded"`
	WindowAbsent bool         `gorm:"->"`
}

func readCurrentDeclines(tx *gorm.DB, owner, account string, now int64) ([]storedQuotaDecline, error) {
	// EndTs advances for both windows, even when only one was reported. For an
	// unknown latest value without a recent baseline, check that this window
	// actually appeared on any device. Conflicting readings still count.
	cutoff := now - quotaObservationRetentionSeconds
	query := tx.Table("official_quota_v2_declines AS d").Where("d.owner_id=? AND d.is_current", owner).
		Select(`d.*, CASE WHEN d.remaining IS NOT NULL OR (d.start_remaining IS NOT NULL AND d.start_ts>=?)
			THEN false ELSE NOT EXISTS (
				SELECT 1 FROM official_quota_v2_observations o
				WHERE o.owner_id=d.owner_id AND o.account_id=d.account_id AND o.ts>=?
				AND CASE d.quota_window WHEN 'primary' THEN o.primary_remaining
					ELSE o.secondary_remaining END IS NOT NULL
			) END AS window_absent`, cutoff, cutoff)
	if account != "" {
		query = query.Where("d.account_id=?", account)
	}
	var rows []storedQuotaDecline
	if err := query.Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, checkStoredWindowSwitches(tx, owner, rows, cutoff)
}

func groupQuotaDeclines(phases []storedQuotaDecline) map[string][]storedQuotaDecline {
	result := make(map[string][]storedQuotaDecline)
	for _, phase := range phases {
		if phase.WindowAbsent {
			continue
		}
		result[phase.AccountID] = append(result[phase.AccountID], phase)
	}
	return result
}

func updateQuotaDeclines(tx *gorm.DB, options reportAccountOptions, phases []storedQuotaDecline,
	changes usageChanges) error {
	cutoff := options.quotaCutoff()
	expired := false
	for _, phase := range phases {
		if phase.WindowAbsent || phase.Phase.EndTs < cutoff || phase.Phase.StartTs < options.Now-usageRetentionSeconds {
			expired = true
			break
		}
	}
	if len(changes.quotas) > 0 || expired {
		start := quotaReadStart(phases, changes.quotas, cutoff)
		return rebuildQuotaDeclines(tx, options, phases, start)
	}
	// Minute-only reports adjust absolute replacements, including late completions and other devices.
	// Idempotent retries never revisit quota history or historical minute samples.
	for _, current := range phases {
		phase := current.Phase
		for _, change := range changes.minutes {
			phase.ConsumedUSD += minuteCostAfter(change.next, phase.StartTs) -
				minuteCostAfter(change.previous, phase.StartTs)
		}
		phase.ConsumedUSD = math.Max(0, phase.ConsumedUSD)
		if phase.ConsumedUSD == current.Phase.ConsumedUSD {
			continue
		}
		if err := storeQuotaDecline(tx, declineOptions{options.Owner, options.Account.AccountID,
			current.QuotaWindow}, phase); err != nil {
			return err
		}
	}
	return nil
}

func minuteCostAfter(minute usageMinute, start int64) float64 {
	var cost float64
	for _, sample := range minute.Samples {
		if minute.Ts+int64(sample[0]) > start {
			cost += sample[2]
		}
	}
	return cost
}

func quotaReadStart(phases []storedQuotaDecline, changes []quotaObservation, cutoff int64) int64 {
	if len(phases) == 0 {
		return cutoff
	}
	start, end := phases[0].Phase.StartTs, phases[0].Phase.EndTs
	for _, phase := range phases {
		if phase.Phase.StartRemaining == nil {
			// Conflicting observations can preserve an observed window without a usable
			// baseline. Its evidence may precede StartTs, so a suffix alone is insufficient.
			return cutoff
		}
		start = min(start, phase.Phase.StartTs)
		end = max(end, phase.Phase.EndTs)
	}
	for _, point := range changes {
		if point.Ts <= end {
			// Correcting an old observation can erase a rebound or conflict at the baseline.
			// Only this exceptional path must reconsider older stages.
			return cutoff
		}
	}
	return max(start, cutoff)
}

// An ongoing decline may straddle the raw history boundary. Reuse only its
// summarized starting percentage, never old device observations. A rebound in
// the retained points still starts a new phase. Neither a different window
// nor a stored baseline is evidence that this window is still present.
func quotaHistoryWithBaseline(points []quotaObservation, window quotaWindow,
	phases []storedQuotaDecline, now int64) []quotaObservation {
	if !quotaWindowObserved(points, window) {
		return nil
	}
	cutoff := now - quotaObservationRetentionSeconds
	for _, current := range phases {
		p := current.Phase
		if current.WindowAbsent || current.QuotaWindow != window || p.StartRemaining == nil || p.StartTs >= cutoff ||
			p.EndTs < cutoff || p.StartTs < now-usageRetentionSeconds {
			continue
		}
		first := quotaObservation{Ts: p.StartTs}
		if window == primaryQuota {
			first.Primary = p.StartRemaining
		} else {
			first.Secondary = p.StartRemaining
		}
		return append([]quotaObservation{first}, points...)
	}
	return points
}

func rebuildQuotaDeclines(tx *gorm.DB, options reportAccountOptions, phases []storedQuotaDecline, start int64) error {
	owner, account := options.Owner, options.Account.AccountID
	history, err := readQuotaHistory(tx, owner, []string{account}, start)
	if err != nil {
		return err
	}
	points := history[account]
	if current := currentQuotaHistory(points); len(current) < len(points) {
		// Never prepend a summarized baseline from the previous set of limits.
		points, phases = current, nil
	}
	if err := tx.Exec(`UPDATE official_quota_v2_declines SET is_current=false
		WHERE owner_id=? AND account_id=? AND is_current`, owner, account).Error; err != nil {
		return err
	}
	for _, window := range []quotaWindow{primaryQuota, secondaryQuota} {
		phase := latestQuotaDecline(quotaHistoryWithBaseline(points, window, phases, options.Now), window)
		if phase == nil {
			continue
		}
		cost, err := readDeclineCost(tx, owner, account, phase.StartTs)
		if err != nil {
			return err
		}
		phase.ConsumedUSD = cost
		if err := storeQuotaDecline(tx, declineOptions{owner, account, window}, *phase); err != nil {
			return err
		}
	}
	return nil
}

func readDeclineCost(tx *gorm.DB, owner, account string, start int64) (float64, error) {
	var cost float64
	// Only the boundary minute needs JSON expansion; complete minutes use their stored totals.
	err := tx.Raw(`SELECT COALESCE(SUM(CASE WHEN minute_ts>? THEN cost_usd
		ELSE (SELECT COALESCE(SUM((v->>2)::double precision),0) FROM jsonb_array_elements(samples) v
		WHERE minute_ts+(v->>0)::bigint>?) END),0) FROM official_usage_v2_minutes
		WHERE owner_id=? AND account_id=? AND minute_ts>=?`,
		start, start, owner, account, start/usageMinuteSeconds*usageMinuteSeconds).Scan(&cost).Error
	return cost, err
}

type declineOptions struct {
	Owner   string
	Account string
	Window  quotaWindow
}

func storeQuotaDecline(tx *gorm.DB, options declineOptions, phase quotaDecline) error {
	return tx.Exec(`INSERT INTO official_quota_v2_declines(owner_id,account_id,quota_window,start_ts,end_ts,
		start_remaining,remaining,reset_at,decline_percent,consumed_usd) VALUES(?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(owner_id,account_id,quota_window,start_ts) DO UPDATE SET end_ts=excluded.end_ts,
		start_remaining=excluded.start_remaining,remaining=excluded.remaining,reset_at=excluded.reset_at,
		decline_percent=excluded.decline_percent,consumed_usd=excluded.consumed_usd,
		is_current=true`, options.Owner, options.Account, options.Window, phase.StartTs, phase.EndTs,
		phase.StartRemaining, phase.Remaining, phase.ResetAt, phase.DeclinePercent, phase.ConsumedUSD).Error
}
