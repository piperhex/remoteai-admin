package chattraffic

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

func TestMediaRejectsInvalidAndOversizedBursts(t *testing.T) {
	for _, sizes := range [][]int{nil, {1, 0}, {-1}, {int(budgetBytes) + 1}, {mediaBurstBytes, 1},
		make([]int, mediaPacketLimit+1)} {
		if _, err := mediaBytes(sizes); !errors.Is(err, ErrState) {
			t.Fatalf("invalid media sizes accepted: %v", sizes)
		}
	}
	if _, err := mediaBytes([]int{65556}); err != nil {
		t.Fatal("single maximum TURN frame rejected")
	}
}

func TestMediaReceiptChecksEveryWrite(t *testing.T) {
	for _, scenario := range []string{"expired", "cancel", "slow", "fence"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			receipt := mediaReceipt{}
			receipt.value.ExpiresAt = time.Now().Add(time.Minute)
			receipt.requested = time.Now()
			var expected error
			count, err := receipt.write(ctx, mediaFence.Load(), []int{10, 20}, func(i int) error {
				if i != 0 {
					t.Fatal("second packet needs fresh authorization")
				}
				switch scenario {
				case "expired":
					receipt.value.ExpiresAt = time.Now()
				case "cancel":
					cancel()
					expected = context.Canceled
				case "slow":
					time.Sleep(mediaWriteWindow * 2)
				case "fence":
					mediaFence.Add(1)
				}
				return nil
			})
			if count != 1 || receipt.attempted != 10 || receipt.sent != 10 || !errors.Is(err, expected) {
				t.Fatalf("count=%d receipt=%+v err=%v", count, receipt, err)
			}
		})
	}
}

func TestMediaAmbiguousAttemptAndUnusedSuffix(t *testing.T) {
	db, owner := trafficFixture(t)
	setQuota(t, db, owner, 100)
	meter := trafficMeter(t, db, owner)
	failure := errors.New("socket write")
	err := meter.TransmitMedia(t.Context(), owner, []int{10, 20, 70}, func(index int) error {
		if index == 1 {
			return failure
		}
		if index > 1 {
			t.Fatal("continued after failed callback")
		}
		return nil
	})
	if !errors.Is(err, failure) {
		t.Fatal(err)
	}
	assertTicketState(t, meter, owner, 20, 10)
	if err := meter.Transmit(t.Context(), owner, 70, func() error { return nil }); err != nil {
		t.Fatal("chat could not spend the unattempted suffix", err)
	}
	err = meter.Transmit(t.Context(), owner, 1, func() error { t.Fatal("reused uncertain bytes"); return nil })
	if !errors.Is(err, ErrState) {
		t.Fatal(err)
	}
	recoverTrafficBudgets(t, meter, owner)
	assertUsage(t, db, owner, 100)
}

func TestMediaDelayedTakeCannotFundBurstAfterRemoteFence(t *testing.T) {
	db, owner := trafficFixture(t)
	meter := trafficMeter(t, db, owner)
	var fenced atomic.Bool
	meter.redis.AddHook(commandHook(func(ctx context.Context, cmd redis.Cmder, next redis.ProcessHook) error {
		err := next(ctx, cmd)
		if err == nil && isTake(cmd) && fenced.CompareAndSwap(false, true) {
			// Simulate a different instance fencing the account just after take.
			if err := meter.redis.Set(ctx, epochKey(owner), "blocked:remote", 0).Err(); err != nil {
				return err
			}
			time.Sleep(maxTakeLatency)
		}
		return err
	}))
	count := 0
	err := meter.TransmitMedia(t.Context(), owner, []int{10, 20, 30}, func(i int) error { count++; return nil })
	if !errors.Is(err, ErrState) || count != 1 {
		t.Fatal("delayed authorization funded multiple writes", count, err)
	}
	if err := meter.Close(); err != nil {
		t.Fatal(err)
	}
	assertUsage(t, db, owner, 10)
}

