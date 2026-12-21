package devices

import (
	"encoding/binary"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/piperhex/remoteai-admin/internal/platform"
)

const imageBlockBytes = 1024 * 1024

func imageRecordRange(record []byte) (uuid.UUID, int64, int64, error) {
	if !validBulkRecord(record) {
		return uuid.Nil, 0, 0, errors.New("invalid image record")
	}
	id := uuid.UUID(record[8:24])
	if uuid.UUID(record[24:40]) != id || uuid.UUID(record[40:56]) != id {
		return uuid.Nil, 0, 0, errors.New("invalid image stream")
	}
	block := int64(binary.BigEndian.Uint32(record[56:60]))
	offset := block*imageBlockBytes + int64(binary.BigEndian.Uint32(record[60:64]))
	return id, offset, offset + int64(binary.BigEndian.Uint32(record[64:68])), nil
}

// Authenticate the socket pair and the server-issued stream before charging the viewer.
// Returning a closure keeps queue/backpressure waits out of the global routing lock.
func (s *chatSessions) prepareImageRelay(client *peer, frame platform.JSON) (func(), error) {
	id, err := identifier(frame["sessionId"])
	if err != nil {
		return nil, err
	}
	pair := s.sessions[id]
	if pair == nil && s.lounge[client].images {
		return nil, nil // A cancelled peer can leave records in flight.
	}
	if pair == nil || pair.images == nil || pair.desktop != client || !pair.relay ||
		!client.binaryBulk.Load() || !pair.mobile.binaryBulk.Load() || s.deliver == nil {
		return nil, errors.New("unknown image pair")
	}
	record, _ := frame["payload"].([]byte)
	key, _, end, err := imageRecordRange(record)
	if err != nil {
		return nil, err
	}
	stream := pair.images.streams[key]
	if stream == nil {
		return nil, nil
	}
	now := time.Now()
	if end > stream.size || !stream.expires.After(now) || !s.lounge[client].identity.expires.After(now) ||
		!s.lounge[pair.mobile].identity.expires.After(now) {
		pair.finishImage(key, true)
		return nil, nil
	}
	delivery := relayDelivery{owner: pair.owner, sessionID: id, source: client, target: pair.mobile,
		traffic: &pair.traffic, fromDesktop: true, device: s.lounge[client].identity.device,
		sessionDone: stream.done, image: true}
	return func() { s.deliver(delivery, frame) }, nil
}

func (s *chatSessions) stopImageRelay(delivery relayDelivery) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pair := s.sessions[delivery.sessionID]
	if pair == nil || pair.images == nil {
		return
	}
	for key, stream := range pair.images.streams {
		if stream.done == delivery.sessionDone {
			pair.finishImage(key, true)
			return
		}
	}
}
