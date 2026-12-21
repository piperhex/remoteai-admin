package devices

import (
	"crypto/sha256"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/piperhex/remoteai-admin/internal/platform"
)

const copyPrefix = "image-copy-"

func isImageCopyFrame(frame platform.JSON) bool {
	switch frame["type"] {
	case "image-copy-put", "image-copy-get", "image-copy-cancel":
		return true
	case "bulk":
		id, _ := frame["sessionId"].(string)
		return strings.HasPrefix(id, copyPrefix)
	}
	return false
}

func (g *ChatGateway) handleImageCopy(client *peer, identity chatIdentity, frame platform.JSON) error {
	g.sessions.mu.Lock()
	info, found := g.sessions.lounge[client]
	g.sessions.mu.Unlock()
	if !found || !info.images || !info.attachments || !client.binaryBulk.Load() ||
		!info.identity.expires.After(time.Now()) {
		return errors.New("invalid image copy socket")
	}
	cache := g.imageCopies
	if frame["type"] == "bulk" {
		session, _ := frame["sessionId"].(string)
		id, err := uuid.Parse(strings.TrimPrefix(session, copyPrefix))
		bytes, _ := frame["payload"].([]byte)
		if cache != nil && err == nil {
			cache.append(client, id, bytes)
		}
		return nil
	}
	raw, _ := frame["id"].(string)
	request, err := uuid.Parse(raw)
	if err != nil || request.String() != raw {
		return errors.New("invalid image copy request")
	}
	reader := copyReadID{client, request}
	if frame["type"] == "image-copy-cancel" {
		if cache != nil {
			cache.cancel(reader, nil)
		}
		return nil
	}
	access, ok := g.copyAccess(frame, identity.owner)
	if frame["type"] == "image-copy-put" {
		ok = ok && access.image.Owner == identity.owner && access.image.Device == identity.device &&
			access.id == request && cache.begin(client, access, time.Now())
		client.send(platform.JSON{"type": "image-copy-ready", "id": raw, "accepted": ok}, nil)
		return nil
	}
	if !ok || !g.sendImageCopy(reader, access, identity) {
		client.send(platform.JSON{"type": "image-copy-missing", "id": raw}, nil)
	}
	return nil
}

// Perform the same audience, block list and deletion-generation check on every
// download, including after the original device disconnects.
func (g *ChatGateway) copyAccess(frame platform.JSON, viewer string) (copyAccess, bool) {
	id, _ := frame["copyId"].(string)
	grant, _ := frame["grant"].(string)
	key, err := uuid.Parse(id)
	verify := g.service.deps.LoungeImage
	if err != nil || key.String() != id || g.imageCopies == nil || grant == "" || len(grant) > 8192 || verify == nil {
		return copyAccess{}, false
	}
	image, err := verify(grant, viewer)
	if err != nil || !image.CopyExpires.After(time.Now()) {
		return copyAccess{}, false
	}
	return copyAccess{key, sha256.Sum256([]byte(grant)), image}, true
}

func (g *ChatGateway) sendImageCopy(reader copyReadID, access copyAccess, identity chatIdentity) bool {
	records, read := g.imageCopies.open(reader, access, identity.expires)
	if read == nil {
		return false
	}
	stop := func() { g.imageCopies.cancel(reader, read) }
	session := copyPrefix + reader.request.String()
	delivery := relayDelivery{owner: identity.owner, device: access.image.Device, sessionID: session,
		source: reader.client, target: reader.client, traffic: &sessionTraffic{}, fromDesktop: true,
		image: true, sessionDone: read.done, stopImageCopy: stop}
	// Bounded per-reader work. Keep the socket reader free for cancel, renewal and live transfers.
	go func() {
		for _, record := range records {
			if channelClosed(read.done) || !read.expires.After(time.Now()) || reader.client.closed.Load() {
				stop()
				return
			}
			g.sessions.deliver(delivery, platform.JSON{"type": "bulk", "sessionId": session, "payload": record})
		}
		// The receiver's completion/cancel frame fences any remaining queued records.
	}()
	return true
}
