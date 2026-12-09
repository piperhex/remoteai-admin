package mailbox

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"
	"github.com/piperhex/remoteai-admin/internal/platform"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type encryptedPolicy struct {
	Envelope string `json:"envelope"`
}

type settingsRow struct {
	ID     string          `gorm:"primaryKey"`
	Policy encryptedPolicy `gorm:"serializer:json"`
}

func (settingsRow) TableName() string { return "chat_settings" }

func (s *service) readClients(ctx context.Context, db *gorm.DB) (mailboxClients, error) {
	if db == nil {
		return clientsFromEnvironment(s.deps.Config), nil
	}
	var row settingsRow
	found := db.WithContext(ctx).Limit(1).Find(&row, "id = ?", settingsID)
	if found.Error != nil {
		return mailboxClients{}, unavailable()
	}
	if found.RowsAffected == 0 {
		return clientsFromEnvironment(s.deps.Config), nil
	}
	raw, err := s.openSecret(row.Policy.Envelope, []byte(settingsID))
	var settings mailboxClients
	if err != nil || json.Unmarshal([]byte(raw), &settings) != nil || settings.Revision == "" {
		return mailboxClients{}, unavailable()
	}
	return settings, nil
}

func (s *service) activeOAuth(ctx context.Context, provider string) (oauthSettings, bool) {
	clients, err := s.readClients(ctx, s.deps.DB)
	if err != nil {
		return oauthSettings{}, false
	}
	return clients.provider(provider)
}

func (s *service) persistClients(tx *gorm.DB, v mailboxClients, actor *platform.Principal) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return unavailable()
	}
	encrypted, err := s.sealSecret(string(raw), []byte(settingsID))
	clear(raw)
	if err != nil {
		return err
	}
	row := settingsRow{ID: settingsID, Policy: encryptedPolicy{encrypted}}
	update := clause.Assignments(map[string]interface{}{"policy": gorm.Expr("EXCLUDED.policy"), "updated_at": gorm.Expr("NOW()")})
	if err := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "id"}}, DoUpdates: update}).Create(&row).Error; err != nil {
		return unavailable()
	}
	err = tx.Exec(`INSERT INTO admin_audit_logs (id, "actorId", "actorEmail", action, "targetType", "targetId")
		VALUES (?, ?, ?, 'mailbox-oauth.update', 'mailbox-oauth', ?)`, uuid.NewString(), actor.ID, actor.Email, settingsID).Error
	if err != nil {
		return unavailable()
	}
	return nil
}

func (s *service) updateClients(ctx context.Context, input settingsUpdate, actor *platform.Principal) (settingsStatus, error) {
	var result settingsStatus
	err := s.deps.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Serialize first-time configuration as well as subsequent rotations across service instances.
		if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtext(?))", settingsID).Error; err != nil {
			return unavailable()
		}
		current, err := s.readClients(ctx, tx)
		if err != nil {
			return err
		}
		next, err := input.apply(current)
		if err != nil {
			return err
		}
		result = next.status()
		return s.persistClients(tx, next, actor)
	})
	return result, err
}
