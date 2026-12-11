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
	var settings mailboxClients
	found, err := s.loadSettings(ctx, db, settingsID, &settings)
	if err != nil || (found && settings.Revision == "") {
		return mailboxClients{}, unavailable()
	}
	if !found {
		return clientsFromEnvironment(s.deps.Config), nil
	}
	return settings, nil
}

func (s *service) loadSettings(ctx context.Context, db *gorm.DB, id string, target interface{}) (bool, error) {
	if db == nil {
		return false, nil
	}
	var row settingsRow
	found := db.WithContext(ctx).Limit(1).Find(&row, "id = ?", id)
	if found.Error != nil {
		return false, unavailable()
	}
	if found.RowsAffected == 0 {
		return false, nil
	}
	raw, err := s.openSecret(row.Policy.Envelope, []byte(id))
	if err != nil || json.Unmarshal([]byte(raw), target) != nil {
		return false, unavailable()
	}
	return true, nil
}

func (s *service) activeOAuth(ctx context.Context, provider string) (oauthSettings, bool) {
	clients, err := s.readClients(ctx, s.deps.DB)
	if err != nil {
		return oauthSettings{}, false
	}
	return clients.provider(provider)
}

func (s *service) persistSettings(tx *gorm.DB, id string, v interface{}, actor *platform.Principal) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return unavailable()
	}
	encrypted, err := s.sealSecret(string(raw), []byte(id))
	clear(raw)
	if err != nil {
		return err
	}
	row := settingsRow{ID: id, Policy: encryptedPolicy{encrypted}}
	update := clause.Assignments(map[string]interface{}{"policy": gorm.Expr("EXCLUDED.policy"), "updated_at": gorm.Expr("NOW()")})
	if err := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "id"}}, DoUpdates: update}).Create(&row).Error; err != nil {
		return unavailable()
	}
	err = tx.Exec(`INSERT INTO admin_audit_logs (id, "actorId", "actorEmail", action, "targetType", "targetId")
		VALUES (?, ?, ?, ?, ?, ?)`, uuid.NewString(), actor.ID, actor.Email, id+".update", id, id).Error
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
		return s.persistSettings(tx, settingsID, next, actor)
	})
	return result, err
}
