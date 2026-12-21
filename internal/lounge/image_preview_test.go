package lounge

import (
	"bytes"
	"context"
	"encoding/base64"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

func previewSocket(t *testing.T, h *hub, url, id, direct, room string) *websocket.Conn {
	t.Helper()
	client := connect(t, h, url, "")
	write(t, client, incoming{Type: "authenticate", Ticket: credential(t, h, id, time.Now().Add(time.Minute)),
		Direct: true, Receipts: true, ImageKey: direct, GroupImageKey: room})
	frame := read(t, client)
	if frame["imagePreviewV1"] != true || (frame["imageCacheV1"] == true) != h.imageCache {
		t.Fatal("capability mismatch", frame)
	}
	return client
}

func previewTestHub(t *testing.T) (*hub, string) {
	t.Helper()
	h, url := fixture(t)
	h.relationships = &memoryRelationships{blocks: map[string]map[string]bool{}}
	h.attachmentPolicy = func() (map[string]interface{}, error) {
		return map[string]interface{}{
			"loungeGroupImageMaxMb": float64(1), "loungeDirectImageMaxMb": float64(1)}, nil
	}
	return h, url
}

func fixturePreview(to string, keys ...string) incoming {
	file := attachment{ID: uuid.NewString(), Device: uuid.NewString(), Name: "photo.png",
		Size: 672, Kind: "image", Mime: "image/png"}
	encode := base64.StdEncoding.EncodeToString
	packet := &imagePreview{Nonce: encode(make([]byte, 24)), Boxes: map[string]string{},
		Thumbnails: map[string]string{file.ID: encode(bytes.Repeat([]byte{5}, 120))}}
	for index, key := range keys {
		packet.Boxes[key] = encode(bytes.Repeat([]byte{byte(index + 1)}, 48))
	}
	return incoming{Type: "message", ID: uuid.NewString(), Attachments: []attachment{file},
		To: to, Receipts: to != "", Preview: packet}
}

func previewTargets(t *testing.T, client *websocket.Conn, to string) []any {
	t.Helper()
	write(t, client, incoming{Type: "image-targets", ID: "lookup", To: to})
	frame := read(t, client)
	if frame["id"] != "lookup" || frame["type"] != "image-targets" || len(frame) != 3 {
		t.Fatal(frame)
	}
	return frame["keys"].([]any)
}

func TestPreviewRoutesOnlyOneEnvelopeAndKeepsOldReadersWorking(t *testing.T) {
	h, url := previewTestHub(t)
	user, other := uuid.NewString(), uuid.NewString()
	key := func(ch string) string { return strings.Repeat(ch, 64) }
	alice := previewSocket(t, h, url, user, key("a"), key("1"))
	bob := previewSocket(t, h, url, other, key("b"), key("2"))
	second := previewSocket(t, h, url, other, key("c"), key("3"))
	third := previewSocket(t, h, url, uuid.NewString(), key("d"), key("4"))
	legacy := connect(t, h, url, other)
	keys := previewTargets(t, alice, other)
	if len(keys) != 2 || !slices.Contains(keys, any(key("b"))) || !slices.Contains(keys, any(key("c"))) {
		t.Fatal(keys)
	}
	message := fixturePreview(other, key("b"), key("c"), key("d"))
	write(t, alice, message)
	if frame := read(t, alice); frame["imagePreview"] != nil || frame["id"] != message.ID {
		t.Fatal("sender received key material", frame)
	}
	for socket, recipient := range map[*websocket.Conn]string{bob: key("b"), second: key("c")} {
		frame := read(t, socket)
		preview, ok := frame["imagePreview"].(map[string]any)
		if !ok || preview["box"] != message.Preview.Boxes[recipient] || preview["senderKey"] != key("a") ||
			len(preview) != 4 || preview["boxes"] != nil {
			t.Fatal("wrong envelope", frame)
		}
		token := frame["attachments"].([]any)[0].(map[string]any)["grant"].(string)
		image, err := h.verifyImage(token, other)
		if err != nil || image.CopyExpires.After(time.Now()) || image.Size != message.Attachments[0].Size {
			t.Fatal(image, err)
		}
	}
	expectPong(t, third)
	expectPong(t, legacy)
	keys = previewTargets(t, alice, "")
	if len(keys) != maxImageTargets || !slices.Contains(keys, any(key("4"))) || slices.Contains(keys, any(key("b"))) {
		t.Fatal("room exposed count or direct keys", keys)
	}
	group := fixturePreview("", key("2"), key("3"), key("4"))
	write(t, alice, group)
	for _, client := range []*websocket.Conn{alice, legacy, bob, second, third} {
		frame := read(t, client)
		preview, ok := frame["imagePreview"].(map[string]any)
		if frame["id"] != group.ID || ok != (client != alice && client != legacy) || ok && preview["senderKey"] != key("1") {
			t.Fatal("unexpected group preview", frame)
		}
	}
}

func TestPreviewFiltersBlockedAndExpiredConnections(t *testing.T) {
	h := newHub([]byte("only-test"))
	sender := presenceTestPeer(h, uuid.NewString())
	target := presenceTestPeer(h, uuid.NewString())
	sender.imageKey = strings.Repeat("1", 64)
	target.imageKey = strings.Repeat("2", 64)
	sender.direct, sender.receipts, target.direct, target.receipts = true, true, true, true
	lookup := func(expected int) {
		h.sendImageTargets(sender, incoming{To: target.user.ID, ID: "lookup"})
		select {
		case data := <-sender.queue:
			if bytes.Contains(data, []byte(target.imageKey)) != (expected == 1) {
				t.Fatalf("unexpected recipients %s", data)
			}
		default:
			t.Fatal("missing response")
		}
	}
	lookup(1)
	sender.blocks[target.user.ID] = true
	lookup(0)
	delete(sender.blocks, target.user.ID)
	target.blocks[sender.user.ID] = true
	lookup(0)
	delete(target.blocks, sender.user.ID)
	target.blockedBy[sender.user.ID] = true
	lookup(0)
	delete(target.blockedBy, sender.user.ID)
	target.expires = time.Now().Add(-time.Minute)
	lookup(0)
}

func TestPreviewLimitsDoNotSuppressAnAuthorizedOriginal(t *testing.T) {
	h, url := previewTestHub(t)
	h.imageCache = true
	author, reader := uuid.NewString(), uuid.NewString()
	source := previewSocket(t, h, url, author, strings.Repeat("1", 64), strings.Repeat("2", 64))
	target := previewSocket(t, h, url, reader, strings.Repeat("3", 64), strings.Repeat("4", 64))
	message := fixturePreview(reader, strings.Repeat("3", 64))
	if !validPreview(message) {
		t.Fatal("invalid fixture")
	}
	oversized := make([]byte, previewByteLimit+17)
	message.Preview.Thumbnails[message.Attachments[0].ID] = base64.StdEncoding.EncodeToString(oversized)
	if validPreview(message) {
		t.Fatal("oversized preview accepted")
	}
	write(t, source, message)
	frame := read(t, target)
	if frame["id"] != message.ID || frame["imagePreview"] != nil || len(frame["attachments"].([]any)) != 1 {
		t.Fatal(frame)
	}
	message = fixturePreview(reader, strings.Repeat("3", 64))
	write(t, source, message)
	frame = read(t, target)
	token := frame["attachments"].([]any)[0].(map[string]any)["grant"].(string)
	image, err := h.verifyImage(token, reader)
	if err != nil || time.Until(image.CopyExpires) > imageCopyLifetime || time.Until(image.CopyExpires) < 9*time.Minute {
		t.Fatal(image, err)
	}
	if _, err := h.verifyImage(token, uuid.NewString()); err == nil {
		t.Fatal("foreign reader")
	}
	block := blockChange{Actor: author, Target: reader, Blocked: true}
	if _, err := h.relationships.SetBlock(context.Background(), block); err != nil {
		t.Fatal(err)
	}
	if _, err := h.verifyImage(token, reader); err == nil {
		t.Fatal("blocked reader")
	}
}
