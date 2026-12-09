package mailbox

import (
	"container/list"
	"sync"
)

const (
	dateBlockSize = 256
	maxDateBlocks = 1024
)

type dateBlockKey struct {
	account, folder string
	validity, block uint32
}

type dateBlock struct {
	key     dateBlockKey
	present [dateBlockSize / 64]uint64
	seconds [dateBlockSize]int64
}

// Message dates are immutable within a UIDVALIDITY. Reusing them preserves progress when an IMAP deadline
// interrupts a dense date window and avoids rereading overlapping days on the next page.
type dateFacts struct {
	mu     sync.Mutex
	blocks map[dateBlockKey]*list.Element
	recent list.List
}

func (f *dateFacts) block(key orderKey, uid uint32, create bool) *dateBlock {
	bk := dateBlockKey{key.account, key.folder, key.validity, uid / dateBlockSize}
	if element := f.blocks[bk]; element != nil {
		f.recent.MoveToFront(element)
		return element.Value.(*dateBlock)
	}
	if !create {
		return nil
	}
	if f.blocks == nil {
		f.blocks = make(map[dateBlockKey]*list.Element)
	}
	if len(f.blocks) == maxDateBlocks {
		old := f.recent.Back()
		delete(f.blocks, old.Value.(*dateBlock).key)
		f.recent.Remove(old)
	}
	b := &dateBlock{key: bk}
	f.blocks[bk] = f.recent.PushFront(b)
	return b
}

func (f *dateFacts) lookup(key orderKey, ids []uint32) (known []datedUID, missing []uint32) {
	if key.validity == 0 {
		return nil, ids
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, uid := range ids {
		b, i := f.block(key, uid, false), uid%dateBlockSize
		if b != nil && b.present[i/64]&(uint64(1)<<(i%64)) != 0 {
			known = append(known, datedUID{uid, b.seconds[i]})
		} else {
			missing = append(missing, uid)
		}
	}
	return known, missing
}

func (f *dateFacts) remember(key orderKey, rows []datedUID) {
	if key.validity == 0 {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, row := range rows {
		b, i := f.block(key, row.uid, true), row.uid%dateBlockSize
		b.present[i/64] |= uint64(1) << (i % 64)
		b.seconds[i] = row.seconds
	}
}
