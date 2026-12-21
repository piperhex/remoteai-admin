package platform

import "time"

// LoungeImage describes one image authorized for the requesting viewer.
type LoungeImage struct {
	Owner, Device, ID string
	Size              int64
	CopyExpires       time.Time
}

func (c Config) LoungeImageStreams() bool {
	return c.Get("LOUNGE_IMAGE_STREAM_ENABLED", "true") == "true"
}

// Temporary copies use the same binary framing and cannot be enabled independently of that path.
func (c Config) LoungeImageCopies() bool {
	return c.LoungeImageStreams() && c.Get("LOUNGE_IMAGE_CACHE_ENABLED", "false") == "true"
}
