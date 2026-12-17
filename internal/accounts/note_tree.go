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

const maxNoteTreeRequest = 8 << 20

type noteFolder struct {
	ID       string `json:"id"`
	ParentID string `json:"parentId"`
	Title    string `json:"title"`
}

type notePlacement struct {
	ID       string `json:"id"`
	ParentID string `json:"parentId"`
}

// NoteTreeContent contains only hierarchy metadata. Root notes need no placement record.
type NoteTreeContent struct {
	Folders    []noteFolder    `gorm:"serializer:json;type:jsonb" json:"folders"`
	Placements []notePlacement `gorm:"serializer:json;type:jsonb" json:"placements"`
}

// A folder move should never advance a note revision or invalidate its body on another device.
type noteTree struct {
	OwnerID         string `gorm:"primaryKey" json:"-"`
	Revision        int64  `json:"revision"`
	NoteTreeContent `gorm:"embedded"`
}

type noteTreeChange struct {
	Revision *int64 `json:"revision"`
	NoteTreeContent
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

func (change noteTreeChange) valid() bool {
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
		if !treeID(item.ID) || folder || !known || seen[item.ID] {
			return false
		}
		seen[item.ID] = true
	}
	return validParents(parents)
}

func readNoteTree(db *gorm.DB, owner string) (noteTree, error) {
	tree := noteTree{OwnerID: owner, NoteTreeContent: NoteTreeContent{[]noteFolder{}, []notePlacement{}}}
	err := db.Table("note_trees").Where("owner_id = ?", owner).Limit(1).Find(&tree).Error
	return tree, err
}

func (s *service) updateNoteTree(c *gin.Context) (interface{}, error) {
	var input noteTreeChange
	decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, maxNoteTreeRequest))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || decoder.Decode(new(interface{})) != io.EOF || !input.valid() {
		return nil, platform.NewError(http.StatusBadRequest, "client.notes.invalid")
	}
	owner := platform.User(c).ID
	var tree noteTree
	var conflict bool
	err := s.deps.DB.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		if *input.Revision == 0 {
			tree = noteTree{owner, 1, input.NoteTreeContent}
			result := tx.Table("note_trees").Clauses(clause.OnConflict{DoNothing: true}).Create(&tree)
			if result.Error != nil || result.RowsAffected == 1 {
				return result.Error
			}
		}
		current, err := readNoteTree(tx.Clauses(clause.Locking{Strength: "UPDATE"}), owner)
		if err != nil {
			return err
		}
		tree = current
		// A retry after a lost response must not increment the revision again.
		if reflect.DeepEqual(tree.NoteTreeContent, input.NoteTreeContent) {
			return nil
		}
		if tree.Revision != *input.Revision {
			conflict = true
			return nil
		}
		tree.Revision++
		tree.NoteTreeContent = input.NoteTreeContent
		return tx.Table("note_trees").Save(&tree).Error
	})
	return gin.H{"tree": tree, "conflict": conflict}, err
}
