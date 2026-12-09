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

func (s *service) openIMAP(ctx context.Context, a account, credential mailCredential) (*client.Client, func(), error) {
	endpoint, _, err := mailEndpoints(a, credential)
	if err != nil {
		return nil, nil, err
	}
	conn, closeConn, err := s.dialMail(ctx, endpoint)
	if err != nil {
		return nil, nil, err
	}
	c, err := client.New(conn)
	if err != nil {
		closeConn()
		return nil, nil, unavailable()
	}
	if !endpoint.implicitTLS() {
		if err := c.StartTLS(mailTLS(endpoint.host, s.mailRoots)); err != nil {
			closeConn()
			return nil, nil, unavailable()
		}
	}
	err = authenticateIMAP(c, providers[a.Provider], a.Email, credential)
	if err != nil {
		closeConn()
		return nil, nil, err
	}
	return c, closeConn, nil
}

func authenticateIMAP(c *client.Client, p providerSettings, email string, credential mailCredential) error {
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
	if credential.method == oauth {
		if err := c.Authenticate(bearer{email, credential.secret}); err != nil {
			return authFailed()
		}
		return nil
	}
	if err := c.Login(email, credential.secret); err != nil {
		return authFailed()
	}
	return nil
}

func (s *service) verifyIMAP(ctx context.Context, a account, credential mailCredential) error {
	_, closeConn, err := s.openIMAP(ctx, a, credential)
	if err == nil {
		closeConn()
	}
	return err
}

type folder struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Role string `json:"role,omitempty"`
}

func folderRole(item *imap.MailboxInfo) string {
	if strings.EqualFold(item.Name, "INBOX") {
		return "inbox"
	}
	for _, attribute := range item.Attributes {
		switch role := strings.ToLower(attribute); role {
		case `\all`, `\archive`, `\drafts`, `\flagged`, `\important`, `\junk`, `\sent`, `\trash`:
			return role[1:]
		}
	}
	return ""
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
		folders = append(folders, folder{ID: item.Name, Name: item.Name, Role: folderRole(item)})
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
