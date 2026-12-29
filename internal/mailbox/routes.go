package mailbox

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/emersion/go-imap/client"
	"github.com/gin-gonic/gin"
	"github.com/piperhex/remoteai-admin/internal/platform"
)

func Register(router *gin.Engine, deps *platform.Dependencies) error {
	s := &service{deps: deps, dialMail: connect}
	deps.Updates.Mailbox = s.unreadSnapshots
	r := router.Group("/api/mailbox", func(c *gin.Context) { c.Header("Cache-Control", "no-store") }, deps.RequireAuth())
	r.GET("/accounts", s.accounts)
	r.GET("/unread", s.unread)
	r.POST("/settings", s.savePreferences)
	r.POST("/recipients/search", s.searchRecipients)
	r.GET("/notifications", s.pushSettings)
	r.POST("/notifications", s.subscribePush)
	r.DELETE("/notifications", s.unsubscribePush)
	r.POST("/accounts", s.connectAccount)
	r.DELETE("/accounts/:id", s.disconnect)
	r.GET("/accounts/:id/folders", s.imapRequest(accountFolders, metadataIMAP))
	r.GET("/accounts/:id/messages", s.imapRequest(s.accountMessages, messageIMAP))
	r.GET("/accounts/:id/messages/:uid", s.imapRequest(accountMessage, messageIMAP))
	r.GET("/accounts/:id/messages/:uid/preview", s.imapRequest(accountMessagePreview, messageIMAP))
	r.POST("/accounts/:id/messages/:uid/read", s.imapRequest(accountMessageRead, messageIMAP))
	const attachmentRoute = "/accounts/:id/messages/:uid/attachments/:part"
	attachment := s.imapRequest(accountAttachment, transferIMAP)
	r.GET(attachmentRoute, attachment)
	r.HEAD(attachmentRoute, attachment)
	r.POST("/accounts/:id/send", s.send)
	r.POST("/accounts/:id/read-all", s.markInboxRead)
	s.registerOAuth(router, r)
	s.registerAdminSettings(router)
	return nil
}

func accountFolders(c *gin.Context, conn *client.Client, _ mailboxSource) (interface{}, error) {
	if c.Query("counts") == "quick" {
		folders, pending, err := availableFolders(conn)
		return gin.H{"folders": folders, "countsPending": pending}, err
	}
	result, err := listFolders(conn)
	return gin.H{"folders": result}, err
}

func (s *service) accountMessages(c *gin.Context, conn *client.Client, source mailboxSource) (interface{}, error) {
	request := listRequest{
		folder: c.DefaultQuery("folder", "INBOX"), before: c.Query("before"), query: c.Query("q"),
		byDate: c.Query("order") == "date", imapHost: source.host,
	}
	tag := sourceTag(source.scope)
	var known knownRows
	if c.Query("source") == tag {
		known = parseKnown(c.Query("known"))
	}
	if len(known.ids) > 0 && request.query == "" && !request.byDate {
		result, err := incrementalFolder(conn, request, known)
		return taggedPage(result, tag), err
	}
	page, err := s.mailPage(conn, source.scope, request)
	if err != nil || len(known.ids) == 0 {
		page.Source = tag
		return page, err
	}
	return taggedPage(compactPage(page, known), tag), nil
}

func accountMessage(c *gin.Context, conn *client.Client, _ mailboxSource) (interface{}, error) {
	return readMessage(conn, c.DefaultQuery("folder", "INBOX"), c.Param("uid"))
}

func accountMessagePreview(c *gin.Context, conn *client.Client, _ mailboxSource) (interface{}, error) {
	return loadMessage(conn, c.DefaultQuery("folder", "INBOX"), c.Param("uid"), true)
}

func accountMessageRead(c *gin.Context, conn *client.Client, _ mailboxSource) (interface{}, error) {
	read, err := markMessageRead(conn, c.DefaultQuery("folder", "INBOX"), c.Param("uid"))
	return gin.H{"unread": !read}, err
}

func decode(c *gin.Context, value interface{}) error {
	return decodeSized(c, value, 2*maxBodyBytes)
}

func decodeSized(c *gin.Context, value interface{}, limit int64) error {
	body := http.MaxBytesReader(c.Writer, c.Request.Body, limit)
	decoder := json.NewDecoder(body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		if limit == maxSendJSONBytes {
			var public *platform.HTTPError
			var large *http.MaxBytesError
			if errors.As(err, &public) {
				return public
			}
			if errors.As(err, &large) {
				return tooLarge()
			}
		}
		return invalid()
	}
	if decoder.Decode(new(interface{})) != io.EOF {
		return invalid()
	}
	return nil
}

