package mailbox

import (
	"context"
	"slices"
	"strings"

	"github.com/emersion/go-imap"
	imid "github.com/emersion/go-imap-id"
	"github.com/emersion/go-imap/client"
	"golang.org/x/net/html/charset"
)

func init() { imap.CharsetReader = charset.NewReaderLabel }

type bearer struct{ email, token string }

func (b bearer) Start() (string, []byte, error) {
	return "XOAUTH2", []byte("user=" + b.email + "\x01auth=Bearer " + b.token + "\x01\x01"), nil
}
func (b bearer) Next(_ []byte) ([]byte, error) { return []byte{}, nil }

func (s *service) openIMAP(ctx context.Context, a account, secret string) (*client.Client, func(), error) {
	settings, ok := providers[a.Provider]
	if !ok {
		return nil, nil, invalid()
	}
	conn, closeConn, err := s.dialIMAP(ctx, settings.imapHost, "993", true)
	if err != nil {
		return nil, nil, err
	}
	c, err := client.New(conn)
	if err != nil {
		closeConn()
		return nil, nil, unavailable()
	}
	err = authenticateIMAP(c, settings, a.Email, secret)
	if err != nil {
		closeConn()
		return nil, nil, err
	}
	return c, closeConn, nil
}

func authenticateIMAP(c *client.Client, p providerSettings, email, secret string) error {
	if p.sendID {
		extension := imid.NewClient(c)
		available, err := extension.SupportID()
		if err != nil {
			return unavailable()
		}
		if available {
			if _, err := extension.ID(imid.ID{imid.FieldName: "Remote AI", imid.FieldVendor: "Remote AI"}); err != nil {
				return unavailable()
			}
		}
	}
	if p.oauth {
		if err := c.Authenticate(bearer{email, secret}); err != nil {
			return authFailed()
		}
		return nil
	}
	if err := c.Login(email, secret); err != nil {
		return authFailed()
	}
	return nil
}

func (s *service) verifyIMAP(ctx context.Context, provider, email, secret string) error {
	_, closeConn, err := s.openIMAP(ctx, account{Provider: provider, Email: email}, secret)
	if err == nil {
		closeConn()
	}
	return err
}

type folder struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func listFolders(c *client.Client) ([]folder, error) {
	const folderLimit = 1024
	ch := make(chan *imap.MailboxInfo, 8)
	done := make(chan error, 1)
	go func() { done <- c.List("", "*", ch) }()
	folders := []folder{}
	for item := range ch {
		noSelect := slices.ContainsFunc(item.Attributes, func(attribute string) bool {
			return strings.EqualFold(attribute, imap.NoSelectAttr)
		})
		if len(folders) >= folderLimit || !validFolder(item.Name) || noSelect {
			continue
		}
		folders = append(folders, folder{item.Name, item.Name})
	}
	if err := <-done; err != nil {
		return nil, unavailable()
	}
	slices.SortFunc(folders, func(a, b folder) int {
		if strings.EqualFold(a.ID, "INBOX") && !strings.EqualFold(b.ID, "INBOX") {
			return -1
		}
		if strings.EqualFold(b.ID, "INBOX") && !strings.EqualFold(a.ID, "INBOX") {
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
	return folders, nil
}
