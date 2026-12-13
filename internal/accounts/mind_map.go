package accounts

import (
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/piperhex/remoteai-admin/internal/content"
	"github.com/piperhex/remoteai-admin/internal/platform"
)

var nodeKey = regexp.MustCompile(`^[A-Za-z0-9_-]{1,100}$`)
var mapAssetKey = regexp.MustCompile(`^[a-f0-9]{64}$`)

type mapFile struct {
	Hash string `json:"hash"`
	Name string `json:"name"`
	Size int64  `json:"size"`
	Mime string `json:"mime"`
}
type mapTopic struct {
	ID        string     `json:"id"`
	Topic     string     `json:"topic"`
	Expanded  *bool      `json:"expanded,omitempty"`
	Direction *int       `json:"direction,omitempty"`
	Children  []mapTopic `json:"children,omitempty"`
	Files     []mapFile  `json:"files,omitempty"`
}
type mapUpdate struct {
	Revision int64     `json:"revision"`
	Document *mapTopic `json:"document"`
	Device   string    `json:"device"`
	Have     []string  `json:"have"`
}

// MapContent is shared by the legacy workbook and the individually revisioned files.
type MapContent struct {
	Name     string              `json:"name"`
	Modified int64               `json:"modified"`
	Revision int64               `json:"revision"`
	Document *mapTopic           `gorm:"serializer:json;type:jsonb" json:"document"`
	Replicas map[string][]string `gorm:"serializer:json;type:jsonb" json:"replicas"`
}

type mapValidation struct {
	content.MindMapLimits
	ids, assets map[string]bool
}

func (v mapValidation) validateTopic(n *mapTopic, depth int) bool {
	if depth > 64 || len(v.ids) >= v.NodeLimit || v.ids[n.ID] || !nodeKey.MatchString(n.ID) || len(n.Topic) > 16384 ||
		(n.Direction != nil && (*n.Direction < 0 || *n.Direction > 1)) {
		return false
	}
	v.ids[n.ID] = true
	for _, f := range n.Files {
		if !mapAssetKey.MatchString(f.Hash) || f.Name == "" || len(f.Name) > 1024 || strings.ContainsAny(f.Name, "/\\\x00") ||
			len(f.Mime) > 128 || f.Size < 0 || f.Size > v.AttachmentMaxMiB*1024*1024 {
			return false
		}
		v.assets[f.Hash] = true
		if len(v.assets) > v.AttachmentLimit {
			return false
		}
	}
	for i := range n.Children {
		if !v.validateTopic(&n.Children[i], depth+1) {
			return false
		}
	}
	return true
}

func (s *service) mindMapLimits(c *gin.Context) (interface{}, error) {
	return content.ReadMindMapLimits(c.Request.Context(), s.deps)
}

// Existing workbooks and their inventories remain readable after a limit is lowered.
func (n *mapTopic) collectAssets(assets map[string]bool) {
	for _, file := range n.Files {
		assets[file.Hash] = true
	}
	for i := range n.Children {
		n.Children[i].collectAssets(assets)
	}
}

func (s *service) mindMap(c *gin.Context) (interface{}, error) {
	limits, err := content.ReadMindMapLimits(c.Request.Context(), s.deps)
	if err != nil {
		return nil, err
	}
	key := c.Param("id")
	var input mapChange
	var body any = &input
	if key == "" {
		body = &input.mapUpdate
	}
	decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, limits.RequestMaxKiB*1024))
	decoder.DisallowUnknownFields()
	check := mapValidation{limits, map[string]bool{}, map[string]bool{}}
	if decoder.Decode(body) != nil || decoder.Decode(new(interface{})) != io.EOF || !input.valid(key) ||
		input.Revision < 0 || len(input.Have) > limits.AttachmentLimit ||
		(input.Document != nil && !check.validateTopic(input.Document, 0)) {
		return nil, platform.NewError(400, "client.mindMap.invalid")
	}
	return s.exchangeMap(c, key, input, check.assets)
}

func (r *MapContent) updateReplicas(input mapUpdate, assets map[string]bool) {
	if r.Replicas == nil {
		r.Replicas = map[string][]string{}
	}
	for hash, devices := range r.Replicas {
		kept := devices[:0]
		for _, device := range devices {
			if assets[hash] && (input.Have == nil || device != input.Device) {
				kept = append(kept, device)
			}
		}
		if len(kept) == 0 {
			delete(r.Replicas, hash)
		} else {
			r.Replicas[hash] = kept
		}
	}
	seen := map[string]bool{}
	for _, hash := range input.Have {
		if assets[hash] && !seen[hash] && len(r.Replicas[hash]) < 64 {
			seen[hash] = true
			r.Replicas[hash] = append(r.Replicas[hash], input.Device)
		}
	}
}