func (s *service) accounts(c *gin.Context) {
	rows := []account{}
	query := s.deps.DB.WithContext(c.Request.Context()).Select("id", "provider", "email").
		Where("owner_id = ?", platform.User(c).ID)
	if c.Query("include") != "other" {
		query = query.Where("provider <> ?", "other")
	}
	err := query.Order("email,id").Find(&rows).Error
	platform.Respond(c, gin.H{"accounts": rows}, err)
}

func (s *service) connectAccount(c *gin.Context) {
	var body credentials
	if err := decode(c, &body); err != nil {
		platform.Respond(c, nil, err)
		return
	}
	email, err := accountEmail(body.Provider, body.Email)
	credential, credentialErr := body.password()
	if err != nil || credentialErr != nil {
		platform.Respond(c, nil, invalid())
		return
	}
	if _, err = s.credentialCipher(); err != nil {
		platform.Respond(c, nil, err)
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), operationTimeout)
	defer cancel()
	a := account{OwnerID: platform.User(c).ID, Provider: body.Provider, Email: email}
	if err = s.verifyIMAP(ctx, a, credential); err != nil {
		platform.Respond(c, nil, err)
		return
	}
	if a.Provider == "other" {
		_, closeConn, err := s.openSMTP(ctx, a, credential)
		if err != nil {
			platform.Respond(c, nil, err)
			return
		}
		closeConn()
	}
	account, err := s.saveAccount(ctx, a, credential)
	platform.Respond(c, account, err)
}

func (s *service) disconnect(c *gin.Context) {
	ctx := c.Request.Context()
	a, err := s.lookup(ctx, platform.User(c).ID, c.Param("id"))
	if err == nil {
		err = s.deps.DB.WithContext(ctx).Where("owner_id = ? AND id = ?", a.OwnerID, a.ID).Delete(&account{}).Error
		if err == nil {
			s.retireMailbox(a)
		}
	}
	platform.Respond(c, gin.H{}, err)
}

func (s *service) accountAccess(ctx context.Context, c *gin.Context) (account, mailCredential, error) {
	a, err := s.lookup(ctx, platform.User(c).ID, c.Param("id"))
	if err != nil {
		return account{}, mailCredential{}, err
	}
	credential, err := s.accessCredential(ctx, a)
	return a, credential, err
}

type mailboxSource struct{ scope, host string }

func sourceFor(a account, credential mailCredential) mailboxSource {
	host := providers[a.Provider].imapHost
	if credential.servers != nil {
		host = credential.servers.IMAPHost
	}
	return mailboxSource{credential.orderScope(a.ID), host}
}

type imapOperation func(*gin.Context, *client.Client, mailboxSource) (interface{}, error)

func (s *service) imapRequest(operation imapOperation, purpose imapPurpose) gin.HandlerFunc {
	timeout := operationTimeout
	if purpose == transferIMAP {
		timeout = transferTimeout
	}
	return func(c *gin.Context) {
		ctx, cancel := context.WithTimeout(c.Request.Context(), timeout)
		defer cancel()
		a, credential, err := s.accountAccess(ctx, c)
		if err != nil {
			platform.Respond(c, nil, err)
			return
		}
		lease, err := s.checkout(ctx, a, credential, purpose)
		if err != nil {
			platform.Respond(c, nil, err)
			return
		}
		success := false
		defer func() { lease.release(success) }()
		result, err := operation(c, lease.conn, sourceFor(a, credential))
		success = err == nil
		if file, ok := result.(*downloadedAttachment); ok && err == nil {
			file.serve(c)
			return
		}
		platform.Respond(c, result, err)
	}
}

func (s *service) send(c *gin.Context) {
	var message outgoing
	if err := decodeSized(c, &message, maxSendJSONBytes); err != nil {
		platform.Respond(c, nil, err)
		return
	}
	timeout := operationTimeout
	if len(message.Attachments) != 0 {
		timeout = transferTimeout
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), timeout)
	defer cancel()
	a, secret, err := s.accountAccess(ctx, c)
	if err == nil {
		err = s.sendMessage(ctx, a, secret, message)
	}
	platform.Respond(c, gin.H{}, err)
}
