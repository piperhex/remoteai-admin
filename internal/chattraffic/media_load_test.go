package chattraffic

import (
	"context"
	"fmt"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// Run both the unchanged per-packet chat meter (previous TURN path) and the
// production media meter against disposable Redis and PostgreSQL fixtures.
// All packets are ready, writes succeed immediately. This isolates storage
// service capacity and renewal stalls, not frame delivery latency.
func TestMediaMeterControlledLatency(t *testing.T) {
	if os.Getenv("ADMIN_GO_MEDIA_LOAD_TEST") != "1" {
		t.Skip("controlled media load is opt-in")
	}
	for _, delay := range []time.Duration{0, 2 * time.Millisecond} {
		for _, streams := range []int{1, 2} {
			for _, batch := range []bool{false, true} {
				name := fmt.Sprintf("delay=%s/streams=%d/batch=%t", delay, streams, batch)
				t.Run(name, func(t *testing.T) { measureMediaMeter(t, delay, streams, batch) })
			}
		}
	}
}

const mediaLoadPackets = 2400
const mediaLoadBytes = 1200

type mediaLoad struct {
	meter         *Meter
	owner         string
	batch         bool
	writes        atomic.Int64
	redisCommands atomic.Int64
}

func measureMediaMeter(t *testing.T, delay time.Duration, streams int, batch bool) {
	db, owner := trafficFixture(t)
	meter := trafficMeter(t, db, owner)
	load := &mediaLoad{meter: meter, owner: owner, batch: batch}
	var warmup error
	if batch {
		warmup = meter.TransmitMedia(t.Context(), owner, []int{1}, func(int) error { return nil })
	} else {
		warmup = meter.Transmit(t.Context(), owner, 1, func() error { return nil })
	}
	if warmup != nil {
		t.Fatal(warmup)
	}
	installStorageDelay(t, meter, delay)
	meter.redis.AddHook(commandHook(func(ctx context.Context, cmd redis.Cmder, next redis.ProcessHook) error {
		load.redisCommands.Add(1)
		return next(ctx, cmd)
	}))
	latencies := make([]time.Duration, mediaLoadPackets*streams)
	var workers sync.WaitGroup
	start := time.Now()
	for stream := range streams {
		workers.Go(func() {
			offset := stream * mediaLoadPackets
			load.stream(t, latencies[offset:offset+mediaLoadPackets])
		})
	}
	workers.Wait()
	elapsed := time.Since(start)
	waitAccountingIdle(t, meter)
	if load.writes.Load() != int64(len(latencies)) {
		t.Fatalf("received %d packets, expected %d", load.writes.Load(), len(latencies))
	}
	slices.Sort(latencies)
	n := len(latencies)
	t.Logf("packets=%d commands=%d Mbps=%.2f batchDuration p95=%s p99=%s max=%s",
		n, load.redisCommands.Load(), float64(n*mediaLoadBytes*8)/elapsed.Seconds()/1e6,
		latencies[(n-1)*95/100], latencies[(n-1)*99/100], latencies[n-1])
	if err := meter.Close(); err != nil {
		t.Fatal(err)
	}
	recoverTrafficBudgets(t, meter, owner)
	assertUsage(t, db, owner, int64(n*mediaLoadBytes+1))
}

func (load *mediaLoad) stream(t *testing.T, times []time.Duration) {
	sizes := make([]int, 1)
	if load.batch {
		sizes = make([]int, mediaPacketLimit)
	}
	for index := range sizes {
		sizes[index] = mediaLoadBytes
	}
	write := func(int) error { load.writes.Add(1); return nil }
	for i := 0; i < len(times); i += len(sizes) {
		start := time.Now()
		var err error
		if load.batch {
			err = load.meter.TransmitMedia(t.Context(), load.owner, sizes, write)
		} else {
			err = load.meter.Transmit(t.Context(), load.owner, sizes[0], func() error { return write(0) })
		}
		if err != nil {
			t.Error(err)
			return
		}
		elapsed := time.Since(start)
		for packet := range sizes {
			times[i+packet] = elapsed
		}
	}
}
