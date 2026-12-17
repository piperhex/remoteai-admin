package devices

import (
	"errors"
	"regexp"

	"github.com/piperhex/remoteai-admin/internal/platform"
)

const versionSuffix = "-[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}-[0-9a-f]{64}$"

var noteID = regexp.MustCompile("^note" + versionSuffix)
var boardID = regexp.MustCompile("^board" + versionSuffix)
var workbookID = regexp.MustCompile("^workbook" + versionSuffix)

// Scope discovery to the authenticated account. No persisted device inventory is needed.
func (g *ChatGateway) connectReplica(client *peer, identity chatIdentity, frame platform.JSON, pattern *regexp.Regexp) error {
	id, ok := frame["id"].(string)
	if !ok || !pattern.MatchString(id) || identity.owner == "" {
		return errors.New("invalid replica version")
	}
	return g.sessions.pairAttachment(client, platform.JSON{"id": id, "owner": identity.owner, "fileId": id}, g.ice)
}
