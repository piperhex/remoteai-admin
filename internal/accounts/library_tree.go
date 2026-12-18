package accounts

import (
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/piperhex/remoteai-admin/internal/platform"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	maxTreeRequest = 8 << 20
	mapTreeTable   = "mind_map_trees"
)

// treeStore is bound to one library at route registration. No table name comes from a client.
type treeStore struct {
	*service
	table   string
	invalid string
}

type libraryFolder struct {
	ID       string `json:"id"`
	ParentID string `json:"parentId"`
	Title    string `json:"title"`
}

type filePlacement struct {
	ID       string `json:"id"`
	ParentID string `json:"parentId"`
}

// LibraryTreeContent contains only hierarchy metadata. Root files need no placement record.
type LibraryTreeContent struct {
	Folders    []libraryFolder `gorm:"serializer:json;type:jsonb" json:"folders"`
	Placements []filePlacement `gorm:"serializer:json;type:jsonb" json:"placements"`
}

// A folder move should never advance a file revision or invalidate its body on another device.
type libraryTree struct {
	OwnerID            string `gorm:"primaryKey" json:"-"`
	Revision           int64  `json:"revision"`
	LibraryTreeContent `gorm:"embedded"`
}

type libraryTreeChange struct {
	Revision *int64 `json:"revision"`
	LibraryTreeContent
}

func treeID(id string) bool {
	key, err := uuid.Parse(id)
	return err == nil && key != uuid.Nil && key.String() == id
}

func validFolderName(name string) bool {
	return name != "" && name == strings.TrimSpace(name) && utf8.RuneCountInString(name) <= 128 &&
		strings.IndexFunc(name, unicode.IsControl) < 0
}

// Visit each link at most twice, even when the caller supplied a very deep tree.
func validParents(parents map[string]string) bool {
	visited := map[string]string{}
	for start := range parents {
		for id := start; id != ""; id = parents[id] {
			if _, known := parents[id]; !known {
				return false
			}
			if path, seen := visited[id]; seen {
				if path == start {
					return false
				}
				break
			}
			visited[id] = start
		}
	}
	return true
}

func (change libraryTreeChange) valid(allowOriginalMap bool) bool {
	if change.Revision == nil || *change.Revision < 0 || change.Folders == nil || change.Placements == nil {
		return false
	}
	parents := map[string]string{}
	names := map[[2]string]bool{}
	for _, folder := range change.Folders {
		key := [2]string{folder.ParentID, strings.ToLower(folder.Title)}
		_, duplicate := parents[folder.ID]
		if !treeID(folder.ID) || duplicate || names[key] || !validFolderName(folder.Title) {
			return false
		}
		parents[folder.ID] = folder.ParentID
		names[key] = true
	}
	seen := map[string]bool{}
	for _, item := range change.Placements {
		_, folder := parents[item.ID]
		_, known := parents[item.ParentID]
		if (!treeID(item.ID) && !(allowOriginalMap && item.ID == legacyMapID)) || folder || !known || seen[item.ID] {
			return false
		}
		seen[item.ID] = true
	}
	return validParents(parents)
}

func (s treeStore) read(db *gorm.DB, owner string) (libraryTree, error) {
	tree := libraryTree{OwnerID: owner, LibraryTreeContent: LibraryTreeContent{[]libraryFolder{}, []filePlacement{}}}
	err := db.Table(s.table).Where("owner_id = ?", owner).Limit(1).Find(&tree).Error
	return tree, err
}

func (s treeStore) update(c *gin.Context) (interface{}, error) {
	var input libraryTreeChange
	decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, maxTreeRequest))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || decoder.Decode(new(interface{})) != io.EOF || !input.valid(s.table == mapTreeTable) {
		return nil, platform.NewError(http.StatusBadRequest, s.invalid)
	}
	owner := platform.User(c).ID
	var tree libraryTree
	var conflict bool
	err := s.deps.DB.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		if *input.Revision == 0 {
			tree = libraryTree{owner, 1, input.LibraryTreeContent}
			result := tx.Table(s.table).Clauses(clause.OnConflict{DoNothing: true}).Create(&tree)
			if result.Error != nil || result.RowsAffected == 1 {
				return result.Error
			}
		}
		current, err := s.read(tx.Clauses(clause.Locking{Strength: "UPDATE"}), owner)
		if err != nil {
			return err
		}
		tree = current
		// A retry after a lost response must not increment the revision again.
		if reflect.DeepEqual(tree.LibraryTreeContent, input.LibraryTreeContent) {
			return nil
		}
		if tree.Revision != *input.Revision {
			conflict = true
			return nil
		}
		tree.Revision++
		tree.LibraryTreeContent = input.LibraryTreeContent
		return tx.Table(s.table).Save(&tree).Error
	})
	return gin.H{"tree": tree, "conflict": conflict}, err
}
