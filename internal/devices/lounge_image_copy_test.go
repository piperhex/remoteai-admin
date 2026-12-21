package devices

import (
	"bytes"
	"crypto/sha256"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/piperhex/remoteai-admin/internal/platform"
)

func TestCopyNeedsExplicitOptInBoundDeviceAndFreshViewerGrant(t *testing.T) {
	g, file := imageTestGateway()
	source := imageSocket(t, g.sessions, "author", true)
	viewer := imageSocket(t, g.sessions, "reader", true)
	id := uuid.New()
	put := platform.JSON{"type": "image-copy-put", "grant": "grant", "id": id.String(), "copyId": id.String()}
	author := loungeIdentity("author")
	offer := func(identity chatIdentity, accepted bool) {
		t.Helper()
		if err := g.handleImageCopy(source, identity, put); err != nil {
			t.Fatal(err)
		}
		if frame := updateFrame(t, source); frame["type"] != "image-copy-ready" || frame["accepted"] != accepted {
			t.Fatal(frame)
		}
	}
	offer(author, false)
	g.imageCopies = newImageCopyCache()
	other := author
	other.device = "different"
	offer(other, false)
	offer(loungeIdentity("reader"), false)
	offer(author, true)
	offer(author, false)
	get := platform.JSON{"type": "image-copy-get", "grant": "grant", "id": uuid.NewString(), "copyId": id.String()}
	read := func(identity chatIdentity, missing bool) {
		t.Helper()
		if err := g.handleImageCopy(viewer, identity, get); err != nil {
			t.Fatal(err)
		}
		if missing && updateFrame(t, viewer)["type"] != "image-copy-missing" {
			t.Fatal("copy authorization bypassed")
		}
	}
	reader := loungeIdentity("reader")
	read(reader, true)
	record := imageTestRecord(id, 0, int(file.Size), 1)
	payload := platform.JSON{"type": "bulk", "sessionId": copyPrefix + id.String(), "payload": record}
	if err := g.handleImageCopy(viewer, reader, payload); err != nil {
		t.Fatal(err)
	}
	read(reader, true)
	if err := g.handleImageCopy(source, author, payload); err != nil {
		t.Fatal(err)
	}
	g.imageCopies.disconnect(source)
	read(loungeIdentity("other"), true)
	get["grant"] = "revoked"
	read(reader, true)
	get["grant"] = "grant"
	type result struct {
		delivery relayDelivery
		payload  []byte
	}
	out := make(chan result, 1)
	g.sessions.deliver = func(d relayDelivery, frame platform.JSON) { out <- result{d, frame["payload"].([]byte)} }
	read(reader, false)
	select {
	case frame := <-out:
		d := frame.delivery
		if d.owner != "reader" || d.target != viewer || !d.image || d.device != file.Device || d.stopImageCopy == nil ||
			!bytes.Equal(frame.payload, record) || d.sessionID != copyPrefix+get["id"].(string) {
			t.Fatal("invalid metered copy")
		}
		cancel := platform.JSON{"type": "image-copy-cancel", "id": get["id"]}
		if err := g.handleImageCopy(viewer, reader, cancel); err != nil || !channelClosed(d.sessionDone) {
			t.Fatal("cancel left a live copy read", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("offline copy not returned")
	}
	g.imageCopies.prune(file.CopyExpires)
	read(reader, true)
}

func TestPartialAndMalformedCopiesAreNeverRetained(t *testing.T) {
	for _, mode := range []string{"gap", "stream", "sequence", "overrun", "timeout", "disconnect", "incomplete"} {
		t.Run(mode, func(t *testing.T) {
			cache := newImageCopyCache()
			client := queuedPeer()
			id := uuid.New()
			now := time.Now()
			grant := copyAccess{id: id, image: platform.LoungeImage{
				Owner: "author", Size: 1024, CopyExpires: now.Add(time.Minute)}}
			if !cache.begin(client, grant, now) {
				t.Fatal("offer rejected")
			}
			cache.append(client, id, imageTestRecord(id, 0, 512, 1))
			switch mode {
			case "gap":
				cache.append(client, id, imageTestRecord(id, 513, 1, 2))
			case "stream":
				cache.append(client, id, imageTestRecord(uuid.New(), 512, 512, 2))
			case "sequence":
				cache.append(client, id, imageTestRecord(id, 512, 512, 3))
			case "overrun":
				cache.append(client, id, imageTestRecord(id, 512, 513, 2))
			case "timeout":
				cache.prune(now.Add(copyUploadTimeout))
			case "disconnect":
				cache.disconnect(client)
			case "incomplete":
				if _, r := cache.open(copyReadID{client, uuid.New()}, grant, now.Add(time.Minute)); r != nil {
					t.Fatal("partial read allowed")
				}
				cache.prune(now.Add(time.Minute))
			}
			if len(cache.copies) != 0 {
				t.Fatal("retained invalid copy")
			}
		})
	}
}

func TestImageCopyStorageAndReaderBudgets(t *testing.T) {
	cache := newImageCopyCache()
	client := queuedPeer()
	now := time.Now()
	expires := now.Add(10 * time.Minute)
	access := copyAccess{id: uuid.New(), image: platform.LoungeImage{
		Owner: "author", Size: maxImageCopySize + 1, CopyExpires: expires}}
	if cache.begin(client, access, now) {
		t.Fatal("oversize allowed")
	}
	access.image.Size = 1
	if cache.begin(client, access, expires) {
		t.Fatal("expired offer allowed")
	}
	for range maxUserCopies {
		access.id = uuid.New()
		if !cache.begin(client, access, now) {
			t.Fatal("missing capacity")
		}
		cache.append(client, access.id, imageTestRecord(access.id, 0, 1, 1))
	}
	extra := access
	extra.id = uuid.New()
	if cache.begin(client, extra, now) {
		t.Fatal("user count ignored")
	}
	extra.image.Owner = "another"
	extra.image.Size = maxImageCopySize
	for range 3 {
		extra.id = uuid.New()
		if !cache.begin(client, extra, now) {
			t.Fatal("other user's capacity missing")
		}
	}
	extra.id = uuid.New()
	if cache.begin(client, extra, now) {
		t.Fatal("overhead not reserved")
	}
	wrong := access
	wrong.grant = sha256.Sum256([]byte("another token"))
	if _, r := cache.open(copyReadID{client, uuid.New()}, wrong, expires); r != nil {
		t.Fatal("reused a different token")
	}
	var reads []*copyRead
	for range maxCopyReaders {
		_, r := cache.open(copyReadID{client, uuid.New()}, access, expires)
		if r == nil {
			t.Fatal("reader missing")
		}
		reads = append(reads, r)
	}
	if _, r := cache.open(copyReadID{client, uuid.New()}, access, expires); r != nil {
		t.Fatal("reader count ignored")
	}
	cache.prune(expires)
	for _, r := range reads {
		if !channelClosed(r.done) {
			t.Fatal("expired read not cancelled")
		}
	}
	if len(cache.reads)+len(cache.copies) != 0 {
		t.Fatal("cache not empty")
	}
}
