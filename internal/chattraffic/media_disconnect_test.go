package chattraffic

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/piperhex/remoteai-admin/internal/relaywrite"
	"github.com/redis/go-redis/v9"
)

func TestConfirmedPrewriteFailureRefundsBothMediaPaths(t *testing.T) {
	db, owner := trafficFixture(t)
	meter := trafficMeter(t, db, owner)
	setQuota(t, db, owner, 100)
	skipped := relaywrite.BeforeWrite(net.ErrClosed)
	err := meter.Transmit(t.Context(), owner, 100, func() error { return skipped })
	if !errors.Is(err, net.ErrClosed) {
		t.Fatal(err)
	}
	assertTicketState(t, meter, owner, 0, 0)
	err = meter.TransmitMedia(t.Context(), owner, []int{10, 20, 70}, func(i int) error {
		switch i {
		case 0:
			return nil
		case 1:
			return skipped
		default:
			t.Fatal("continued after disconnect")
			return nil
		}
	})
	if !errors.Is(err, net.ErrClosed) {
		t.Fatal(err)
	}
	assertTicketState(t, meter, owner, 0, 10)
	if err := meter.Transmit(t.Context(), owner, 90, func() error { return nil }); err != nil {
		t.Fatal("confirmed unattempted bytes unavailable to chat", err)
	}
	if err := meter.Close(); err != nil {
		t.Fatal(err)
	}
	assertUsage(t, db, owner, 100)
}

func TestUnmarkedWriteFailuresRemainPending(t *testing.T) {
	db, owner := trafficFixture(t)
	meter := trafficMeter(t, db, owner)
	setQuota(t, db, owner, 100)
	err := meter.Transmit(t.Context(), owner, 10, func() error { return context.Canceled })
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	err = meter.TransmitMedia(t.Context(), owner, []int{20, 70}, func(i int) error { return net.ErrClosed })
	if !errors.Is(err, net.ErrClosed) {
		t.Fatal(err)
	}
	assertTicketState(t, meter, owner, 30, 0)
	recoverTrafficBudgets(t, meter, owner)
	assertUsage(t, db, owner, 30)
}

func TestMediaCloseDuringConfirmedTakeRefundsWholeGroup(t *testing.T) {
	db, owner := trafficFixture(t)
	meter := trafficMeter(t, db, owner)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	meter.redis.AddHook(commandHook(func(ctx context.Context, cmd redis.Cmder, next redis.ProcessHook) error {
		err := next(ctx, cmd)
		if err == nil && isTake(cmd) {
			cancel()
		}
		return err
	}))
	err := meter.TransmitMedia(ctx, owner, []int{10, 20, 70}, func(i int) error {
		t.Fatal("cancelled callback entered socket writer")
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	waitAccountingIdle(t, meter)
	assertTicketState(t, meter, owner, 0, 0)
	if err := meter.Close(); err != nil {
		t.Fatal(err)
	}
	assertUsage(t, db, owner, 0)
}

func TestUnpublishedGrantCannotChargeAfterInitializationFailure(t *testing.T) {
	for _, replyLost := range []bool{false, true} {
		db, owner := trafficFixture(t)
		meter := trafficMeter(t, db, owner)
		setQuota(t, db, owner, 100)
		if err := initializeScript.Load(t.Context(), meter.redis).Err(); err != nil {
			t.Fatal(err)
		}
		failure := errors.New("initialization unavailable")
		meter.redis.AddHook(commandHook(func(ctx context.Context, cmd redis.Cmder, next redis.ProcessHook) error {
			args := cmd.Args()
			if len(args) < 2 || args[1] != initializeScript.Hash() {
				return next(ctx, cmd)
			}
			if replyLost {
				if err := next(ctx, cmd); err != nil {
					return err
				}
			}
			return failure
		}))
		err := meter.TransmitMedia(t.Context(), owner, []int{100}, func(int) error {
			t.Fatal("unpublished grant reached the writer")
			return nil
		})
		if !errors.Is(err, failure) {
			t.Fatal(err)
		}
		recoverTrafficBudgets(t, meter, owner)
		assertUsage(t, db, owner, 0)
	}
}

func TestShutdownWaitsForCancelledMediaReceipt(t *testing.T) {
	db, owner := trafficFixture(t)
	meter := trafficMeter(t, db, owner)
	started, release := make(chan struct{}), make(chan struct{})
	var pause, resume sync.Once
	defer resume.Do(func() { close(release) })
	meter.redis.AddHook(commandHook(func(ctx context.Context, cmd redis.Cmder, next redis.ProcessHook) error {
		args := cmd.Args()
		if len(args) > 1 && args[1] == finishMediaScript.Hash() {
			pause.Do(func() { close(started); <-release })
		}
		return next(ctx, cmd)
	}))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := meter.TransmitMedia(ctx, owner, []int{10, 20}, func(int) error { cancel(); return nil })
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("missing receipt")
	}
	closed := make(chan error, 1)
	go func() { closed <- meter.Close() }()
	select {
	case <-time.After(30 * time.Millisecond):
	case err := <-closed:
		t.Fatal("shutdown skipped a pending receipt", err)
	}
	resume.Do(func() { close(release) })
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	assertUsage(t, db, owner, 10)
}
