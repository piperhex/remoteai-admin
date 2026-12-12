package mediarelay

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/piperhex/remoteai-admin/internal/relaywrite"
)

type interruptedSocket struct {
	net.Conn
	deadlineErr error
	n           int
	writeErr    error
	calls       int
}

func (s *interruptedSocket) SetWriteDeadline(time.Time) error { return s.deadlineErr }
func (s *interruptedSocket) Write([]byte) (int, error) {
	s.calls++
	return s.n, s.writeErr
}

type interruptedDatagram struct {
	net.PacketConn
	socket *interruptedSocket
}

func (d interruptedDatagram) WriteTo(data []byte, _ net.Addr) (int, error) {
	return d.socket.Write(data)
}

func TestOnlyPrewriteSocketFailuresCanBeRefunded(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	c := &connection{ctx: ctx}
	defer cancel()
	s := &interruptedSocket{deadlineErr: net.ErrClosed}
	udp := interruptedDatagram{socket: s}
	frame := keyframePacket(1)
	if err := c.writeConnected(s, frame); !relaywrite.IsNotAttempted(err) || s.calls != 0 {
		t.Fatal("deadline failure charged", err)
	}
	s.deadlineErr = nil
	s.writeErr = net.ErrClosed
	for _, err := range []error{c.writeConnected(s, frame), c.writeDatagram(udp, nil, frame)} {
		if !errors.Is(err, net.ErrClosed) || relaywrite.IsNotAttempted(err) {
			t.Fatal("ambiguous write refunded", err)
		}
	}
	s.n, s.writeErr = 1, nil
	for _, err := range []error{c.writeConnected(s, frame), c.writeDatagram(udp, nil, frame)} {
		if !errors.Is(err, io.ErrShortWrite) || relaywrite.IsNotAttempted(err) {
			t.Fatal("partial write refunded", err)
		}
	}
	cancel()
	for _, err := range []error{c.writeConnected(s, frame), c.writeDatagram(udp, nil, frame)} {
		if !relaywrite.IsNotAttempted(err) || s.calls != 4 {
			t.Fatal("attempted write after shutdown", err)
		}
	}
}

func TestOppositeTCPEOFCancelsInFlightAccounting(t *testing.T) {
	client, front := net.Pipe()
	backend, back := net.Pipe()
	defer client.Close()
	defer backend.Close()
	p := &Proxy{context: t.Context(), connections: map[string]*connection{}}
	c := p.newConnection("loopback", back)
	c.client = front
	c.gate.owner = testOwner
	p.connections["fixture"] = c
	entered := make(chan struct{})
	stopped := make(chan error, 1)
	p.transmitBatch = func(ctx context.Context, _ string, _ []int, _ func(int) error) error {
		close(entered)
		<-ctx.Done()
		stopped <- ctx.Err()
		return ctx.Err()
	}
	p.workers.Add(2)
	go p.copyTCP("fixture", c, true)
	go p.copyTCP("fixture", c, false)
	defer p.Close()
	if err := writeFrame(client, keyframePacket(0)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("did not enter accounting")
	}
	if err := backend.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-stopped:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("opposite direction waited for the full accounting timeout")
	}
}
