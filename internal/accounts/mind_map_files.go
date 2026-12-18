package accounts

import (
	"errors"
	"reflect"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/piperhex/remoteai-admin/internal/platform"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const legacyMapID = "main"

type mapRow struct {
	OwnerID string `gorm:"primaryKey"`
	MapContent
}

func (mapRow) TableName() string { return "mind_maps" }

type mapFileRow struct {
	OwnerID string `gorm:"primaryKey"`
	FileID  string `gorm:"primaryKey"`
	MapContent
}

func (mapFileRow) TableName() string { return "mind_map_files" }

type mapEntry struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Modified int64  `json:"modified"`
	Revision int64  `json:"revision"`
}

type mapChange struct {
	mapUpdate
	Name    *string `json:"name"`
	Deleted bool    `json:"deleted"`
}

func (change mapChange) valid(id string) bool {
	if id != "" && id != legacyMapID {
		key, err := uuid.Parse(id)
		if err != nil || key.String() != id || key == uuid.Nil {
			return false
		}
	}
	if !nodeKey.MatchString(change.Device) || change.Deleted && (change.Document != nil || change.Name != nil) {
		return false
	}
	if change.Name == nil {
		return true
	}
	name := *change.Name
	return strings.TrimSpace(name) != "" && strings.TrimSpace(name) == name &&
		utf8.RuneCountInString(name) <= 128 && strings.IndexFunc(name, unicode.IsControl) < 0
}

// Listing never transfers workbook data, attachment inventories or other users' metadata.
func (s *service) listMaps(c *gin.Context) (interface{}, error) {
	owner := platform.User(c).ID
	files := []mapEntry{}
	const query = `SELECT 'main' AS id, name, modified, revision FROM mind_maps
		WHERE owner_id = ? AND document IS NOT NULL
		UNION ALL SELECT file_id::text, name, modified, revision FROM mind_map_files
		WHERE owner_id = ? AND document IS NOT NULL ORDER BY modified DESC, id`
	db := s.deps.DB.WithContext(c.Request.Context())
	if err := db.Raw(query, owner, owner).Scan(&files).Error; err != nil {
		return nil, err
	}
	tree, err := (treeStore{table: mapTreeTable}).read(db, owner)
	return gin.H{"files": files, "tree": tree}, err
}

func mapRecord(owner, id string) (any, *MapContent) {
	if id == "" || id == legacyMapID {
		row := &mapRow{OwnerID: owner}
		return row, &row.MapContent
	}
	row := &mapFileRow{OwnerID: owner, FileID: id}
	return row, &row.MapContent
}

// Keep a revision after deletion. An older client cannot recreate the file from a stale local copy.
func (r *MapContent) apply(input mapChange) bool {
	changed := input.Deleted && r.Document != nil ||
		input.Document != nil && !reflect.DeepEqual(input.Document, r.Document) ||
		input.Name != nil && *input.Name != r.Name && (input.Document != nil || r.Document != nil)
	if !changed {
		return true
	}
	if input.Revision != r.Revision {
		return false
	}
	r.Revision++
	r.Modified = time.Now().UnixMilli()
	if input.Deleted {
		r.Name, r.Document, r.Replicas = "", nil, map[string][]string{}
		return true
	}
	if input.Name != nil {
		r.Name = *input.Name
	}
	if input.Document != nil {
		r.Document = input.Document
	}
	return true
}

func (s *service) exchangeMap(c *gin.Context, id string, input mapChange, assets map[string]bool) (gin.H, error) {
	record, row := mapRecord(platform.User(c).ID, id)
	row.Replicas = map[string][]string{}
	conflict := false
	err := s.deps.DB.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		readOnly := input.Document == nil && input.Name == nil && !input.Deleted && input.Have == nil
		query := tx
		if !readOnly {
			query = tx.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		if input.Document != nil {
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(record).Error; err != nil {
				return err
			}
		}
		err := query.First(record).Error
		if errors.Is(err, gorm.ErrRecordNotFound) && input.Document == nil {
			return nil
		}
		if err != nil || readOnly {
			return err
		}
		if !row.apply(input) {
			conflict = true
			return nil
		}
		if row.Document != nil && input.Document == nil {
			row.Document.collectAssets(assets)
		}
		row.updateReplicas(input.mapUpdate, assets)
		return tx.Save(record).Error
	})
	reply := gin.H{"revision": row.Revision, "document": row.Document, "replicas": row.Replicas, "conflict": conflict}
	if id != "" {
		reply["name"], reply["modified"] = row.Name, row.Modified
		reply["deleted"] = row.Document == nil && row.Revision > 0
	}
	return reply, err
}
