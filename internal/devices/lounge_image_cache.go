package devices

import (
	"crypto/sha256"
	"encoding/binary"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/piperhex/remoteai-admin/internal/platform"
)

const (
	maxImageCopySize  = 2 << 20
	maxCopyUserBytes  = 8 << 20
	maxCopyBytes      = 64 << 20
	maxUserCopies     = 12
	maxCopies         = 512
	maxCopyReaders    = 3
	maxTotalReaders   = 64
	copyUploadTimeout = 30 * time.Second
	copyReadTimeout   = time.Minute
)

// This optional process-local buffer holds opaque records only. The signed absolute
// expiry cannot be refreshed by downloading or resubmitting an existing grant.
type imageCopyCache struct {
	mu     sync.Mutex
	copies map[uuid.UUID]*imageCopy
	reads  map[copyReadID]*copyRead
}

type imageCopy struct {
	source                      *peer
	owner                       string
	grant                       [sha256.Size]byte
	size, received, reservation int64
	expires, deadline           time.Time
	records                     [][]byte
}

type copyReadID struct {
	client  *peer
	request uuid.UUID
}

type copyRead struct {
	done    chan struct{}
	expires time.Time
}

type copyAccess struct {
	id    uuid.UUID
	grant [sha256.Size]byte
	image platform.LoungeImage
}

func newImageCopyCache() *imageCopyCache {
	return &imageCopyCache{copies: map[uuid.UUID]*imageCopy{}, reads: map[copyReadID]*copyRead{}}
}

func copyRecordLimit(size int64) int64 {
	return size/(bulkRecordLimit/2) + 4
}

func (cache *imageCopyCache) begin(source *peer, access copyAccess, now time.Time) bool {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	image := access.image
	if image.Size <= 0 || image.Size > maxImageCopySize || !image.CopyExpires.After(now) ||
		cache.copies[access.id] != nil || source.closed.Load() || len(cache.copies) >= maxCopies {
		return false
	}
	reserved := image.Size + copyRecordLimit(image.Size)*(bulkRecordHeader+bulkRecordTag)
	total, owned, count := reserved, reserved, 1
	for _, value := range cache.copies {
		total += value.reservation
		if value.owner == image.Owner {
			owned += value.reservation
			count++
		}
	}
	if total > maxCopyBytes || owned > maxCopyUserBytes || count > maxUserCopies {
		return false
	}
	cache.copies[access.id] = &imageCopy{source: source, owner: image.Owner, grant: access.grant,
		size: image.Size, reservation: reserved, expires: image.CopyExpires, deadline: now.Add(copyUploadTimeout)}
	return true
}

func (cache *imageCopyCache) append(source *peer, id uuid.UUID, record []byte) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	value := cache.copies[id]
	if value == nil || value.source != source {
		return
	}
	now := time.Now()
	stream, offset, end, err := imageRecordRange(record)
	if err != nil || !now.Before(value.deadline) || !now.Before(value.expires) || stream != id ||
		offset != value.received || end > value.size || int64(len(value.records)) >= copyRecordLimit(value.size) ||
		int(binary.BigEndian.Uint32(record[68:72])) != len(value.records)+1 {
		delete(cache.copies, id)
		return
	}
	// Do not retain a larger socket frame buffer or a reference to the sender after completion.
	value.records = append(value.records, append([]byte(nil), record...))
	value.received = end
	if end == value.size {
		value.source = nil
	}
}

func (cache *imageCopyCache) open(reader copyReadID, access copyAccess, expires time.Time) ([][]byte, *copyRead) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	value := cache.copies[access.id]
	now := time.Now()
	if value == nil || value.source != nil || value.grant != access.grant || !value.expires.After(now) ||
		!expires.After(now) || len(cache.reads) >= maxTotalReaders || cache.reads[reader] != nil {
		return nil, nil
	}
	count := 0
	for id := range cache.reads {
		if id.client == reader.client {
			count++
		}
	}
	if count >= maxCopyReaders {
		return nil, nil
	}
	read := &copyRead{done: make(chan struct{}),
		expires: minExpiry(expires, minExpiry(value.expires, now.Add(copyReadTimeout)))}
	cache.reads[reader] = read
	return value.records, read
}

func (cache *imageCopyCache) cancel(id copyReadID, expected *copyRead) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if read := cache.reads[id]; read != nil && (expected == nil || read == expected) {
		cache.stop(id, read)
	}
}

func (cache *imageCopyCache) stop(id copyReadID, read *copyRead) {
	delete(cache.reads, id)
	close(read.done)
	notifyBulkQueues()
}

func (cache *imageCopyCache) disconnect(client *peer) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	for key, copy := range cache.copies {
		if copy.source == client {
			delete(cache.copies, key)
		}
	}
	for id, read := range cache.reads {
		if id.client == client {
			cache.stop(id, read)
		}
	}
}

func (cache *imageCopyCache) prune(now time.Time) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	for key, copy := range cache.copies {
		if !copy.expires.After(now) || (copy.source != nil && !copy.deadline.After(now)) {
			delete(cache.copies, key)
		}
	}
	for id, read := range cache.reads {
		if !read.expires.After(now) {
			cache.stop(id, read)
		}
	}
}
