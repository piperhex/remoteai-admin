package mailbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/piperhex/remoteai-admin/internal/platform"
	"gorm.io/gorm"
)

type watch struct {
	SubscriptionID, MailboxID, Cursor string
	Due                               time.Time
}

const prepareWatches = `INSERT INTO mailbox_push_cursors(subscription_id,mailbox_id)
 SELECT s.id,m.id FROM mailbox_push_subscriptions s JOIN mailbox_accounts m ON m.owner_id=s.owner_id
 WHERE s.expires_at>now() ON CONFLICT DO NOTHING`
const claimWatch = `UPDATE mailbox_push_cursors w SET due=now()+interval '2 minutes'
 FROM (SELECT subscription_id,mailbox_id FROM mailbox_push_cursors WHERE due<=now()
 ORDER BY due LIMIT 1 FOR UPDATE SKIP LOCKED) j
 WHERE w.subscription_id=j.subscription_id AND w.mailbox_id=j.mailbox_id RETURNING w.*`

func StartNotifications(deps *platform.Dependencies) func() {
	s := &service{deps: deps, dialMail: connect}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for !s.expoEnabled() {
			settings, err := s.readWebPush(ctx, deps.DB)
			if err == nil && settings.publicKey() != "" {
				break
			}
			if !waitPoll(ctx, defaultRefreshSeconds*time.Second) {
				return
			}
		}
		s.runPushWorkers(ctx)
	}()
	return func() { cancel(); <-done }
}

func (s *service) runPushWorkers(ctx context.Context) {
	var workers sync.WaitGroup
	workers.Add(1)
	go func() {
		defer workers.Done()
		for ctx.Err() == nil {
			db := s.deps.DB.WithContext(ctx)
			db.Where("expires_at<=now()").Delete(&pushSubscription{})
			db.Exec(prepareWatches)
			if !waitPoll(ctx, defaultRefreshSeconds*time.Second) {
				return
			}
		}
	}()
	for range 4 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for ctx.Err() == nil {
				var job watch
				result := s.deps.DB.WithContext(ctx).Raw(claimWatch).Scan(&job)
				if result.Error != nil || job.SubscriptionID == "" {
					if !waitPoll(ctx, 3*time.Second) {
						return
					}
					continue
				}
				s.pollWatch(ctx, job)
			}
		}()
	}
	workers.Wait()
}
func waitPoll(ctx context.Context, duration time.Duration) bool {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
func (s *service) pollWatch(parent context.Context, job watch) {
	ctx, cancel := context.WithTimeout(parent, operationTimeout)
	defer cancel()
	db := s.deps.DB.WithContext(ctx)
	var sub pushSubscription
	if db.Where("id=? AND expires_at>now()", job.SubscriptionID).Take(&sub).Error != nil {
		return
	}
	box, err := s.lookup(ctx, sub.OwnerID, job.MailboxID)
	if err != nil {
		return
	}
	observation := s.observe(ctx, box, map[string]string{box.ID: job.Cursor})
	if observation.update.Cursor == "" {
		return
	}
	raw, err := s.openSecret(sub.Destination, []byte(sub.OwnerID+":"+sub.ID))
	var dest pushDestination
	if err != nil || json.Unmarshal([]byte(raw), &dest) != nil {
		return
	}
	for _, m := range observation.update.Messages {
		if err := s.deliverWatched(ctx, job, sub, dest, makeNotice(box, sub.Binding, m)); err != nil {
			return
		}
	}
	completeWatch(db, job, sub.OwnerID, observation.update.Cursor)
}

func completeWatch(db *gorm.DB, job watch, owner, cursor string) error {
	return db.Table("mailbox_push_cursors").
		Where("subscription_id=? AND mailbox_id=? AND due=?", job.SubscriptionID, job.MailboxID, job.Due).
		Updates(map[string]interface{}{"cursor": cursor,
			"due": gorm.Expr("now()+make_interval(secs => "+refreshSecondsSQL+")", owner, defaultRefreshSeconds)}).Error
}
func (s *service) deliverWatched(ctx context.Context, j watch, sub pushSubscription, dest pushDestination, n pushNotice) error {
	// Serialize delivery with unsubscribe and account replacement. Never store mail text.
	return s.deps.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var active int
		err := tx.Raw(`SELECT 1 FROM mailbox_push_subscriptions s JOIN mailbox_push_cursors w ON w.subscription_id=s.id
   WHERE s.id=? AND s.owner_id=? AND s.binding=? AND s.expires_at>now() AND w.mailbox_id=? AND w.due=?
   FOR UPDATE OF s,w`, sub.ID, sub.OwnerID, sub.Binding, j.MailboxID, j.Due).Scan(&active).Error
		if err != nil {
			return err
		}
		if active != 1 {
			return changed()
		}
		err = s.sendPush(ctx, tx, dest, n)
		if errors.Is(err, errDeviceGone) {
			return tx.Where("id=?", sub.ID).Delete(&pushSubscription{}).Error
		}
		if err != nil {
			return err
		}
		var validity, uid uint32
		if _, err := fmt.Sscanf(n.Data.ID, "%d.%d", &validity, &uid); err != nil {
			return err
		}
		return tx.Table("mailbox_push_cursors").Where("subscription_id=? AND mailbox_id=?", sub.ID, j.MailboxID).
			Update("cursor", strconv.FormatUint(uint64(validity), 10)+"."+strconv.FormatUint(uint64(uid)+1, 10)).Error
	})
}
