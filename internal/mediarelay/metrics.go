package mediarelay

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// One bounded interval per transport and direction, independent of client count.
// Counters never contain addresses, owner identifiers or packet contents.
const metricsInterval = 10 * time.Second

type flowTotals struct {
	bytes, packets, failedBatches        uint64
	closingBatches, writeFailures        uint64
	peakQueue                            int
	rejected, discarded                  int64
	maxQueueWait, maxGrantWait, maxBatch time.Duration
}

type relayMetrics struct {
	mu       sync.Mutex
	started  time.Time
	udp, tcp [2]flowTotals
}

func (m *relayMetrics) flow(udp, fromClient bool) *flowTotals {
	index := 0
	if !fromClient {
		index = 1
	}
	if udp {
		return &m.udp[index]
	}
	return &m.tcp[index]
}

// Swap the queue counters under their existing lock. Removing a connection also
// drains its counters so short sessions and queues removed mid-sample count once.
func (m *relayMetrics) collect(q *udpQueue, fromClient bool) {
	q.mu.Lock()
	wait, rejected, discarded, peak := q.maxWait, q.rejected, q.discarded, q.peakBytes
	if len(q.packets) != 0 {
		wait = max(wait, time.Since(q.packets[0].queued))
	}
	q.maxWait, q.rejected, q.discarded, q.peakBytes = 0, 0, 0, q.bytes
	q.mu.Unlock()
	m.mu.Lock()
	flow := m.flow(true, fromClient)
	flow.maxQueueWait = max(flow.maxQueueWait, wait)
	flow.peakQueue = max(flow.peakQueue, peak)
	flow.rejected += rejected
	flow.discarded += discarded
	m.mu.Unlock()
}

type measuredBatch struct {
	flow           *flowTotals
	write          func([]byte) error
	started        time.Time
	grant          time.Duration
	bytes, packets uint64
	writeFailed    bool
}

// Account only successful writes, including a partially forwarded batch. The
// time to first callback includes any synchronous quota check, never socket I/O.
func (b *measuredBatch) send(frame []byte) error {
	if b.packets == 0 {
		b.grant = time.Since(b.started)
	}
	if err := b.write(frame); err != nil {
		b.writeFailed = true
		return err
	}
	b.bytes += uint64(len(frame))
	b.packets++
	return nil
}

func (m *relayMetrics) record(ctx context.Context, b *measuredBatch, err error) {
	elapsed := time.Since(b.started)
	// The opposite direction may have observed EOF and canceled a pending
	// write. Check the connection lifetime before waiting for the metrics lock.
	closing := err != nil && ctx.Err() != nil
	m.mu.Lock()
	defer m.mu.Unlock()
	b.flow.bytes += b.bytes
	b.flow.packets += b.packets
	b.flow.maxGrantWait = max(b.flow.maxGrantWait, b.grant)
	b.flow.maxBatch = max(b.flow.maxBatch, elapsed)
	if err != nil {
		b.flow.failedBatches++
		if closing {
			b.flow.closingBatches++
		} else if b.writeFailed {
			b.flow.writeFailures++
		}
	}
}

func (p *Proxy) monitor() {
	defer p.workers.Done()
	ticker := time.NewTicker(metricsInterval)
	defer ticker.Stop()
	for {
		select {
		case <-p.context.Done():
			return
		case <-ticker.C:
			p.sampleQueues()
			p.metrics.flush(time.Now(), slog.Default())
		}
	}
}

func (p *Proxy) sampleQueues() {
	p.mu.Lock()
	var peers []*connection
	for _, c := range p.connections {
		if c.upload != nil {
			peers = append(peers, c)
		}
	}
	p.mu.Unlock()
	for _, c := range peers {
		p.metrics.collect(c.upload, true)
		p.metrics.collect(c.download, false)
	}
}

func (m *relayMetrics) flush(now time.Time, logger *slog.Logger) {
	m.mu.Lock()
	elapsed := now.Sub(m.started)
	udp, tcp := m.udp, m.tcp
	m.started, m.udp, m.tcp = now, [2]flowTotals{}, [2]flowTotals{}
	m.mu.Unlock()
	for i := range udp {
		udp[i].log(logger, "udp", i == 0, elapsed)
		tcp[i].log(logger, "tcp", i == 0, elapsed)
	}
}

func (f flowTotals) log(logger *slog.Logger, transport string, fromClient bool, elapsed time.Duration) {
	if f == (flowTotals{}) || elapsed <= 0 {
		return
	}
	logger.Info("TURN media interval",
		"transport", transport, "from_client", fromClient, "interval_ms", elapsed.Milliseconds(),
		"media_bytes", f.bytes, "media_packets", f.packets,
		"media_bps", uint64(float64(f.bytes)*8/elapsed.Seconds()),
		"failed_batches", f.failedBatches, "closing_batches", f.closingBatches,
		"write_failed_batches", f.writeFailures, "max_grant_us", f.maxGrantWait.Microseconds(),
		"max_batch_us", f.maxBatch.Microseconds(), "peak_queue_bytes", f.peakQueue,
		"max_wait_us", f.maxQueueWait.Microseconds(), "rejected_packets", f.rejected,
		"discarded_on_close", f.discarded)
}
