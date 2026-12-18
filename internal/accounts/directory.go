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

const maxDirectoryRequest = 4096

var directoryVersionKey = regexp.MustCompile("^[0-9a-f]{64}$")

// The only persisted fields are directory entries. A version key identifies an
// immutable replica and cannot be computed from the content without its private salt.
type directoryEntry struct {
	OwnerID    string `gorm:"primaryKey" json:"-"`
	ID         string `gorm:"primaryKey" json:"id"`
	Title      string `json:"title"`
	VersionKey string `json:"versionKey"`
	Revision   int64  `json:"revision"`
	Modified   int64  `json:"modified"`
	Deleted    bool   `json:"deleted"`
}

// Both the table and error code come from route registration, never from request data.
type documentDirectory struct {
	treeStore
	directory string
}

func (d documentDirectory) register(group *gin.RouterGroup) {
	group.GET("", endpoint(d.list))
	group.PUT("/tree", endpoint(d.treeStore.update))
	group.PUT("/:id", endpoint(d.update))
}

type directoryChange struct {
	Revision   *int64 `json:"revision"`
	Title      string `json:"title"`
	VersionKey string `json:"versionKey"`
	Deleted    bool   `json:"deleted"`
}

func (change directoryChange) valid(id string) bool {
	key, err := uuid.Parse(id)
	if err != nil || key == uuid.Nil || key.String() != id || change.Revision == nil || *change.Revision < 0 {
		return false
	}
	if change.Deleted {
		return change.VersionKey == "" && change.Title == ""
	}
	name := change.Title
	return name != "" && name == strings.TrimSpace(name) && utf8.RuneCountInString(name) <= 128 &&
		strings.IndexFunc(name, unicode.IsControl) < 0 && directoryVersionKey.MatchString(change.VersionKey)
}

func (d documentDirectory) list(c *gin.Context) (interface{}, error) {
	entries := []directoryEntry{}
	err := d.deps.DB.WithContext(c.Request.Context()).Table(d.directory).
		Where("owner_id = ?", platform.User(c).ID).
		Order("modified DESC, id").Find(&entries).Error
	if err != nil {
		return nil, err
	}
	tree, err := d.treeStore.read(d.deps.DB.WithContext(c.Request.Context()), platform.User(c).ID)
	return gin.H{"entries": entries, "tree": tree}, err
}

func (d documentDirectory) update(c *gin.Context) (interface{}, error) {
	var input directoryChange
	id := c.Param("id")
	decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, maxDirectoryRequest))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || decoder.Decode(new(interface{})) != io.EOF || !input.valid(id) {
		return nil, platform.NewError(http.StatusBadRequest, d.invalid)
	}
	row := directoryEntry{OwnerID: platform.User(c).ID, ID: id}
	var conflict bool
	err := d.deps.DB.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		if *input.Revision == 0 {
			row.apply(input)
			insert := tx.Table(d.directory).Clauses(clause.OnConflict{DoNothing: true}).Create(&row)
			if insert.Error != nil || insert.RowsAffected == 1 {
				return insert.Error
			}
		}
		if err := tx.Table(d.directory).Clauses(clause.Locking{Strength: "UPDATE"}).First(&row).Error; err != nil {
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
		return tx.Table(d.directory).Save(&row).Error
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, platform.NewError(http.StatusNotFound, d.invalid)
	}
	return gin.H{"entry": row, "conflict": conflict}, err
}

func (row *directoryEntry) apply(input directoryChange) {
	row.Revision++
	row.Modified = time.Now().UnixMilli()
	row.Title, row.VersionKey, row.Deleted = input.Title, input.VersionKey, input.Deleted
}
