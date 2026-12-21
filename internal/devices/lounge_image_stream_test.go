package devices

import (
	"encoding/binary"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/piperhex/remoteai-admin/internal/platform"
)

func imageSocket(t *testing.T, s *chatSessions, owner string, bulk bool) *peer {
	t.Helper()
	client := queuedPeer()
	client.binaryBulk.Store(bulk)
	err := s.join(client, loungeIdentity(owner), platform.JSON{"purpose": "attachments",
		"publicKey": strings.Repeat("ab", 32), "imageStreamV1": true, "attachmentRecovery": true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	frame := updateFrame(t, client)
	if (frame["imageStreamV1"] == true) != bulk {
		t.Fatal("unexpected negotiation", frame)
	}
	return client
}

func imageTestGateway() (*ChatGateway, platform.LoungeImage) {
	file := platform.LoungeImage{Owner: "author", Device: "runtime-device", ID: uuid.NewString(),
		Size: 4608, CopyExpires: time.Now().Add(time.Minute)}
	deps := &platform.Dependencies{
		LoungeImage: func(token, viewer string) (platform.LoungeImage, error) {
			if token != "grant" || (viewer != "reader" && viewer != "author") {
				return platform.LoungeImage{}, errors.New("denied")
			}
			return file, nil
		},
		LoungeAttachment: func(token, viewer string) (string, string, string, error) {
			return file.Owner, file.Device, file.ID, nil
		},
	}
	return &ChatGateway{sessions: newChatSessions(nil), service: &Service{deps: deps}, ice: []platform.JSON{}}, file
}

func imageTestRecord(id uuid.UUID, offset, length, sequence int) []byte {
	record := bulkRecord(length)
	for _, index := range []int{8, 24, 40} {
		copy(record[index:], id[:])
	}
	binary.BigEndian.PutUint32(record[56:60], uint32(offset/imageBlockBytes))
	binary.BigEndian.PutUint32(record[60:64], uint32(offset%imageBlockBytes))
	binary.BigEndian.PutUint32(record[68:72], uint32(sequence))
	return record
}

func requestImage(t *testing.T, g *ChatGateway, viewer *peer, grant string) platform.JSON {
	t.Helper()
	id := uuid.NewString()
	err := g.connectAttachment(viewer, g.sessions.lounge[viewer].identity, platform.JSON{
		"id": id, "grant": grant, "imageStreamV1": true})
	if err != nil {
		t.Fatal(err)
	}
	frame := updateFrame(t, viewer)
	if frame["id"] != id {
		t.Fatal("mismatched reservation", frame)
	}
	return frame
}

func TestImagesRecheckEachGrantAndReleaseEachStreamOnOneLink(t *testing.T) {
	g, file := imageTestGateway()
	s := g.sessions
	source := imageSocket(t, s, "author", true)
	viewer := imageSocket(t, s, "reader", true)
	third := imageSocket(t, s, "unrelated", true)
	first := requestImage(t, g, viewer, "grant")
	sender := updateFrame(t, source)
	pair := first["sessionId"].(string)
	if first["imageStreamV1"] != true || first["reused"] != false || first["fileId"] != file.ID ||
		first["streamId"] != sender["streamId"] || sender["desktop"] != true || first["iceServers"] == nil {
		t.Fatal("first authorized stream should skip discovery", first, sender)
	}
	for client, grant := range map[*peer]string{viewer: "revoked", third: "grant"} {
		if denied := requestImage(t, g, client, grant); denied["reason"] != "grant" || len(source.queue) != 0 {
			t.Fatal("unverified image reached live link", denied)
		}
	}
	second := requestImage(t, g, viewer, "grant")
	updateFrame(t, source)
	if second["sessionId"] != pair || second["reused"] != true || second["iceServers"] != nil ||
		first["streamId"] == second["streamId"] || len(s.sessions) != 1 {
		t.Fatal("expected a new stream without renegotiation", second)
	}
	var relayed []relayDelivery
	s.deliver = func(v relayDelivery, frame platform.JSON) {
		if !s.mu.TryLock() {
			t.Fatal("relay wait under routing lock")
		}
		s.mu.Unlock()
		if !v.image || v.owner != "reader" || v.source != source || v.target != viewer ||
			v.device != file.Device || v.traffic == nil {
			t.Fatal("wrong relay accounting", v)
		}
		data, err := encodeBulkRelay(frame)
		if err != nil || string(data[:4]) != "CSF1" {
			t.Fatal("invalid relay", err)
		}
		relayed = append(relayed, v)
	}
	send := func(client *peer, stream any, length int) error {
		return s.route(client, platform.JSON{"type": "bulk", "sessionId": pair,
			"payload": imageTestRecord(uuid.MustParse(stream.(string)), 0, length, 1)})
	}
	if send(third, first["streamId"], 16) == nil || send(viewer, first["streamId"], 16) == nil ||
		send(source, first["streamId"], 16) != nil || send(source, second["streamId"], 16) != nil || len(relayed) != 2 {
		t.Fatal("relay did not enforce source or grant")
	}
	release := platform.JSON{"type": "attachment-release", "sessionId": pair, "streamId": first["streamId"]}
	if s.route(source, release) == nil || s.route(viewer, release) != nil ||
		!channelClosed(relayed[0].sessionDone) || channelClosed(relayed[1].sessionDone) {
		t.Fatal("cancelling a stream must not cancel its sibling")
	}
	if frame := updateFrame(t, source); frame["streamId"] != first["streamId"] {
		t.Fatal(frame)
	}
	if send(source, first["streamId"], 16) != nil || send(source, second["streamId"], int(file.Size)+1) != nil ||
		len(relayed) != 2 || !channelClosed(relayed[1].sessionDone) {
		t.Fatal("revoked or oversized data forwarded")
	}
	updateFrame(t, source)
	updateFrame(t, viewer)
	now := time.Now()
	s.pruneImages(now.Add(imagePairIdle / 2))
	if len(s.sessions) != 1 {
		t.Fatal("warm pair evicted immediately")
	}
	s.pruneImages(now.Add(imagePairIdle))
	if len(s.sessions) != 0 || updateFrame(t, viewer)["type"] != "peer-close" ||
		updateFrame(t, source)["type"] != "peer-close" {
		t.Fatal("idle pair leaked")
	}
}

func TestImagePairBoundsExpiryAndLegacyFallback(t *testing.T) {
	g, file := imageTestGateway()
	s := g.sessions
	viewer := imageSocket(t, s, "reader", true)
	source := imageSocket(t, s, "author", true)
	for range maxImageStreams {
		if requestImage(t, g, viewer, "grant")["type"] != "attachment-peer" {
			t.Fatal("image stream denied")
		}
		updateFrame(t, source)
	}
	if requestImage(t, g, viewer, "grant")["type"] != "attachment-unavailable" {
		t.Fatal("stream budget bypassed")
	}
	s.pruneImages(time.Now().Add(imageStreamLifetime + imagePairIdle))
	if len(s.sessions) != 0 {
		t.Fatal("abandoned streams survived expiry")
	}
	legacy := joinAttachment(t, s, "other")
	target := imageSocket(t, s, "reader2", true)
	if err := s.pairAttachment(target, platform.JSON{"id": "old", "owner": "other", "fileId": file.ID,
		"device": file.Device, "imageSize": file.Size}, nil); err != nil {
		t.Fatal(err)
	}
	for _, p := range []*peer{legacy, target} {
		if frame := updateFrame(t, p); frame["type"] != "attachment-peer" || frame["imageStreamV1"] != nil ||
			frame["streamId"] != nil {
			t.Fatal("old client received binary instructions", frame)
		}
	}
}

func TestImageAlternateDeviceStillProvesPossessionOnWarmPair(t *testing.T) {
	g, file := imageTestGateway()
	s := g.sessions
	source := imageSocket(t, s, "author", true)
	viewer := imageSocket(t, s, "reader", true)
	for i := range 2 {
		if err := s.pairAttachment(viewer, platform.JSON{"id": "historical", "owner": "author",
			"device": "previous-device", "fileId": file.ID, "imageSize": file.Size}, nil); err != nil {
			t.Fatal(err)
		}
		locate := updateFrame(t, source)
		if locate["type"] != "attachment-locate" || len(viewer.queue) != 0 {
			t.Fatal(locate)
		}
		if err := s.attachmentAvailable(source, platform.JSON{"id": locate["id"], "available": true}); err != nil {
			t.Fatal(err)
		}
		if frame := updateFrame(t, viewer); frame["reused"] != (i == 1) {
			t.Fatal(frame)
		}
		updateFrame(t, source)
	}
}
