package devices

import (
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/piperhex/remoteai-admin/internal/platform"
)

const imagePairIdle = 60 * time.Second
const imageStreamLifetime = 15 * time.Minute
const maxImageStreams = 8

// Only the encrypted transport is shared. Every read gets a freshly verified grant,
// unique stream ID, independent queue cancellation and a bounded lifetime.
type imageSession struct {
	streams   map[uuid.UUID]*imageStream
	idleSince time.Time
}

type imageStream struct {
	size    int64
	expires time.Time
	done    chan struct{}
}

func (s *chatSessions) imagePair(client, source *peer) *chatSession {
	for _, session := range s.sessions {
		if session.images != nil && session.mobile == client && session.desktop == source {
			return session
		}
	}
	return nil
}

// Only the original device can skip discovery. A different device must prove local
// availability on each new file even if it already served another cached image.
func (s *chatSessions) connectOriginalImage(client *peer, request platform.JSON, ice []platform.JSON) bool {
	size, ok := request["imageSize"].(int64)
	if !ok || size <= 0 || !s.lounge[client].images {
		return false
	}
	for source, info := range s.lounge {
		if source == client || !info.images || info.identity.owner != request["owner"] ||
			info.identity.device != request["device"] || source.closed.Load() || !info.identity.expires.After(time.Now()) {
			continue
		}
		// On the original socket an unavailable source is signalled over the new link.
		// A receiver can still request full cached-device discovery with its legacy retry.
		return s.connectImagePeer(client, source, request, ice)
	}
	return false
}

func (s *chatSessions) connectImagePeer(client, source *peer, request platform.JSON, ice []platform.JSON) bool {
	if pair := s.imagePair(client, source); pair != nil {
		s.bindImage(pair, request, nil, true)
		return true
	}
	if !s.attachmentSlot(client) || !s.attachmentSlot(source) {
		return false
	}
	session := &chatSession{id: uuid.NewString(), owner: s.lounge[client].identity.owner, desktop: source,
		mobile: client, started: time.Now(), relay: true, images: &imageSession{streams: map[uuid.UUID]*imageStream{}}}
	s.sessions[session.id] = session
	s.bindImage(session, request, ice, false)
	return true
}

func (s *chatSessions) bindImage(pair *chatSession, request platform.JSON, ice []platform.JSON, reused bool) {
	size, ok := request["imageSize"].(int64)
	if !ok || size <= 0 || len(pair.images.streams) >= maxImageStreams {
		pair.mobile.send(platform.JSON{"type": "attachment-unavailable", "id": request["id"]}, nil)
		return
	}
	stream := uuid.New()
	pair.images.streams[stream] = &imageStream{size: size, done: make(chan struct{}),
		expires: time.Now().Add(imageStreamLifetime)}
	viewer, source := s.lounge[pair.mobile], s.lounge[pair.desktop]
	expires := minExpiry(viewer.identity.expires, source.identity.expires)
	send := func(target *peer, key string, desktop bool) {
		frame := loungePair(pair.id, key, desktop, loungePairOptions{expires, ice})
		frame["type"], frame["id"], frame["streamId"] = "attachment-peer", request["id"], stream.String()
		frame["viewer"], frame["fileId"], frame["imageSize"] = viewer.identity.owner, request["fileId"], size
		frame["imageStreamV1"], frame["reused"] = true, reused
		if reused {
			delete(frame, "iceServers")
		}
		target.send(frame, nil)
	}
	send(pair.desktop, viewer.key, true)
	send(pair.mobile, source.key, false)
}

func (pair *chatSession) releaseImage(client *peer, message platform.JSON) error {
	id, _ := message["streamId"].(string)
	stream, err := uuid.Parse(id)
	if err != nil || pair.images == nil || client != pair.mobile {
		return errors.New("invalid image release")
	}
	pair.finishImage(stream, false)
	return nil
}

func (pair *chatSession) finishImage(id uuid.UUID, failed bool) {
	stream := pair.images.streams[id]
	if stream == nil {
		return
	}
	close(stream.done)
	delete(pair.images.streams, id)
	pair.images.idleSince = time.Now()
	notifyBulkQueues()
	frame := platform.JSON{"type": "attachment-release", "sessionId": pair.id, "streamId": id.String()}
	pair.desktop.send(frame, nil)
	if failed {
		pair.mobile.send(frame, nil)
	}
}

func (s *chatSessions) removeSession(pair *chatSession) {
	delete(s.sessions, pair.id)
	if pair.images != nil {
		for _, stream := range pair.images.streams {
			close(stream.done)
		}
		notifyBulkQueues()
	}
}

func (s *chatSessions) evictImagePair(pair *chatSession) {
	s.removeSession(pair)
	frame := platform.JSON{"type": "peer-close", "sessionId": pair.id}
	pair.desktop.send(frame, nil)
	pair.mobile.send(frame, nil)
}

// Warm links never displace a new attachment or an active transfer.
func (s *chatSessions) attachmentSlot(client *peer) bool {
	if s.attachmentCount(client) < maxLoungeDevices {
		return true
	}
	var oldest *chatSession
	for _, pair := range s.sessions {
		if pair.images == nil || len(pair.images.streams) != 0 || (pair.desktop != client && pair.mobile != client) {
			continue
		}
		if oldest == nil || pair.images.idleSince.Before(oldest.images.idleSince) {
			oldest = pair
		}
	}
	if oldest == nil {
		return false
	}
	s.evictImagePair(oldest)
	return true
}

func (s *chatSessions) pruneImages(now time.Time) {
	for _, pair := range s.sessions {
		if pair.images == nil {
			continue
		}
		for id, stream := range pair.images.streams {
			if !stream.expires.After(now) {
				pair.finishImage(id, true)
			}
		}
		if len(pair.images.streams) == 0 && now.Sub(pair.images.idleSince) >= imagePairIdle {
			s.evictImagePair(pair)
		}
	}
}
