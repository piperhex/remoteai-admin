package devices

import (
	"strings"
	"testing"

	"github.com/piperhex/remoteai-admin/internal/platform"
)

func TestMindMapSearchStaysWithinAccountAndAssetNamespace(t *testing.T) {
	s := newChatSessions(nil)
	gateway := &ChatGateway{sessions: s}
	viewer := joinAttachment(t, s, "alice")
	source := joinRecoveringAttachment(t, s, "alice")
	outsider := joinRecoveringAttachment(t, s, "bob")
	if gateway.connectMindMap(viewer, loungeIdentity("alice"), platform.JSON{"id": "another-feature"}) == nil {
		t.Fatal("accepted foreign namespace")
	}
	id := "mind-map-" + strings.Repeat("a", 64)
	if err := gateway.connectMindMap(viewer, loungeIdentity("alice"), platform.JSON{"id": id, "owner": "bob"}); err != nil {
		t.Fatal(err)
	}
	query := updateFrame(t, source)
	if query["fileId"] != id || len(outsider.queue) != 0 {
		t.Fatal("lookup escaped the account")
	}
	if err := s.attachmentAvailable(source, platform.JSON{"id": query["id"], "available": true}); err != nil {
		t.Fatal(err)
	}
	left, right := updateFrame(t, source), updateFrame(t, viewer)
	if left["sessionId"] != right["sessionId"] || left["viewer"] != "alice" {
		t.Fatal("invalid encrypted pair")
	}
}
