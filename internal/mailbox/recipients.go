package mailbox

import (
	"context"
	"encoding/json"
	"net/mail"
	"strings"
	"unicode"

	"github.com/gin-gonic/gin"
	"github.com/piperhex/remoteai-admin/internal/platform"
)

type recipient struct {
	Email string `json:"email"`
	Name  string `json:"name"`
}

func (s *service) rememberRecipients(ctx context.Context, owner string, addresses []*mail.Address) error {
	unique := make(map[string]recipient, len(addresses))
	for _, address := range addresses {
		key := strings.ToLower(address.Address)
		name := strings.TrimSpace(strings.Map(func(r rune) rune {
			if unicode.IsControl(r) {
				return ' '
			}
			return r
		}, address.Name))
		if name == "" {
			name = unique[key].Name
		}
		unique[key] = recipient{Email: address.Address, Name: name}
	}
	data, err := json.Marshal(unique)
	if err != nil {
		return err
	}
	return s.deps.DB.WithContext(ctx).Exec(`INSERT INTO mailbox_recipients(owner_id,address_key,email,name)
		SELECT ?, key, value->>'email', value->>'name' FROM jsonb_each(?::jsonb) ORDER BY key
		ON CONFLICT (owner_id,address_key) DO UPDATE SET email=EXCLUDED.email,
		name=COALESCE(NULLIF(EXCLUDED.name,''),mailbox_recipients.name),
		last_sent_at=GREATEST(mailbox_recipients.last_sent_at,EXCLUDED.last_sent_at)`, owner, string(data)).Error
}

func (s *service) searchRecipients(c *gin.Context) {
	var input struct {
		Query string `json:"query"`
	}
	if decodeSized(c, &input, 8192) != nil || len(input.Query) > 4096 || strings.IndexFunc(input.Query, unicode.IsControl) >= 0 {
		platform.Respond(c, nil, invalid())
		return
	}
	rows := []recipient{}
	query := s.deps.DB.WithContext(c.Request.Context()).Table("mailbox_recipients").
		Select("email, name").Where("owner_id = ?", platform.User(c).ID)
	if term := strings.TrimSpace(input.Query); term != "" {
		query = query.Where("(strpos(lower(email), lower(?)) > 0 OR strpos(lower(name), lower(?)) > 0)", term, term)
	}
	// Allow the composer to exclude up to 50 addresses already on the draft and still show five matches.
	err := query.Order("last_sent_at DESC, address_key").Limit(55).Find(&rows).Error
	platform.Respond(c, gin.H{"recipients": rows}, err)
}