func TestMediaQuotaBoundaryAndRevocation(t *testing.T) {
	for _, revoke := range []bool{false, true} {
		db, owner := trafficFixture(t)
		meter := trafficMeter(t, db, owner)
		quota := int64(30)
		if revoke {
			quota = 100
		}
		setQuota(t, db, owner, quota)
		count := 0
		err := meter.TransmitMedia(t.Context(), owner, []int{10, 20, 40}, func(i int) error {
			if i != count {
				t.Fatalf("reordered packet %d", i)
			}
			count++
			if revoke && i == 0 {
				return ChangeLimit(db.WithContext(t.Context()), meter.redis, owner, func(tx *gorm.DB) error {
					return tx.Exec("UPDATE chat_relay_user_limits SET monthly_limit_bytes=10 WHERE user_id=?", owner).Error
				})
			}
			return nil
		})
		if !errors.Is(err, ErrQuota) || count != map[bool]int{true: 1, false: 2}[revoke] {
			t.Fatalf("revoked=%v count=%d err=%v", revoke, count, err)
		}
		if err := meter.Close(); err != nil {
			t.Fatal(err)
		}
		assertUsage(t, db, owner, map[bool]int64{true: 10, false: 30}[revoke])
	}
}

func TestMediaCancelledAfterFirstWriteRefundsSuffix(t *testing.T) {
	db, owner := trafficFixture(t)
	meter := trafficMeter(t, db, owner)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := meter.TransmitMedia(ctx, owner, []int{10, 20, 40}, func(i int) error {
		if i > 0 {
			t.Fatal("continued writing after cancellation")
		}
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	waitAccountingIdle(t, meter)
	assertTicketState(t, meter, owner, 0, 10)
	if err := meter.Close(); err != nil {
		t.Fatal(err)
	}
	assertUsage(t, db, owner, 10)
}

func TestMediaReceiptRecoveryAfterRedisFailure(t *testing.T) {
	for _, replyLost := range []bool{false, true} {
		db, owner := trafficFixture(t)
		meter := trafficMeter(t, db, owner)
		setQuota(t, db, owner, 100)
		failure := errors.New("receipt failed")
		meter.redis.AddHook(commandHook(func(ctx context.Context, cmd redis.Cmder, next redis.ProcessHook) error {
			args := cmd.Args()
			if len(args) < 2 || args[1] != finishMediaScript.Hash() {
				return next(ctx, cmd)
			}
			if replyLost {
				if err := next(ctx, cmd); err != nil {
					return err
				}
			}
			return failure
		}))
		if err := finishMediaScript.Load(t.Context(), meter.redis).Err(); err != nil {
			t.Fatal(err)
		}
		err := meter.TransmitMedia(t.Context(), owner, []int{50, 50}, func(int) error { return nil })
		if !errors.Is(err, failure) {
			t.Fatal(err)
		}
		recoverTrafficBudgets(t, meter, owner)
		assertUsage(t, db, owner, 100)
	}
}

func TestMediaCancelledCompletionCannotPrepareUnusedCredit(t *testing.T) {
	db, owner := trafficFixture(t)
	meter := trafficMeter(t, db, owner)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := meter.TransmitMedia(ctx, owner, []int{65536}, func(int) error { cancel(); return nil })
	if err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	waitAccountingIdle(t, meter)
	entry, _ := meter.accounts.Load(owner)
	account := entry.(*accountBudget)
	if err := account.renew.lock(t.Context()); err != nil {
		t.Fatal(err)
	}
	standby := account.standby
	account.renew.unlock()
	if standby != nil {
		t.Fatal("cancelled completion reserved a new SQL grant")
	}
	if err := meter.Close(); err != nil {
		t.Fatal(err)
	}
	assertUsage(t, db, owner, 65536)
}

func TestMediaAndChatConcurrentMetersCannotOverspend(t *testing.T) {
	db, owner := trafficFixture(t)
	const quota = 1000
	setQuota(t, db, owner, quota)
	meters := []*Meter{trafficMeter(t, db, owner), trafficMeter(t, db, owner)}
	var total atomic.Int64
	var workers sync.WaitGroup
	for index := range 80 {
		workers.Go(func() {
			meter := meters[index%2]
			write := func(int) error { total.Add(10); return nil }
			var err error
			if index%3 == 0 {
				err = meter.Transmit(t.Context(), owner, 10, func() error { return write(0) })
			} else {
				err = meter.TransmitMedia(t.Context(), owner, []int{10, 10, 10}, write)
			}
			if err != nil && !errors.Is(err, ErrQuota) && !errors.Is(err, ErrState) {
				t.Error(err)
			}
		})
	}
	workers.Wait()
	if total.Load() > quota || total.Load() == 0 {
		t.Fatal("unexpected total", total.Load())
	}
	for _, meter := range meters {
		if err := meter.Close(); err != nil {
			t.Fatal(err)
		}
	}
	recoverTrafficBudgets(t, meters[0], owner)
	assertUsage(t, db, owner, total.Load())
}
