package mediarelay

import (
	"log/slog"
	"sync"
	"time"
)

const udpQueueBytes = 1024 * 1024
const udpQueuePackets = 1024
const udpBufferedBytes = 16 * 1024 * 1024

// Count queued and in-flight datagrams across both directions and all accounts.
type udpBudget struct {
	mu    sync.Mutex
	bytes int
}

func (b *udpBudget) reserve(bytes int) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.bytes+bytes > udpBufferedBytes {
		return false
	}
	b.bytes += bytes
	return true
}

func (b *udpBudget) release(bytes int) {
	b.mu.Lock()
	b.bytes -= bytes
	b.mu.Unlock()
}

// UDP cannot apply TCP backpressure. Absorb a bounded keyframe burst while the
// forwarding worker checks each packet's quota; the reader must never wait on Redis.
type udpQueue struct {
	mu        sync.Mutex
	budget    *udpBudget
	packets   []queuedDatagram
	inflight  int
	bytes     int
	closed    bool
	ready     chan struct{}
	rejected  int64
	peakBytes int
	maxWait   time.Duration
}

type queuedDatagram struct {
	data   []byte
	queued time.Time
}

func newUDPQueue(budget *udpBudget) *udpQueue {
	return &udpQueue{budget: budget, ready: make(chan struct{}, 1)}
}

func (q *udpQueue) push(packet []byte) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed || len(packet) == 0 || len(packet) > maxFrameBytes ||
		len(q.packets)+q.inflight >= udpQueuePackets || q.bytes+len(packet) > udpQueueBytes {
		q.rejected++
		return false
	}
	if !q.budget.reserve(len(packet)) {
		q.rejected++
		return false
	}
	q.bytes += len(packet)
	q.peakBytes = max(q.peakBytes, q.bytes)
	q.packets = append(q.packets, queuedDatagram{append([]byte(nil), packet...), time.Now()})
	select {
	case q.ready <- struct{}{}:
	default:
	}
	return true
}

func (q *udpQueue) pop(done <-chan struct{}) []byte {
	for {
		select {
		case <-done:
			return nil
		default:
		}
		q.mu.Lock()
		if len(q.packets) > 0 {
			packet := q.packets[0]
			q.packets[0] = queuedDatagram{}
			q.packets = q.packets[1:]
			q.inflight++
			q.maxWait = max(q.maxWait, time.Since(packet.queued))
			q.mu.Unlock()
			return packet.data
		}
		closed := q.closed
		q.mu.Unlock()
		if closed {
			return nil
		}
		select {
		case <-done:
			return nil
		case <-q.ready:
		}
	}
}

func (q *udpQueue) release(bytes int) {
	q.mu.Lock()
	q.inflight = 0
	q.bytes -= bytes
	q.mu.Unlock()
	q.budget.release(bytes)
}

// Never wait to fill a batch. Already buffered packets remain charged to both
// memory budgets until the writer finishes the entire batch.
func (q *udpQueue) drain(first []byte) ([][]byte, int) {
	frames, bytes := [][]byte{first}, len(first)
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.packets) > 0 && len(frames) < batchPackets && bytes+len(q.packets[0].data) <= batchBytes {
		frames = append(frames, q.packets[0].data)
		bytes += len(q.packets[0].data)
		q.packets[0] = queuedDatagram{}
		q.packets = q.packets[1:]
		q.inflight++
	}
	return frames, bytes
}

func (q *udpQueue) close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return
	}
	q.closed = true
	close(q.ready)
	bytes := 0
	for _, packet := range q.packets {
		bytes += len(packet.data)
	}
	q.packets = nil
	q.bytes -= bytes
	q.budget.release(bytes)
}

// One aggregate per direction on shutdown, never an address, account or payload.
func (q *udpQueue) report(fromClient bool) {
	q.mu.Lock()
	wait, rejected, peak := q.maxWait, q.rejected, q.peakBytes
	q.mu.Unlock()
	slog.Debug("TURN UDP queue", "from_client", fromClient, "max_wait_ms", wait.Milliseconds(),
		"rejected_packets", rejected, "peak_bytes", peak)
}
