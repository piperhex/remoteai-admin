package chattraffic

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

func prepareStandby(t *testing.T, meter *Meter, owner string) *accountBudget {
	t.Helper()
	err := meter.TransmitMedia(t.Context(), owner, []int{65536}, func(int) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	waitAccountingIdle(t, meter)
	entry, _ := meter.accounts.Load(owner)
	account := entry.(*accountBudget)
	if err := account.renew.lock(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer account.renew.unlock()
	if account.standby == nil || account.current.Load().value.Bytes+account.standby.value.Bytes != budgetBytes {
		t.Fatal("expected two grants within the original recovery envelope")
	}
	return account
}

func TestMediaRenewalKeepsChatResponsive(t *testing.T) {
	db, owner := trafficFixture(t)
	meter := trafficMeter(t, db, owner)
	account := prepareStandby(t, meter, owner)
	first := account.current.Load()
	if err := meter.TransmitMedia(t.Context(), owner, []int{65536}, func(int) error { return nil }); err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	var pause, resume sync.Once
	defer resume.Do(func() { close(release) })
	meter.redis.AddHook(commandHook(func(ctx context.Context, cmd redis.Cmder, next redis.ProcessHook) error {
		args := cmd.Args()
		if len(args) > 1 && (args[1] == sealScript.Hash() || args[1] == sealBudget) {
			pause.Do(func() { close(started); <-release })
		}
		return next(ctx, cmd)
	}))
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := meter.TransmitMedia(ctx, owner, []int{12}, func(int) error { return nil }); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("old grant was not retired in background")
	}
	if account.current.Load() == first {
		t.Fatal("standby was not promoted")
	}
	if err := meter.Transmit(ctx, owner, 10, func() error { return nil }); err != nil {
		t.Fatal("chat blocked behind media settlement", err)
	}
	resume.Do(func() { close(release) })
	if err := meter.Close(); err != nil {
		t.Fatal(err)
	}
	assertUsage(t, db, owner, mediaGrantBytes+22)
}

func TestMediaStandbyCannotEvadeRevocationOrExpiry(t *testing.T) {
	for _, revoke := range []bool{true, false} {
		db, owner := trafficFixture(t)
		meter := trafficMeter(t, db, owner)
		account := prepareStandby(t, meter, owner)
		if revoke {
			err := ChangeLimit(db.WithContext(t.Context()), meter.redis, owner, func(tx *gorm.DB) error {
				return tx.Exec("UPDATE chat_relay_user_limits SET monthly_limit_bytes=65536 WHERE user_id=?", owner).Error
			})
			if err != nil {
				t.Fatal(err)
			}
		} else {
			for _, grant := range []*budgetGrant{account.current.Load(), account.standby} {
				if err := meter.redis.HSet(t.Context(), budgetKey(grant.value), "expires", 0).Err(); err != nil {
					t.Fatal(err)
				}
			}
		}
		previous := account.standby
		count := 0
		err := meter.TransmitMedia(t.Context(), owner, []int{1}, func(int) error { count++; return nil })
		if revoke && (!errors.Is(err, ErrQuota) || count != 0) {
			t.Fatal("revoked standby used", err, count)
		}
		if !revoke && (err != nil || count != 1 || account.current.Load() == previous) {
			t.Fatal("expired standby reused or failed fresh allocation", err, count)
		}
		if err := meter.Close(); err != nil {
			t.Fatal(err)
		}
		assertUsage(t, db, owner, 65536+int64(count))
	}
}

func TestMediaStandbyLeavesLargeChatWritesAvailable(t *testing.T) {
	db, owner := trafficFixture(t)
	setQuota(t, db, owner, budgetBytes+65536)
	meter := trafficMeter(t, db, owner)
	prepareStandby(t, meter, owner)
	if err := meter.Transmit(t.Context(), owner, int(budgetBytes), func() error { return nil }); err != nil {
		t.Fatal("large chat write could not replace smaller media grants", err)
	}
	if err := meter.Close(); err != nil {
		t.Fatal(err)
	}
	assertUsage(t, db, owner, budgetBytes+65536)
}
