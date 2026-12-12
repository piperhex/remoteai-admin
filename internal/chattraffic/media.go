package chattraffic

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/piperhex/remoteai-admin/internal/relaywrite"
	"github.com/redis/go-redis/v9"
)

// An authorization covers only a contiguous burst already in hand. A stalled
// socket must not let later packets bypass a new fence or an hourly boundary.
const mediaWriteWindow = time.Millisecond
const maxTakeLatency = 8 * time.Millisecond
const mediaPacketLimit = 16
const mediaBurstBytes = 24 * 1024
const mediaAccountingTimeout = 3 * time.Second

// Local quota edits interrupt even a sub-millisecond burst. Across processes
// Redis fences each new ticket, including the suffix after a slow socket write.
var mediaFence atomic.Uint64

// Trim a confirmed ticket exactly once. A possibly partial socket write stays
// pending for crash recovery. Only the never-attempted suffix can be refunded.
var finishMediaScript = redis.NewScript(`
local reserved = tonumber(redis.call('HGET', KEYS[1], ARGV[1]) or '0')
if reserved == 0 then return -1 end
local sent, attempted = tonumber(ARGV[2]), tonumber(ARGV[3])
if sent < 0 or attempted < sent or attempted > reserved then
  return redis.error_reply('invalid media receipt')
end
redis.call('HDEL', KEYS[1], ARGV[1])
redis.call('HINCRBY', KEYS[1], 'pending', -(reserved - attempted + sent))
redis.call('HINCRBY', KEYS[1], 'spent', sent)
return redis.call('HINCRBY', KEYS[1], 'remaining', reserved - attempted)`)

type mediaReceipt struct {
	reservationResult
	sent, attempted int
}

func (meter *Meter) finishMedia(ctx context.Context, receipt mediaReceipt) error {
	return meter.awaitCompletion(ctx, func() error {
		timeout, cancel := context.WithTimeout(context.Background(), mediaAccountingTimeout)
		defer cancel()
		left, err := finishMediaScript.Run(timeout, meter.redis, []string{budgetKey(receipt.value)},
			receipt.ticket, receipt.sent, receipt.attempted).Int64()
		if err == nil && ctx.Err() == nil && receipt.sent > 0 && left >= 0 {
			meter.prepareMediaBudget(receipt.value, left)
		}
		return err
	})
}

func mediaBytes(sizes []int) (int, error) {
	if len(sizes) == 0 || len(sizes) > mediaPacketLimit {
		return 0, ErrState
	}
	bytes := 0
	for _, size := range sizes {
		if size <= 0 || int64(size) > mediaGrantBytes {
			return 0, ErrState
		}
		bytes += size
	}
	// One valid TURN packet can exceed the aggregation limit.
	if len(sizes) > 1 && bytes > mediaBurstBytes {
		return 0, ErrState
	}
	return bytes, nil
}

// TransmitMedia uses the same durable grants, quota epoch and concurrency gates
// as Transmit. Neither tickets nor packets may be carried over to a later call.
func (meter *Meter) TransmitMedia(ctx context.Context, owner string, sizes []int, write func(int) error) error {
	bytes, err := mediaBytes(sizes)
	if err != nil || meter.redis == nil || owner == "" || write == nil {
		return ErrState
	}
	for index := 0; index < len(sizes); {
		fence := mediaFence.Load()
		request := budgetRequest{owner: owner, bytes: bytes, media: true}
		reservation := meter.reserveRequest(ctx, request)
		send := func(i int) error { return write(index + i) }
		if errors.Is(reservation.err, ErrQuota) && len(sizes)-index > 1 {
			// Spend the affordable FIFO prefix, as the single-packet path would.
			return meter.transmitRemainder(ctx, owner, sizes[index:], send)
		}
		if reservation.err != nil {
			return reservation.err
		}
		receipt := mediaReceipt{reservationResult: reservation}
		count, writeErr := receipt.write(ctx, fence, sizes[index:], send)
		if err := errors.Join(writeErr, meter.finishMedia(ctx, receipt)); err != nil {
			return err
		}
		if count == 0 {
			// Avoid spinning on repeated quota edits, including unrelated owners.
			return meter.transmitRemainder(ctx, owner, sizes[index:], send)
		}
		index += count
		bytes -= receipt.sent
	}
	return nil
}

func (meter *Meter) transmitRemainder(ctx context.Context, owner string, sizes []int, write func(int) error) error {
	for i, size := range sizes {
		if err := meter.Transmit(ctx, owner, size, func() error { return write(i) }); err != nil {
			return err
		}
	}
	return nil
}

func (receipt *mediaReceipt) write(ctx context.Context, fence uint64, sizes []int, write func(int) error) (int, error) {
	// A delayed Redis confirmation must authorize at most one packet, as
	// before batching. The clock starts at the final take, not SQL renewal.
	deadline := minTime(time.Now().Add(mediaWriteWindow), receipt.requested.Add(maxTakeLatency))
	for i, size := range sizes {
		if err := ctx.Err(); err != nil {
			return i, err
		}
		now := time.Now()
		if i == 0 && !now.Before(receipt.value.ExpiresAt) {
			return i, ErrState
		}
		if mediaFence.Load() != fence || (i > 0 && !now.Before(minTime(deadline, receipt.value.ExpiresAt))) {
			return i, nil
		}
		receipt.attempted += size
		if err := write(i); err != nil {
			if relaywrite.IsNotAttempted(err) {
				receipt.attempted -= size
			}
			return i, err
		}
		receipt.sent += size
	}
	return len(sizes), nil
}
