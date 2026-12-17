// Package mailbox links account-owned mailboxes to their provider's IMAP and SMTP services.
package mailbox

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/piperhex/remoteai-admin/internal/platform"
	"gorm.io/gorm"
)

const maxAccounts = 32

type account struct {
	ID              string    `gorm:"primaryKey" json:"id"`
	OwnerID         string    `json:"-"`
	Provider        string    `json:"provider"`
	Email           string    `json:"email"`
	EncryptedSecret string    `json:"-"`
	ReadBefore      time.Time `gorm:"->" json:"-"`
	ReadCursor      string    `gorm:"->" json:"-"`
	ReadSource      string    `gorm:"->" json:"-"`
}

func (account) TableName() string { return "mailbox_accounts" }
func (a account) secretContext() []byte {
	return []byte(strings.Join([]string{"mailbox-account:v1", a.OwnerID, a.ID, a.Provider, a.Email}, "\x00"))
}

func (s *service) lookup(ctx context.Context, owner, id string) (account, error) {
	var row account
	if _, err := uuid.Parse(id); err != nil {
		return row, notFound()
	}
	err := s.deps.DB.WithContext(ctx).Where("owner_id = ? AND id = ?", owner, id).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return row, notFound()
	}
	return row, err
}

func (s *service) saveAccount(ctx context.Context, requested account, credential mailCredential) (account, error) {
	owner, provider := requested.OwnerID, requested.Provider
	email, err := accountEmail(provider, requested.Email)
	if err != nil {
		return account{}, err
	}
	var row account
	err = s.deps.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtext(?))", "mailbox:"+owner).Error; err != nil {
			return err
		}
		query := tx.Where("owner_id = ? AND provider = ? AND email = ?", owner, provider, email)
		err := query.Take(&row).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			var count int64
			if err := tx.Model(&account{}).Where("owner_id = ?", owner).Count(&count).Error; err != nil {
				return err
			}
			if count >= maxAccounts {
				return platform.NewError(409, "client.mail.accountLimit")
			}
			row = account{ID: uuid.NewString(), OwnerID: owner, Provider: provider, Email: email}
		} else if err != nil {
			return err
		}
		row.EncryptedSecret, err = s.sealCredential(row, credential)
		if err != nil {
			return err
		}
		return tx.Save(&row).Error
	})
	if err == nil {
		s.retireMailbox(row)
	}
	return row, err
}

func (s *service) replaceSecret(ctx context.Context, a account, oldSecret, newSecret string) error {
	stored, err := s.openSecret(a.EncryptedSecret, a.secretContext())
	if err != nil {
		return err
	}
	if stored != oldSecret {
		return changed()
	}
	sealed, err := s.sealSecret(newSecret, a.secretContext())
	if err != nil {
		return err
	}
	result := s.deps.DB.WithContext(ctx).Model(&account{}).
		Where("owner_id = ? AND id = ? AND encrypted_secret = ?", a.OwnerID, a.ID, a.EncryptedSecret).
		Update("encrypted_secret", sealed)
	if result.Error == nil && result.RowsAffected == 0 {
		return changed()
	}
	return result.Error
}

func (s *service) accessCredential(ctx context.Context, a account) (mailCredential, error) {
	credential, err := s.openCredential(a)
	if err != nil {
		return mailCredential{}, err
	}
	if credential.method == oauth {
		credential.secret, err = s.oauthAccessToken(ctx, a, credential.secret)
	}
	return credential, err
}
