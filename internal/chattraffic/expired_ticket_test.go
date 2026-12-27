package chattraffic

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// Exercise the retry boundary in the default test suite without a database.
// Another caller publishes a replacement while this caller refunds its ticket.
func TestExpiredTicketRetryBound(t *testing.T) {
	now := time.Now()
	expired, valid := now.Add(-time.Second), now.Add(time.Minute)
	for _, test := range []struct {
		name       string
		old, next  time.Time
		receipts   []int
		wantWrites int
	}{
		{"renewed", expired, valid, []int{0, 1}, 1},
		{"expired-again", expired, expired, []int{0, 0}, 0},
		{"past-recovery", now.Add(-abandonedWriteGrace), valid, []int{0}, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1})
			defer client.Close()
			meter := NewMeter(nil, client)
			account := &accountBudget{renew: make(contextGate, 1)}
			account.current.Store(&budgetGrant{value: budget{ID: "old", UserID: "owner", ExpiresAt: test.old}})
			meter.accounts.Store("owner", account)
			next := &budgetGrant{value: budget{ID: "new", UserID: "owner", ExpiresAt: test.next}}
			stub := &ticketReplies{account: account, next: next, receipts: test.receipts}
			client.AddHook(commandHook(stub.reply))
			writes := 0
			err := meter.Transmit(t.Context(), "owner", 10, func() error { writes++; return nil })
			var want error
			if test.wantWrites == 0 {
				want = ErrState
			}
			if !errors.Is(err, want) || writes != test.wantWrites || len(stub.receipts) != 0 {
				t.Fatalf("writes=%d remaining receipts=%v err=%v", writes, stub.receipts, err)
			}
		})
	}
}

type ticketReplies struct {
	account  *accountBudget
	next     *budgetGrant
	receipts []int
	ticket   string
}

func (stub *ticketReplies) reply(_ context.Context, cmd redis.Cmder, _ redis.ProcessHook) error {
	args := cmd.Args()
	if len(stub.receipts) == 0 {
		return errors.New("unexpected extra reservation")
	}
	switch {
	case isTake(cmd):
		ticket := args[len(args)-1].(string)
		if ticket == stub.ticket {
			return errors.New("retry reused a ticket")
		}
		stub.ticket = ticket
	case args[1] == finishScript.Hash():
		if args[4] != stub.ticket || args[5] != stub.receipts[0] {
			return errors.New("incorrect ticket or completion outcome")
		}
		stub.receipts = stub.receipts[1:]
		stub.account.current.Store(stub.next)
	default:
		return errors.New("unexpected storage operation")
	}
	cmd.(*redis.Cmd).SetVal(int64(1))
	return nil
}

// Make the first confirmed take arrive after expiry without sleeping or
// changing the lifetime of the replacement grant. Redis accepts the original
// SQL-backed ticket, then observes expiry before returning the reply.
func delayedTicket(t *testing.T) (*Meter, string, budget) {
	t.Helper()
	db, owner := trafficFixture(t)
	setQuota(t, db, owner, 100)
	meter := trafficMeter(t, db, owner)
	value, epoch, err := meter.openBudget(t.Context(), budgetRequest{owner: owner, bytes: 100})
	if err != nil {
		t.Fatal(err)
	}
	value.ExpiresAt = time.Now().Add(-time.Millisecond)
	account := &accountBudget{renew: make(contextGate, 1)}
	account.current.Store(&budgetGrant{value, epoch})
	meter.accounts.Store(owner, account)
	var delayed atomic.Bool
	meter.redis.AddHook(commandHook(func(ctx context.Context, cmd redis.Cmder, next redis.ProcessHook) error {
		err := next(ctx, cmd)
		if err == nil && isTake(cmd) && delayed.CompareAndSwap(false, true) {
			return meter.redis.HSet(ctx, budgetKey(value), "expires", 0).Err()
		}
		return err
	}))
	return meter, owner, value
}

