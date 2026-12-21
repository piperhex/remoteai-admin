package platform

import "testing"

func TestLoungeImageFeatures(t *testing.T) {
	for _, tc := range []struct {
		name            string
		config          Config
		streams, copies bool
	}{
		{"default", Config{}, true, false},
		{"explicit copy opt in", Config{"LOUNGE_IMAGE_CACHE_ENABLED": "true"}, true, true},
		{"rollback disables both", Config{
			"LOUNGE_IMAGE_STREAM_ENABLED": "false", "LOUNGE_IMAGE_CACHE_ENABLED": "true",
		}, false, false},
		{"invalid cache value", Config{"LOUNGE_IMAGE_CACHE_ENABLED": "enabled"}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.config.LoungeImageStreams() != tc.streams || tc.config.LoungeImageCopies() != tc.copies {
				t.Fatalf("unexpected stream or temporary copy settings for %v", tc.config)
			}
		})
	}
}
