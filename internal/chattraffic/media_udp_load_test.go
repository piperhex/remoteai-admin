package chattraffic

import (
	"bytes"
	"encoding/binary"
	"errors"
	"net"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/pion/stun/v3"
	"github.com/piperhex/remoteai-admin/internal/mediarelay"
)

const loadRealm = "loopback.test"
const loadSecret = "isolated-udp-test-secret-at-least-32-bytes"
const loadAddress = "127.0.0.1:3490"
const burstGroups = 30
const burstGroupSize = 20
const burstTotal = burstGroups * burstGroupSize
const burstPeriod = 16 * time.Millisecond

// Real Go proxy and UDP sockets, real metering, synthetic opaque 12 Mbps
// ChannelData. No WebRTC/coturn or decoding. Use disposable local fixtures only.
func TestMediaMeterQueuedUDP(t *testing.T) {
	if os.Getenv("ADMIN_GO_MEDIA_LOAD_TEST") != "1" {
		t.Skip("controlled media load is opt-in")
	}
	t.Run("single", func(t *testing.T) { measureQueuedUDP(t, false) })
	t.Run("batch", func(t *testing.T) { measureQueuedUDP(t, true) })
}

func measureQueuedUDP(t *testing.T, batch bool) {
	db, owner := trafficFixture(t)
	meter := trafficMeter(t, db, owner)
	installStorageDelay(t, meter, 2*time.Millisecond)
	backend, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	config := mediarelay.Config{Listen: loadAddress, Backend: backend.LocalAddr().String(),
		Realm: loadRealm, Secret: loadSecret}
	var proxy *mediarelay.Proxy
	if batch {
		proxy, err = mediarelay.StartBatched(config, meter.TransmitMedia)
	} else {
		proxy, err = mediarelay.Start(config, meter.Transmit)
	}
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()
	client, err := net.Dial("udp4", loadAddress)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if err := backend.SetReadDeadline(time.Now().Add(15 * time.Second)); err != nil {
		t.Fatal(err)
	}
	authUDP(t, client, backend, owner)
	sendTimes := make([]time.Time, burstTotal)
	received := make([]time.Time, burstTotal)
	result := make(chan error, 1)
	go func() { result <- receiveUDP(backend, received) }()
	sendUDP(t, client, sendTimes)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	proxy.Close()
	waitAccountingIdle(t, meter)
	if err := meter.Close(); err != nil {
		t.Fatal(err)
	}
	recoverTrafficBudgets(t, meter, owner)
	assertUsage(t, db, owner, burstTotal*mediaLoadBytes)
	latencies := make([]time.Duration, burstTotal)
	for i := range received {
		latencies[i] = received[i].Sub(sendTimes[i])
	}
	slices.Sort(latencies)
	t.Logf("UDP %d packets %d bytes p50=%s p95=%s max=%s", burstTotal, burstTotal*mediaLoadBytes,
		latencies[burstTotal/2], latencies[(burstTotal-1)*95/100], latencies[burstTotal-1])
}

func authUDP(t *testing.T, client net.Conn, backend net.PacketConn, owner string) {
	credentials := mediarelay.Issue(loadSecret, owner, time.Now().Add(time.Minute))
	message := stun.MustBuild(stun.NewType(stun.MethodAllocate, stun.ClassRequest), stun.TransactionID,
		stun.NewUsername(credentials.Username), stun.NewRealm(loadRealm), stun.NewNonce("test-nonce"),
		stun.NewLongTermIntegrity(credentials.Username, loadRealm, credentials.Credential))
	if _, err := client.Write(message.Raw); err != nil {
		t.Fatal(err)
	}
	buffer := make([]byte, mediaLoadBytes)
	n, _, err := backend.ReadFrom(buffer)
	if err != nil || !bytes.Equal(buffer[:n], message.Raw) {
		t.Fatalf("auth frame mismatch: %v", err)
	}
}

func sendUDP(t *testing.T, client net.Conn, times []time.Time) {
	buffer := make([]byte, mediaLoadBytes)
	buffer[0] = 0x40
	binary.BigEndian.PutUint16(buffer[2:4], mediaLoadBytes-4)
	start := time.Now()
	for i := range times {
		if i%burstGroupSize == 0 {
			time.Sleep(time.Until(start.Add(time.Duration(i/burstGroupSize) * burstPeriod)))
		}
		binary.BigEndian.PutUint16(buffer[4:6], uint16(i))
		times[i] = time.Now()
		if _, err := client.Write(buffer); err != nil {
			t.Fatal(err)
		}
	}
}

func receiveUDP(backend net.PacketConn, times []time.Time) error {
	buffer := make([]byte, mediaLoadBytes+1)
	for i := range times {
		n, _, err := backend.ReadFrom(buffer)
		times[i] = time.Now()
		if err != nil {
			return err
		}
		if n != mediaLoadBytes || int(binary.BigEndian.Uint16(buffer[4:6])) != i {
			return errors.New("UDP wire length or packet order changed")
		}
	}
	return nil
}
