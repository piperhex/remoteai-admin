package devices

import (
	"strings"
	"testing"

	"github.com/piperhex/remoteai-admin/internal/platform"
)

func TestNoteTransferUsesOnlyAuthenticatedAccountAndVersion(t *testing.T) {
	checkReplicaTransfer(t, "note", "board")
}

func TestBoardTransferUsesOnlyAuthenticatedAccountAndVersion(t *testing.T) {
	checkReplicaTransfer(t, "board", "note")
}

func TestWorkbookTransferUsesOnlyAuthenticatedAccountAndVersion(t *testing.T) {
	checkReplicaTransfer(t, "workbook", "board")
}

func checkReplicaTransfer(t *testing.T, kind, foreign string) {
	t.Helper()
	sessions := newChatSessions(nil)
	gateway := &ChatGateway{sessions: sessions}
	viewer := joinAttachment(t, sessions, "alice")
	source := joinRecoveringAttachment(t, sessions, "alice")
	other := joinRecoveringAttachment(t, sessions, "bob")
	identity := loungeIdentity("alice")
	state := &chatConnection{identity: &identity}
	connect := func(id string) error {
		request := platform.JSON{"id": id, "owner": "bob", "device": "wrong", "type": kind + "-connect"}
		return gateway.receive(viewer, state, request, 128)
	}
	id := kind + "-7ad9e15e-f554-4120-9a72-dc8d33ba86c2-" + strings.Repeat("f", 64)
	for _, invalid := range []string{"bad", "mind-map-" + strings.Repeat("f", 64), id + "0", id[1:], foreign + id[len(kind):]} {
		if connect(invalid) == nil {
			t.Fatal("invalid version accepted")
		}
	}
	ask := func() platform.JSON {
		t.Helper()
		if err := connect(id); err != nil {
			t.Fatal(err)
		}
		query := updateFrame(t, source)
		if query["fileId"] != id || len(other.queue) != 0 || query["type"] != "attachment-locate" {
			t.Fatal("invalid replica lookup")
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
		t.Fatal("invalid replica pair")
	}
}

func TestDocumentReplicasAreNotLoungeAttachments(t *testing.T) {
	for _, kind := range []string{"board", "note", "workbook"} {
		id := kind + "-7ad9e15e-f554-4120-9a72-dc8d33ba86c2-" + strings.Repeat("f", 64)
		deps := &platform.Dependencies{LoungeAttachment: func(string, string) (string, string, string, error) {
			return "bob", "runtime-device", id, nil
		}}
		gateway := &ChatGateway{service: &Service{deps: deps}, sessions: newChatSessions(nil)}
		viewer := joinAttachment(t, gateway.sessions, "alice")
		source := joinRecoveringAttachment(t, gateway.sessions, "bob")
		frame := platform.JSON{"id": "attachment-request", "grant": "fixture"}
		if err := gateway.connectAttachment(viewer, loungeIdentity("alice"), frame); err != nil {
			t.Fatal(err)
		}
		if updateFrame(t, viewer)["reason"] != "grant" || len(source.queue) != 0 {
			t.Fatal("public grant exposed replica")
		}
	}
}
