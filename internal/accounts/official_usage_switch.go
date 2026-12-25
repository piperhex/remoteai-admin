package accounts

import "gorm.io/gorm"

// V2 reports reset timestamps, not durations. A full day left rules out a
// five-hour limit even with clock skew. Never infer a switch from a gap alone.
const longQuotaHorizon = 24 * 60 * 60

func longPrimaryOnly(p quotaObservation) bool {
	return p.Primary != nil && p.PrimaryReset != nil && *p.PrimaryReset > p.Ts+longQuotaHorizon &&
		p.Secondary == nil && !p.SecondaryObserved && p.SecondaryReset == nil
}

func confirmsSingleQuota(prev, next quotaObservation) bool {
	return longPrimaryOnly(prev) && longPrimaryOnly(next) && *prev.PrimaryReset == *next.PrimaryReset &&
		*prev.Primary > *next.Primary+minimumQuotaDrop
}

// Input is merged across devices by timestamp. A decline at the same long
// reset confirms a single window. A returning secondary starts a fresh pair,
// even if its percentage is lower than it was before the switch.
func currentQuotaHistory(points []quotaObservation) []quotaObservation {
	start, firstLong := 0, -1
	dual, single := false, false
	for i, p := range points {
		if p.SecondaryObserved || p.Secondary != nil || p.SecondaryReset != nil {
			if single {
				start = i
			}
			dual, single, firstLong = true, false, -1
			continue
		}
		if single || !longPrimaryOnly(p) {
			continue
		}
		if firstLong < 0 {
			firstLong = i
		} else if confirmsSingleQuota(points[i-1], p) {
			single = true
			if dual {
				start = firstLong
			}
		}
	}
	return points[start:]
}

func readQuotaHistory(tx *gorm.DB, owner string, accounts []string, start int64) (map[string][]quotaObservation, error) {
	var rows []struct {
		AccountID string
		Point     quotaObservation `gorm:"embedded"`
	}
	err := tx.Raw(`SELECT account_id,ts,primary_remaining AS "primary",secondary_remaining AS "secondary",
		primary_reset,secondary_reset FROM official_quota_v2_observations
		WHERE owner_id=? AND account_id IN ? AND ts>=? ORDER BY ts`, owner, accounts, start).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	history := make(map[string][]quotaObservation)
	for _, row := range rows {
		history[row.AccountID] = append(history[row.AccountID], row.Point)
	}
	for id, points := range history {
		history[id] = mergeQuotaObservations(points)
	}
	return history, nil
}

// Old deployments can have a current secondary with no reading even after
// switching. Check only plausible stale pairs in one batch until the next
// report rebuilds them. Normal summaries need no extra history query.
func checkStoredWindowSwitches(tx *gorm.DB, owner string, rows []storedQuotaDecline, cutoff int64) error {
	primary := make(map[string]*storedQuotaDecline)
	for i := range rows {
		p := rows[i].Phase
		if rows[i].QuotaWindow == primaryQuota && p.ResetAt != nil && *p.ResetAt > p.StartTs+longQuotaHorizon {
			primary[rows[i].AccountID] = &rows[i]
		}
	}
	var candidates []string
	for _, row := range rows {
		if row.QuotaWindow == secondaryQuota && row.Phase.Remaining == nil && !row.WindowAbsent &&
			primary[row.AccountID] != nil {
			candidates = append(candidates, row.AccountID)
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	history, err := readQuotaHistory(tx, owner, candidates, cutoff)
	if err != nil {
		return err
	}
	for i := range rows {
		row := &rows[i]
		points := history[row.AccountID]
		if row.QuotaWindow != secondaryQuota || len(points) == 0 {
			continue
		}
		current := currentQuotaHistory(points)
		if len(current) < len(points) && !quotaWindowObserved(current, secondaryQuota) {
			row.WindowAbsent = true
			// A stored primary spanning both layouts also needs a fresh baseline.
			p := primary[row.AccountID]
			p.WindowAbsent = p.Phase.StartTs < current[0].Ts
		}
	}
	return nil
}
