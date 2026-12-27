package mediarelay

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMediaIntervalsAreBoundedAndDirectional(t *testing.T) {
	var output bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&output, nil))
	p := &Proxy{config: testConfig}
	start := time.Now()
	p.metrics.started = start
	budget := &udpBudget{}
	c := &connection{ctx: t.Context(), upload: newUDPQueue(budget), download: newUDPQueue(budget)}
	p.connections = map[string]*connection{"private-address": c}
	c.upload.push([]byte("private-packet"))
	c.upload.push(nil)
	p.sampleQueues()
	p.metrics.flush(start.Add(metricsInterval), logger)
	first := output.String()
	if strings.Count(first, "TURN media interval") != 1 || strings.Contains(first, "private-") ||
		!strings.Contains(first, `"from_client":true`) || !strings.Contains(first, `"rejected_packets":1`) ||
		!strings.Contains(first, `"peak_queue_bytes":14`) {
		t.Fatalf("invalid upload sample %s", first)
	}
	c.upload.close()
	p.metrics.collect(c.upload, true)
	p.metrics.flush(start.Add(2*metricsInterval), logger)
	if strings.Count(output.String(), `"rejected_packets":1`) != 1 ||
		strings.Count(output.String(), `"discarded_on_close":1`) != 1 {
		t.Fatalf("incorrect shutdown counters %s", output.String())
	}
	output.Reset()
	p.sampleQueues()
	p.metrics.flush(start.Add(3*metricsInterval), logger)
	if output.Len() != 0 {
		t.Fatal("idle relay logged an interval")
	}
}

func TestMediaIntervalCountsPartialWritesAndNeverBillsControl(t *testing.T) {
	p := &Proxy{config: testConfig}
	start := time.Now()
	p.metrics.started = start
	c := &connection{ctx: t.Context()}
	auth := authFrame(t, Issue(testConfig.Secret, testOwner, time.Now().Add(time.Minute)))
	frame := keyframePacket(1)
	failed := errors.New("private-write-failure")
	p.transmitBatch = func(_ context.Context, _ string, _ []int, write func(int) error) error {
		if err := write(0); err != nil {
			return err
		}
		return write(1)
	}
	if err := p.forwardFrames(c, [][]byte{auth}, true, func([]byte) error { return nil }); err != nil {
		t.Fatal(err)
	}
	calls := 0
	err := p.forwardFrames(c, [][]byte{frame, frame}, false, func([]byte) error {
		calls++
		if calls == 2 {
			return failed
		}
		return nil
	})
	if !errors.Is(err, failed) {
		t.Fatal("write error was lost")
	}
	stats := p.metrics.tcp[1]
	if stats.packets != 1 || stats.bytes != uint64(len(frame)) || stats.failedBatches != 1 ||
		stats.writeFailures != 1 || stats.closingBatches != 0 || stats.maxBatch < stats.maxGrantWait {
		t.Fatalf("bad partial write %+v", stats)
	}
	var output bytes.Buffer
	p.metrics.flush(start.Add(metricsInterval), slog.New(slog.NewJSONHandler(&output, nil)))
	text := output.String()
	if strings.Count(text, "TURN media interval") != 1 || strings.Contains(text, "private-") ||
		strings.Contains(text, testOwner) || !strings.Contains(text, `"from_client":false`) ||
		!strings.Contains(text, `"transport":"tcp"`) || !strings.Contains(text, `"write_failed_batches":1`) {
		t.Fatalf("unsafe report %s", text)
	}
}

func TestFailedMediaBatchSeparatesTeardownFromLiveFailures(t *testing.T) {
	var m relayMetrics
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	b := measuredBatch{flow: m.flow(false, false), started: time.Now()}
	m.record(ctx, &b, context.DeadlineExceeded)
	cancel()
	b.writeFailed = true
	m.record(ctx, &b, context.Canceled)
	m.record(ctx, &b, nil)
	stats := m.tcp[1]
	if stats.failedBatches != 2 || stats.closingBatches != 1 || stats.writeFailures != 0 {
		t.Fatalf("canceled connection contaminated live failures: %+v", stats)
	}
}

func TestConcurrentMediaIntervalDrainDoesNotLoseEvents(t *testing.T) {
	p := &Proxy{}
	q := newUDPQueue(&p.udpBudget)
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 200 {
				q.push(nil)
				p.metrics.collect(q, false)
			}
		}()
	}
	wg.Wait()
	if p.metrics.udp[1].rejected != 800 || p.metrics.udp[0].rejected != 0 {
		t.Fatal("lost or misclassified UDP drops")
	}
}
