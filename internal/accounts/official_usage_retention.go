package accounts

import (
	"context"
	"log/slog"
	"time"

	"gorm.io/gorm"
)

const quotaDeleteBatch = 1000

// Use the existing (owner_id, account_id, ts) index. Select and delete in one
// statement so a report and another replica's sweep can safely skip busy rows.
func deleteExpiredQuotaBatch(db *gorm.DB, owner, account string, cutoff int64, limit int) (int64, error) {
	result := db.Exec(`DELETE FROM official_quota_v2_observations WHERE ctid = ANY(ARRAY(
		SELECT ctid FROM official_quota_v2_observations
		WHERE owner_id=? AND account_id=? AND ts<? ORDER BY ts
		LIMIT ? FOR UPDATE SKIP LOCKED))`, owner, account, cutoff, limit)
	return result.RowsAffected, result.Error
}

// Visit inactive accounts too, probing only the oldest observation per account.
// Each batch commits separately, including during the initial 53-week backlog.
func pruneQuotaHistory(ctx context.Context, db *gorm.DB, now int64) error {
	const pageSize = 64
	type accountKey struct{ OwnerID, AccountID string }
	after := accountKey{OwnerID: "00000000-0000-0000-0000-000000000000"}
	cutoff := now - quotaObservationRetentionSeconds
	db = db.WithContext(ctx)
	for {
		var page []accountKey
		err := db.Raw(`SELECT owner_id,account_id FROM official_usage_v2_accounts a
			WHERE (owner_id,account_id) > (?,?) AND
			(SELECT ts FROM official_quota_v2_observations o
			 WHERE o.owner_id=a.owner_id AND o.account_id=a.account_id ORDER BY ts LIMIT 1) < ?
			ORDER BY owner_id,account_id LIMIT ?`, after.OwnerID, after.AccountID, cutoff, pageSize).Scan(&page).Error
		if err != nil {
			return err
		}
		for _, key := range page {
			for {
				count, err := deleteExpiredQuotaBatch(db, key.OwnerID, key.AccountID, cutoff, quotaDeleteBatch)
				if err != nil {
					return err
				}
				if count < quotaDeleteBatch {
					break
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(100 * time.Millisecond):
				}
			}
		}
		if len(page) < pageSize {
			return nil
		}
		after = page[len(page)-1]
	}
}

// StartQuotaHistoryCleanup runs a single sweep at a time and stops before SQL closes.
func StartQuotaHistoryCleanup(db *gorm.DB) func() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			if err := pruneQuotaHistory(ctx, db, time.Now().Unix()); err != nil && ctx.Err() == nil {
				slog.Warn("official quota history cleanup failed", "error", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Hour):
			}
		}
	}()
	return func() { cancel(); <-done }
}
