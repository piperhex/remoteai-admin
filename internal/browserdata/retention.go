package browserdata

import (
	"context"
	"log/slog"
	"time"

	"gorm.io/gorm"
)

const historyWindow = 72 * time.Hour
const cleanupInterval = time.Minute
const cleanupBatch = 64

func (row *record) retainHistory(now int64) bool {
	cutoff := now - historyWindow.Milliseconds()
	entries := make([]Entry, 0, len(row.Entries))
	var nextExpiry int64
	for _, entry := range row.Entries {
		if entry.Kind == "visit" {
			if entry.At < cutoff || entry.At > now {
				continue
			}
			// The visit at exactly the cutoff is still in the window.
			expires := entry.At + historyWindow.Milliseconds() + 1
			if nextExpiry == 0 || expires < nextExpiry {
				nextExpiry = expires
			}
		}
		entries = append(entries, entry)
	}
	changed := len(entries) != len(row.Entries)
	row.Entries = entries
	row.HistoryExpiresAt = nil
	if nextExpiry != 0 {
		row.HistoryExpiresAt = &nextExpiry
	}
	return changed
}

// PruneExpired also visits legacy rows, which the upgrade schedules at time zero.
func (p Postgres) PruneExpired(ctx context.Context) error {
	for {
		var owners []string
		err := p.DB.WithContext(ctx).Model(&record{}).Where("history_expires_at <= ?", time.Now().UnixMilli()).
			Order("history_expires_at").Limit(cleanupBatch).Pluck("owner_id", &owners).Error
		if err != nil {
			return err
		}
		for _, owner := range owners {
			if _, _, err := p.Exchange(ctx, owner, nil); err != nil {
				return err
			}
		}
		if len(owners) < cleanupBatch {
			return nil
		}
	}
}

// StartHistoryCleanup runs immediately and then periodically for accounts with no clients online.
func StartHistoryCleanup(db *gorm.DB) func() {
	store := Postgres{DB: db}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(cleanupInterval)
		defer ticker.Stop()
		for {
			if err := store.PruneExpired(ctx); err != nil && ctx.Err() == nil {
				slog.Warn("browser history cleanup failed", "error", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return func() { cancel(); <-done }
}
