package accounts

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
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

const maxNoteRequest = 4096

var noteVersionKey = regexp.MustCompile("^[0-9a-f]{64}$")

// The only persisted fields are directory entries. A version key identifies an
// immutable replica and cannot be computed from the Markdown without its private salt.
type noteEntry struct {
	OwnerID    string `gorm:"primaryKey" json:"-"`
	ID         string `gorm:"primaryKey" json:"id"`
	Title      string `json:"title"`
	VersionKey string `json:"versionKey"`
	Revision   int64  `json:"revision"`
	Modified   int64  `json:"modified"`
	Deleted    bool   `json:"deleted"`
}

func (noteEntry) TableName() string { return "note_directory" }

type noteChange struct {
	Revision   *int64 `json:"revision"`
	Title      string `json:"title"`
	VersionKey string `json:"versionKey"`
	Deleted    bool   `json:"deleted"`
}

func (change noteChange) valid(id string) bool {
	key, err := uuid.Parse(id)
	if err != nil || key == uuid.Nil || key.String() != id || change.Revision == nil || *change.Revision < 0 {
		return false
	}
	if change.Deleted {
		return change.VersionKey == "" && change.Title == ""
	}
	name := change.Title
	return name != "" && name == strings.TrimSpace(name) && utf8.RuneCountInString(name) <= 128 &&
		strings.IndexFunc(name, unicode.IsControl) < 0 && noteVersionKey.MatchString(change.VersionKey)
}

func (s *service) listNotes(c *gin.Context) (interface{}, error) {
	entries := []noteEntry{}
	err := s.deps.DB.WithContext(c.Request.Context()).Where("owner_id = ?", platform.User(c).ID).
		Order("modified DESC, id").Find(&entries).Error
	return gin.H{"entries": entries}, err
}

func (s *service) updateNote(c *gin.Context) (interface{}, error) {
	var input noteChange
	id := c.Param("id")
	decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, maxNoteRequest))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || decoder.Decode(new(interface{})) != io.EOF || !input.valid(id) {
		return nil, platform.NewError(http.StatusBadRequest, "client.notes.invalid")
	}
	row := noteEntry{OwnerID: platform.User(c).ID, ID: id}
	var conflict bool
	err := s.deps.DB.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		if *input.Revision == 0 {
			row.apply(input)
			insert := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row)
			if insert.Error != nil || insert.RowsAffected == 1 {
				return insert.Error
			}
		}
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&row).Error; err != nil {
			return err
		}
		// A lost acknowledgement can be retried without an extra revision.
		if row.Title == input.Title && row.VersionKey == input.VersionKey && row.Deleted == input.Deleted {
			return nil
		}
		if row.Deleted || row.Revision != *input.Revision {
			conflict = true
			return nil
		}
		row.apply(input)
		return tx.Save(&row).Error
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, platform.NewError(http.StatusNotFound, "client.notes.invalid")
	}
	return gin.H{"entry": row, "conflict": conflict}, err
}

func (row *noteEntry) apply(input noteChange) {
	row.Revision++
	row.Modified = time.Now().UnixMilli()
	row.Title, row.VersionKey, row.Deleted = input.Title, input.VersionKey, input.Deleted
}
