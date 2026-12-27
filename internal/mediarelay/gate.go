package mediarelay

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/pion/stun/v3"
)

const controlFramesPerSecond = 120
const controlBytesPerSecond = 128 * 1024
const accountingTimeout = 3 * time.Second

type Transmit func(context.Context, string, int, func() error) error

// TransmitBatch receives the exact wire length for each frame, including TURN padding.
// The callback writes a single frame by index, in FIFO order.
type TransmitBatch func(context.Context, string, []int, func(int) error) error

const batchPackets = 16
const batchBytes = 24 * 1024

type gate struct {
	mu            sync.Mutex
	owner         string
	window        time.Time
	frames, bytes int
}

func (g *gate) inspect(frame []byte, config Config, fromClient bool) (string, bool, error) {
	message, media, err := decode(frame)
	if err != nil {
		return "", false, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if media {
		if g.owner == "" {
			return "", false, errAuthentication
		}
		return g.owner, true, nil
	}
	if err := g.controlLimit(len(frame)); err != nil {
		return "", false, err
	}
	if fromClient && message.Contains(stun.AttrUsername) {
		owner, err := authenticate(message, config, g.owner)
		if err != nil {
			return "", false, err
		}
		g.owner = owner
	}
	return g.owner, false, nil
}

func (g *gate) controlLimit(size int) error {
	if time.Since(g.window) >= time.Second {
		g.window = time.Now()
		g.frames = 0
		g.bytes = 0
	}
	g.frames++
	g.bytes += size
	if g.frames > controlFramesPerSecond || g.bytes > controlBytesPerSecond {
		return errProtocol
	}
	return nil
}

func (p *Proxy) forwardFrames(c *connection, frames [][]byte, fromClient bool, write func([]byte) error) error {
	for len(frames) > 0 {
		owner, media, err := c.gate.inspect(frames[0], p.config, fromClient)
		if err != nil {
			slog.Debug("media relay frame rejected", "from_client", fromClient, "error", err)
			return err
		}
		if !media {
			if err := write(frames[0]); err != nil {
				return err
			}
			frames = frames[1:]
			continue
		}
		count := 1
		// No authentication or control frame may move ahead of a media write. decode
		// validates every additional media frame. The gate owner is immutable once set.
		for count < len(frames) && p.transmitBatch != nil {
			if _, media, err := decode(frames[count]); err != nil || !media {
				break
			}
			count++
		}
		batch := measuredBatch{flow: p.metrics.flow(c.upload != nil, fromClient), write: write, started: time.Now()}
		err = p.sendMedia(c.ctx, owner, frames[:count], batch.send)
		p.metrics.record(c.ctx, &batch, err)
		if err != nil {
			return err
		}
		frames = frames[count:]
	}
	return nil
}

func (p *Proxy) sendMedia(parent context.Context, owner string, frames [][]byte, write func([]byte) error) error {
	ctx, cancel := context.WithTimeout(parent, accountingTimeout)
	defer cancel()
	if p.transmitBatch == nil {
		return p.transmit(ctx, owner, len(frames[0]), func() error { return write(frames[0]) })
	}
	sizes := make([]int, len(frames))
	for i, frame := range frames {
		sizes[i] = len(frame)
	}
	return p.transmitBatch(ctx, owner, sizes, func(i int) error { return write(frames[i]) })
}
