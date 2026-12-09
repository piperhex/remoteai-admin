package mailbox

import (
	"context"
	"encoding/json"
	"io"
	"net/http"

	"github.com/emersion/go-imap/client"
	"github.com/gin-gonic/gin"
	"github.com/piperhex/remoteai-admin/internal/platform"
)

func Register(router *gin.Engine, deps *platform.Dependencies) error {
	s := &service{deps: deps, dialMail: connect}
	r := router.Group("/api/mailbox", func(c *gin.Context) { c.Header("Cache-Control", "no-store") }, deps.RequireAuth())
	r.GET("/accounts", s.accounts)
	r.POST("/accounts", s.connectAccount)
	r.DELETE("/accounts/:id", s.disconnect)
	r.GET("/accounts/:id/folders", s.imapRequest(func(_ *gin.Context, conn *client.Client, _ string) (interface{}, error) {
		result, err := listFolders(conn)
		return gin.H{"folders": result}, err
	}))
	r.GET("/accounts/:id/messages", s.imapRequest(func(c *gin.Context, conn *client.Client, scope string) (interface{}, error) {
		folder, before := c.DefaultQuery("folder", "INBOX"), c.Query("before")
		if c.Query("order") == "date" {
			return s.listByDate(conn, scope, folder, before)
		}
		return listMessages(conn, folder, before)
	}))
	r.GET("/accounts/:id/messages/:uid", s.imapRequest(func(c *gin.Context, conn *client.Client, _ string) (interface{}, error) {
		return readMessage(conn, c.DefaultQuery("folder", "INBOX"), c.Param("uid"))
	}))
	r.POST("/accounts/:id/send", s.send)
	s.registerOAuth(router, r)
	s.registerAdminSettings(router)
	return nil
}

func decode(c *gin.Context, value interface{}) error {
	body := http.MaxBytesReader(c.Writer, c.Request.Body, 2*maxBodyBytes)
	decoder := json.NewDecoder(body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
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

type imapOperation func(*gin.Context, *client.Client, string) (interface{}, error)

func (s *service) imapRequest(operation imapOperation) gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx, cancel := context.WithTimeout(c.Request.Context(), operationTimeout)
		defer cancel()
		a, credential, err := s.accountAccess(ctx, c)
		if err != nil {
			platform.Respond(c, nil, err)
			return
		}
		conn, closeConn, err := s.openIMAP(ctx, a, credential)
		if err != nil {
			platform.Respond(c, nil, err)
			return
		}
		defer closeConn()
		result, err := operation(c, conn, credential.orderScope(a.ID))
		platform.Respond(c, result, err)
	}
}

func (s *service) send(c *gin.Context) {
	var message outgoing
	if err := decode(c, &message); err != nil {
		platform.Respond(c, nil, err)
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), operationTimeout)
	defer cancel()
	a, secret, err := s.accountAccess(ctx, c)
	if err == nil {
		err = s.sendMessage(ctx, a, secret, message)
	}
	platform.Respond(c, gin.H{}, err)
}
