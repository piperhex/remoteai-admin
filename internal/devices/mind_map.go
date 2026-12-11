package devices

import (
	"errors"
	"regexp"

	"github.com/piperhex/remoteai-admin/internal/platform"
)

var mindMapID = regexp.MustCompile(`^mind-map-[0-9a-f]{64}$`)

// Mind map files are located exclusively among the authenticated account's devices.
func (g *ChatGateway) connectMindMap(client *peer, identity chatIdentity, frame platform.JSON) error {
	id, ok := frame["id"].(string)
	if !ok || !mindMapID.MatchString(id) {
		return errors.New("invalid mind map asset")
	}
	return g.sessions.pairAttachment(client, platform.JSON{"id": id, "owner": identity.owner, "fileId": id}, g.ice)
}
