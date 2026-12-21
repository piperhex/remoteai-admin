package lounge

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	shuffle "math/rand/v2"
	"strings"

	"github.com/google/uuid"
)

const maxImageTargets = 64
const previewByteLimit = 12 * 1024
const previewTagBytes = 16

// The hub never receives a decryption key. The public key is scoped to this live
// connection and each destination gets only its own wrapped message key.
type imagePreview struct {
	Nonce      string            `json:"nonce"`
	Boxes      map[string]string `json:"boxes"`
	Thumbnails map[string]string `json:"thumbnails"`
}

func imagePublicKey(key string) string {
	if len(key) != 64 || strings.ToLower(key) != key {
		return ""
	}
	if _, err := hex.DecodeString(key); err != nil {
		return ""
	}
	return key
}

func (client *peer) previewKey(group bool) string {
	if group {
		return client.groupImageKey
	}
	return client.imageKey
}

// Keep a private, stable set of unowned public keys per requesting connection. The group response
// has fixed cardinality and never identifies accounts, discloses the moderator count, or reuses
// direct-message keys. Generate padding outside the global lock on the socket's sole read loop.
func (client *peer) prepareImagePadding() bool {
	for len(client.imagePadding) < maxImageTargets {
		key, err := ecdh.X25519().GenerateKey(rand.Reader)
		if err != nil {
			return false
		}
		client.imagePadding = append(client.imagePadding, hex.EncodeToString(key.PublicKey().Bytes()))
	}
	return true
}

func (h *hub) sendImageTargets(sender *peer, input incoming) {
	group := input.To == ""
	if sender.previewKey(group) == "" || (group && !sender.prepareImagePadding()) {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.activeLocked(sender) {
		return
	}
	keys := make([]string, 0, maxImageTargets)
	add := func(target *peer) {
		key := target.previewKey(group)
		if key == "" || target.user.ID == sender.user.ID || !h.activeLocked(target) ||
			target.blocks[sender.user.ID] || target.blockedBy[sender.user.ID] ||
			sender.blocks[target.user.ID] || sender.blockedBy[target.user.ID] {
			return
		}
		keys = append(keys, key)
	}
	if group {
		for target := range h.clients {
			add(target)
			if len(keys) == maxImageTargets {
				break
			}
		}
		keys = append(keys, sender.imagePadding[len(keys):]...)
		shuffle.Shuffle(len(keys), func(i, j int) { keys[i], keys[j] = keys[j], keys[i] })
	} else if validImageAudience(sender, input.To) {
		for target := range h.clientsByUser[input.To] {
			if target.direct && target.receipts {
				add(target)
			}
			if len(keys) == maxImageTargets {
				break
			}
		}
	}
	frame, err := json.Marshal(map[string]any{"type": "image-targets", "id": input.ID, "keys": keys})
	if err == nil {
		sender.enqueue(frame)
	}
}

func validImageAudience(sender *peer, id string) bool {
	parsed, err := uuid.Parse(id)
	return err == nil && parsed.String() == id && sender.direct && sender.receipts &&
		id != sender.user.ID && !sender.blocks[id] && sender.canContact(id)
}

func previewBytes(data string, min, max int) bool {
	if len(data) > base64.StdEncoding.EncodedLen(max) || strings.ContainsAny(data, "\r\n") {
		return false
	}
	bytes, err := base64.StdEncoding.Strict().DecodeString(data)
	return err == nil && len(bytes) >= min && len(bytes) <= max
}

func validPreview(input incoming) bool {
	p := input.Preview
	if p == nil || len(p.Boxes) == 0 || len(p.Boxes) > maxImageTargets ||
		len(p.Thumbnails) > maxAttachments || !previewBytes(p.Nonce, 24, 24) {
		return false
	}
	images := make(map[string]bool)
	for _, file := range input.Attachments {
		if file.Kind == "image" {
			images[file.ID] = true
		}
	}
	if len(images) == 0 {
		return false
	}
	for key, box := range p.Boxes {
		if imagePublicKey(key) == "" || !previewBytes(box, 32+previewTagBytes, 32+previewTagBytes) {
			return false
		}
	}
	for id, data := range p.Thumbnails {
		if !images[id] || !previewBytes(data, previewTagBytes+1, previewByteLimit+previewTagBytes) {
			return false
		}
	}
	return true
}

func (frames messageFrames) withPreview(target, sender *peer, p *imagePreview, group bool) []byte {
	data := frames.forPeer(target)
	to, from := target.previewKey(group), sender.previewKey(group)
	if p == nil || from == "" || to == "" || p.Boxes[to] == "" || sender.user.ID == target.user.ID ||
		target.blocks[sender.user.ID] || sender.blockedBy[target.user.ID] ||
		target.blockedBy[sender.user.ID] || sender.blocks[target.user.ID] {
		return data
	}
	extra, err := json.Marshal(map[string]any{"imagePreview": map[string]any{
		"senderKey": from, "nonce": p.Nonce, "box": p.Boxes[to], "thumbnails": p.Thumbnails,
	}})
	if err != nil || len(data)+len(extra) > maxFrameBytes {
		return data
	}
	// Both fragments are complete, nonempty objects encoded above. Never mutate shared fan-out bytes.
	result := make([]byte, 0, len(data)+len(extra))
	result = append(result, data[:len(data)-1]...)
	result = append(result, ',')
	return append(result, extra[1:]...)
}
