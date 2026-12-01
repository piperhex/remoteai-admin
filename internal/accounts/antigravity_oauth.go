package accounts

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/piperhex/remoteai-admin/internal/platform"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const antigravitySettingsID = "antigravity-oauth"
const maxOAuthFieldBytes = 1024

// Only this desktop application's deliberately public OAuth parameters belong in this record.
type antigravityOAuth struct {
	ClientID     string `json:"clientId"`
	ClientSecret string `json:"clientSecret"`
}

type antigravitySettingsRow struct {
	ID        string           `gorm:"column:id;primaryKey"`
	Policy    antigravityOAuth `gorm:"column:policy;serializer:json"`
	UpdatedAt time.Time        `gorm:"column:updated_at;autoUpdateTime"`
}

func (antigravitySettingsRow) TableName() string { return "chat_settings" }

func (s *service) readAntigravitySettings(ctx context.Context) (antigravityOAuth, error) {
	var row antigravitySettingsRow
	err := s.deps.DB.WithContext(ctx).First(&row, "id = ?", antigravitySettingsID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return antigravityOAuth{}, nil
	}
	return row.Policy, err
}

func (s *service) registerAntigravitySettings(r *gin.Engine) {
	r.GET("/antigravity/oauth-client", noStore, endpoint(func(c *gin.Context) (interface{}, error) {
		settings, err := s.readAntigravitySettings(c.Request.Context())
		if err != nil || settings.ClientID == "" || settings.ClientSecret == "" {
			return nil, platform.NewError(http.StatusServiceUnavailable, http.StatusText(http.StatusServiceUnavailable))
		}
		return settings, nil
	}))
	admin := r.Group("/admin/api/antigravity/oauth-client", s.deps.RequireAuth(), noStore)
	admin.GET("", s.deps.RequirePermissions("admin.official-accounts.read"), endpoint(func(c *gin.Context) (interface{}, error) {
		return s.readAntigravitySettings(c.Request.Context())
	}))
	admin.PUT("", s.deps.RequirePermissions("admin.official-accounts.manage"), endpoint(s.updateAntigravitySettings))
}

func decodeAntigravitySettings(reader io.Reader) (antigravityOAuth, error) {
	var input struct{ ClientID, ClientSecret *string }
	decoder := json.NewDecoder(reader)
	decoder.DisallowUnknownFields()
	invalid := platform.NewError(http.StatusBadRequest, http.StatusText(http.StatusBadRequest))
	if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF || input.ClientID == nil || input.ClientSecret == nil {
		return antigravityOAuth{}, invalid
	}
	pair := antigravityOAuth{strings.TrimSpace(*input.ClientID), strings.TrimSpace(*input.ClientSecret)}
	if (pair.ClientID == "") != (pair.ClientSecret == "") ||
		len(pair.ClientID) > maxOAuthFieldBytes || len(pair.ClientSecret) > maxOAuthFieldBytes {
		return antigravityOAuth{}, invalid
	}
	return pair, nil
}

func (s *service) updateAntigravitySettings(c *gin.Context) (interface{}, error) {
	input, err := decodeAntigravitySettings(http.MaxBytesReader(c.Writer, c.Request.Body, 4*maxOAuthFieldBytes))
	if err != nil {
		return nil, err
	}
	err = s.deps.DB.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		row := antigravitySettingsRow{ID: antigravitySettingsID, Policy: input}
		if err := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "id"}},
			DoUpdates: clause.AssignmentColumns([]string{"policy", "updated_at"})}).Create(&row).Error; err != nil {
			return err
		}
		audit := service{deps: &platform.Dependencies{DB: tx}}
		return audit.record(platform.User(c), auditOptions{Action: "antigravity-oauth.update", TargetID: row.ID,
			Metadata: object{"configured": input.ClientID != ""}})
	})
	return input, err
}
