package devices

import (
	"strings"
	"testing"

	"github.com/piperhex/remoteai-admin/internal/platform"
)

func TestNoteTransferUsesOnlyAuthenticatedAccountAndVersion(t *testing.T) {
	sessions := newChatSessions(nil)
	gateway := &ChatGateway{sessions: sessions}
	viewer := joinAttachment(t, sessions, "alice")
	source := joinRecoveringAttachment(t, sessions, "alice")
	other := joinRecoveringAttachment(t, sessions, "bob")
	id := "note-7ad9e15e-f554-4120-9a72-dc8d33ba86c2-" + strings.Repeat("f", 64)
	for _, invalid := range []string{"bad", "mind-map-" + strings.Repeat("f", 64), id + "0", id[1:]} {
		if gateway.connectNote(viewer, loungeIdentity("alice"), platform.JSON{"id": invalid}) == nil {
			t.Fatal("invalid version accepted")
		}
	}
	ask := func() platform.JSON {
		t.Helper()
		frame := platform.JSON{"id": id, "owner": "bob", "device": "wrong", "type": "note-connect"}
		if err := gateway.connectNote(viewer, loungeIdentity("alice"), frame); err != nil {
			t.Fatal(err)
		}
		query := updateFrame(t, source)
		if query["fileId"] != id || len(other.queue) != 0 || query["type"] != "attachment-locate" {
			t.Fatal("invalid note lookup")
		}
		return query
	}
	if err := sessions.attachmentAvailable(source, platform.JSON{"id": ask()["id"], "available": false}); err != nil {
		t.Fatal(err)
	}
	if updateFrame(t, viewer)["type"] != "attachment-unavailable" {
		t.Fatal("no response when all replicas are offline")
	}
	if err := sessions.attachmentAvailable(source, platform.JSON{"id": ask()["id"], "available": true}); err != nil {
		t.Fatal(err)
	}
	left, right := updateFrame(t, source), updateFrame(t, viewer)
	if left["sessionId"] != right["sessionId"] || left["viewer"] != "alice" || right["fileId"] != id {
		t.Fatal("invalid note pair")
	}
}
