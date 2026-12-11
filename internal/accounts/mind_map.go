package accounts

import (
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"regexp"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/piperhex/remoteai-admin/internal/platform"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const mapBodyLimit = 512 * 1024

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
type mapRow struct {
	OwnerID  string              `gorm:"primaryKey" json:"-"`
	Revision int64               `json:"revision"`
	Document *mapTopic           `gorm:"serializer:json;type:jsonb" json:"document"`
	Replicas map[string][]string `gorm:"serializer:json;type:jsonb" json:"replicas"`
}

func (mapRow) TableName() string { return "mind_maps" }

func validateTopic(n *mapTopic, ids, assets map[string]bool, depth int) bool {
	if depth > 64 || len(ids) >= 4000 || ids[n.ID] || !nodeKey.MatchString(n.ID) || len(n.Topic) > 16384 ||
		(n.Direction != nil && (*n.Direction < 0 || *n.Direction > 1)) {
		return false
	}
	ids[n.ID] = true
	for _, f := range n.Files {
		if !mapAssetKey.MatchString(f.Hash) || f.Name == "" || len(f.Name) > 1024 || strings.ContainsAny(f.Name, "/\\\x00") ||
			len(f.Mime) > 128 || f.Size < 0 || f.Size > 16*1024*1024 {
			return false
		}
		assets[f.Hash] = true
		if len(assets) > 256 {
			return false
		}
	}
	for i := range n.Children {
		if !validateTopic(&n.Children[i], ids, assets, depth+1) {
			return false
		}
	}
	return true
}
func (s *service) mindMap(c *gin.Context) (interface{}, error) {
	var input mapUpdate
	decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, mapBodyLimit))
	decoder.DisallowUnknownFields()
	assets := map[string]bool{}
	if decoder.Decode(&input) != nil || decoder.Decode(new(interface{})) != io.EOF || !nodeKey.MatchString(input.Device) ||
		input.Revision < 0 || len(input.Have) > 256 ||
		(input.Document != nil && !validateTopic(input.Document, map[string]bool{}, assets, 0)) {
		return nil, platform.NewError(400, "client.mindMap.invalid")
	}
	row := mapRow{OwnerID: platform.User(c).ID, Replicas: map[string][]string{}}
	conflict := false
	err := s.deps.DB.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row).Error; err != nil {
			return err
		}
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&row, "owner_id = ?", row.OwnerID).Error; err != nil {
			return err
		}
		if input.Document != nil && !reflect.DeepEqual(input.Document, row.Document) {
			if input.Revision != row.Revision {
				conflict = true
				return nil
			}
			row.Document = input.Document
			row.Revision++
		}
		if row.Document != nil && input.Document == nil {
			validateTopic(row.Document, map[string]bool{}, assets, 0)
		}
		row.updateReplicas(input, assets)
		return tx.Save(&row).Error
	})
	return gin.H{"revision": row.Revision, "document": row.Document, "replicas": row.Replicas, "conflict": conflict}, err
}

func (r *mapRow) updateReplicas(input mapUpdate, assets map[string]bool) {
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