func TestExpiredTicketRenewsBeforeWriting(t *testing.T) {
	for _, mode := range []string{"chat", "media"} {
		t.Run(mode, func(t *testing.T) {
			meter, owner, old := delayedTicket(t)
			writes := 0
			write := func() error {
				writes++
				entry, _ := meter.accounts.Load(owner)
				current := entry.(*accountBudget).current.Load()
				if current == nil || current.value.ID == old.ID || !time.Now().Before(current.value.ExpiresAt) {
					t.Error("write without a fresh grant")
				}
				return nil
			}
			var err error
			if mode == "chat" {
				err = meter.Transmit(t.Context(), owner, 100, write)
			} else {
				err = meter.TransmitMedia(t.Context(), owner, []int{100}, func(int) error { return write() })
			}
			if err != nil || writes != 1 {
				t.Fatalf("writes=%d err=%v", writes, err)
			}
			assertTicketState(t, meter, owner, 0, 100)
			if err := meter.Close(); err != nil {
				t.Fatal(err)
			}
			assertUsage(t, meter.db, owner, 100)
		})
	}
}

func TestExpiredTicketRequiresConfirmedRefund(t *testing.T) {
	lost := errors.New("lost refund reply")
	for _, scenario := range []string{"lost-reply", "missing", "restarted", "fenced", "canceled"} {
		t.Run(scenario, func(t *testing.T) {
			meter, owner, old := delayedTicket(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			meter.redis.AddHook(commandHook(func(ctx context.Context, cmd redis.Cmder, next redis.ProcessHook) error {
				args := cmd.Args()
				if len(args) < 2 || (args[1] != finishScript.Hash() && args[1] != finishBudget) {
					return next(ctx, cmd)
				}
				var err error
				switch scenario {
				case "missing":
					err = meter.redis.Del(ctx, budgetKey(old)).Err()
				case "restarted":
					err = meter.redis.HSet(ctx, budgetKey(old), "server", "previous").Err()
				}
				if err != nil {
					return err
				}
				if err := next(ctx, cmd); err != nil {
					return err
				}
				switch scenario {
				case "lost-reply":
					return lost
				case "fenced":
					return meter.redis.Set(ctx, epochKey(owner), "blocked:edit", 0).Err()
				case "canceled":
					cancel()
				}
				return nil
			}))
			err := meter.Transmit(ctx, owner, 100, func() error { t.Error("unsafe retry"); return nil })
			want := map[string]error{"lost-reply": lost, "missing": ErrState, "restarted": ErrState,
				"fenced": ErrState, "canceled": context.Canceled}
			if !errors.Is(err, want[scenario]) {
				t.Fatalf("got %v, want %v", err, want[scenario])
			}
			waitAccountingIdle(t, meter)
			if err := meter.Close(); err != nil {
				t.Fatal(err)
			}
			assertUsage(t, meter.db, owner, map[string]int64{"missing": 100, "restarted": 100}[scenario])
		})
	}
}

func TestDelayedSettlementCannotChargeRefundedTicket(t *testing.T) {
	db, owner := trafficFixture(t)
	setQuota(t, db, owner, 100)
	meter := trafficMeter(t, db, owner)
	value, ticket, err := meter.reserve(t.Context(), owner, 100)
	if err != nil {
		t.Fatal(err)
	}
	// Move the local recovery boundary forward. Redis reads a pending ticket
	// before the refund, but its seal reply arrives after recovery is allowed.
	recovery := time.Now().Add(200 * time.Millisecond)
	value.ExpiresAt = recovery.Add(-abandonedWriteGrace)
	var delayed atomic.Bool
	meter.redis.AddHook(commandHook(func(ctx context.Context, cmd redis.Cmder, next redis.ProcessHook) error {
		err := next(ctx, cmd)
		args := cmd.Args()
		if err != nil || len(args) < 2 || (args[1] != sealScript.Hash() && args[1] != sealBudget) {
			return err
		}
		if delayed.CompareAndSwap(false, true) {
			if err := finishReservation(meter.redis, value, ticket, false); err != nil {
				return err
			}
			time.Sleep(time.Until(recovery) + time.Millisecond)
		}
		return nil
	}))
	if err := meter.retire(t.Context(), value); err != nil {
		t.Fatal(err)
	}
	if !delayed.Load() {
		t.Fatal("settlement never read the pending ticket")
	}
	if err := meter.retire(t.Context(), value); err != nil {
		t.Fatal(err)
	}
	assertUsage(t, db, owner, 0)
}
