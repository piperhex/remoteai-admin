package mediarelay

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/stun/v3"
)

func TestMediaBatchesKeepControlAndAuthorizationOrdered(t *testing.T) {
	first := keyframePacket(1)
	second := stun.MustBuild(stun.NewType(stun.MethodSend, stun.ClassIndication), stun.TransactionID,
		stun.RawAttribute{Type: stun.AttrData, Value: []byte("opaque")}).Raw
	control := stun.MustBuild(stun.BindingRequest, stun.TransactionID).Raw
	auth := authFrame(t, Issue(testConfig.Secret, testOwner, time.Now().Add(time.Minute)))
	proxy := &Proxy{context: t.Context(), config: testConfig}
	var writes [][]byte
	var bills []int
	denied := errors.New("quota")
	proxy.transmitBatch = func(_ context.Context, owner string, sizes []int, write func(int) error) error {
		if owner != testOwner {
			t.Fatal("billing wrong owner")
		}
		bills = append(bills, sizes...)
		if len(sizes) == 1 {
			return denied
		}
		for i := range sizes {
			if err := write(i); err != nil {
				return err
			}
		}
		return nil
	}
	write := func(frame []byte) error { writes = append(writes, frame); return nil }
	c := &connection{ctx: t.Context()}
	if err := proxy.forwardFrames(c, [][]byte{first, auth}, true, write); !errors.Is(err, errAuthentication) {
		t.Fatal("authentication moved ahead of queued data")
	}
	frames := [][]byte{auth, first, second, control, first, control}
	if err := proxy.forwardFrames(c, frames, true, write); !errors.Is(err, denied) {
		t.Fatal(err)
	}
	expected := []int{len(first), len(second), len(first)}
	if !slices.EqualFunc(writes, frames[:4], bytes.Equal) || !slices.Equal(bills, expected) {
		t.Fatal("reordered control, wrong byte count or wrote after denial")
	}
	bad := []byte{0x40, 1, 0, 100}
	if err := proxy.forwardFrames(c, [][]byte{first, second, bad, first}, false, write); !errors.Is(err, errProtocol) {
		t.Fatal("forwarded malformed channel frame")
	}
}

func TestUDPDrainAccountsInflightAndLimitsBatches(t *testing.T) {
	budget := &udpBudget{}
	q := newUDPQueue(budget)
	for range udpQueuePackets {
		if !q.push([]byte{1}) {
			t.Fatal("small packet rejected")
		}
	}
	frames, size := q.drain(q.pop(make(chan struct{})))
	if len(frames) != batchPackets || size != batchPackets || q.push([]byte{1}) || q.rejected != 1 {
		t.Fatal("packet bound omitted in-flight batch")
	}
	q.close()
	if budget.bytes != size || q.peakBytes != udpQueuePackets {
		t.Fatal("early release or queue statistics mismatch")
	}
	q.release(size)
	if budget.bytes != 0 {
		t.Fatal("budget leak")
	}
	q = newUDPQueue(budget)
	for range 3 {
		q.push(make([]byte, batchBytes/2))
	}
	frames, size = q.drain(q.pop(make(chan struct{})))
	if len(frames) != 2 || size != batchBytes {
		t.Fatal("byte bound violated")
	}
	q.release(size)
	q.close()
}

func TestBufferedBatchDoesNotWaitForPartialTCPFrame(t *testing.T) {
	frame := keyframePacket(0)
	for _, partial := range []int{1, 3, 4, 20, len(frame) - 1} {
		data := append(bytes.Repeat(frame, 2), frame[:partial]...)
		reader := bufio.NewReaderSize(bytes.NewReader(data), batchBytes)
		got, err := readFrames(reader)
		if err != nil || len(got) != 2 || reader.Buffered() != partial {
			t.Fatal("read beyond complete frames", partial, err)
		}
	}
}

func TestBatchBothTCPDirections(t *testing.T) {
	for _, protocol := range []string{"tcp", "tls"} {
		t.Run(protocol, func(t *testing.T) { exerciseStreamBatch(t, protocol == "tls") })
	}
}

func exerciseStreamBatch(t *testing.T, secure bool) {
	server, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	config := testConfig
	config.Listen, config.Backend = "127.0.0.1:3489", server.Addr().String()
	clientTLS := streamCertificate(t, &config, secure)
	var billed atomic.Int64
	proxy, err := StartBatched(config, recordBatches(&billed))
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()
	var client net.Conn
	if secure {
		client, err = tls.Dial("tcp4", proxy.tls.Addr().String(), clientTLS)
	} else {
		client, err = net.Dial("tcp4", config.Listen)
	}
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	deadline := time.Now().Add(5 * time.Second)
	if err := errors.Join(server.SetDeadline(deadline), client.SetDeadline(deadline)); err != nil {
		t.Fatal(err)
	}
	backend, err := server.AcceptTCP()
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	if err := backend.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	auth := authFrame(t, Issue(config.Secret, testOwner, time.Now().Add(time.Minute)))
	payload := bytes.Join([][]byte{keyframePacket(1), keyframePacket(2), {0x40, 1, 0, 1, 9, 0, 0, 0}}, nil)
	roundTripFrames(t, client, backend, append(auth, payload...))
	roundTripFrames(t, backend, client, payload)
	proxy.Close()
	if billed.Load() != 2*int64(len(payload)) {
		t.Fatal("wire-byte total", billed.Load())
	}
}

func recordBatches(billed *atomic.Int64) TransmitBatch {
	return func(_ context.Context, owner string, sizes []int, write func(int) error) error {
		if owner != testOwner || len(sizes) > batchPackets {
			return errProtocol
		}
		for i, size := range sizes {
			if err := write(i); err != nil {
				return err
			}
			billed.Add(int64(size))
		}
		return nil
	}
}

func streamCertificate(t *testing.T, config *Config, secure bool) *tls.Config {
	if !secure {
		return nil
	}
	pair := testCertificate(t)
	manager := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewEncoder(w).Encode(pair); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(manager.Close)
	config.TLSListen, config.TLSCertURL = "127.0.0.1:0", manager.URL
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(pair["cert"])) {
		t.Fatal("invalid test certificate")
	}
	return &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
}

func roundTripFrames(t *testing.T, source, target net.Conn, payload []byte) {
	if err := writeFrame(source, payload); err != nil {
		t.Fatal(err)
	}
	received := make([]byte, len(payload))
	if _, err := io.ReadFull(target, received); err != nil || !bytes.Equal(payload, received) {
		t.Fatal("stream bytes changed", err)
	}
}
