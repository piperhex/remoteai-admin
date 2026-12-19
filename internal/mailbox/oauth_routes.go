package mailbox

import (
	_ "embed"
	"encoding/base64"
	"html/template"
	"net/http"
	"slices"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/piperhex/remoteai-admin/internal/platform"
	"golang.org/x/text/language"
)

func (s *service) registerOAuth(router *gin.Engine, protected *gin.RouterGroup) {
	protected.GET("/providers", s.listProviders)
	protected.POST("/oauth/start", s.startOAuth)
	protected.POST("/oauth/finish", s.finishOAuth)
	router.GET(callbackPath, s.oauthCallback)
}

func (s *service) listProviders(c *gin.Context) {
	enabled := []string{}
	methods := map[string][]authMethod{}
	if _, err := s.credentialCipher(); err == nil {
		clients, err := s.readClients(c.Request.Context(), s.deps.DB)
		if err != nil {
			platform.Respond(c, nil, err)
			return
		}
		methods["other"] = []authMethod{appPassword}
		for _, provider := range []string{"qq", "netease163", "netease126", "icloud", "gmail", "outlook"} {
			if _, ok := clients.provider(provider); ok {
				methods[provider] = append(methods[provider], oauth)
			}
			if supportsAppPassword(provider) {
				methods[provider] = append(methods[provider], appPassword)
			}
			// Older clients infer the sign-in method from the provider ID.
			if slices.Contains(methods[provider], providers[provider].defaultMethod) {
				enabled = append(enabled, provider)
			}
		}
	}
	c.JSON(http.StatusOK, gin.H{"providers": enabled, "methods": methods,
		"features": gin.H{"search": true, "richText": true, "attachments": true, "markAllRead": true, "recipientHistory": true,
			"templateLayout": true, "templateVersion": templateVersion, "messagePreview": true,
			"incrementalList": true, "deferredFolderCounts": true, "messageRecipients": true}})
}

func (s *service) startOAuth(c *gin.Context) {
	var input struct{ Provider, Email string }
	if decode(c, &input) != nil {
		platform.Respond(c, nil, invalid())
		return
	}
	opts, ok := s.activeOAuth(c.Request.Context(), input.Provider)
	if !ok {
		platform.Respond(c, nil, unavailable())
		return
	}
	email, err := cleanEmail(input.Email)
	if err != nil {
		platform.Respond(c, nil, err)
		return
	}
	flow := oauthFlow{
		ID: randomOpaque(), Verifier: randomOpaque(), Owner: platform.User(c).ID, Email: email, Provider: input.Provider,
	}
	state := randomOpaque()
	err = s.saveFlow(c.Request.Context(), consentKey("state", state), flow)
	platform.Respond(c, gin.H{"id": flow.ID, "url": opts.consentURL(flow, state)}, err)
}

//go:embed callback.html
var callbackHTML string

var callbackPage = template.Must(template.New("consent").Parse(callbackHTML))

var callbackLanguages = language.NewMatcher([]language.Tag{
	language.English, language.SimplifiedChinese, language.Russian, language.Japanese,
})

func (s *service) oauthCallback(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Header("Referrer-Policy", "no-referrer")
	c.Header("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'")
	c.Header("X-Content-Type-Options", "nosniff")
	c.Set("skipETag", true)
	code, err := s.confirmAuthorization(c)
	status := http.StatusOK
	if err != nil {
		status = http.StatusBadRequest
	}
	tags, _, _ := language.ParseAcceptLanguage(c.GetHeader("Accept-Language"))
	lang, i, _ := callbackLanguages.Match(tags...)
	c.Header("Content-Type", "text/html; charset=utf-8")
	c.Status(status)
	_ = callbackPage.Execute(c.Writer, gin.H{"Copy": callbackTranslations[i], "Code": code, "Language": lang.String()})
}

func (s *service) confirmAuthorization(c *gin.Context) (string, error) {
	state, code := c.Query("state"), c.Query("code")
	raw, err := base64.RawURLEncoding.DecodeString(state)
	if err != nil || len(raw) != 32 {
		return "", invalidProof()
	}
	ctx := c.Request.Context()
	flow, err := s.takeFlow(ctx, consentKey("state", state))
	if err != nil {
		return "", err
	}
	if c.Query("error") != "" || code == "" || len(code) > 8192 {
		return "", invalidProof()
	}
	flow.Authorization = code
	confirmation := confirmationCode()
	key := consentKey("finish", flow.Owner, flow.ID, confirmation)
	if err := s.saveFlow(ctx, key, flow); err != nil {
		return "", err
	}
	return confirmation, nil
}

func (s *service) finishOAuth(c *gin.Context) {
	var input struct{ ID, Code string }
	if decode(c, &input) != nil {
		platform.Respond(c, nil, invalid())
		return
	}
	code := strings.ToUpper(strings.TrimSpace(input.Code))
	if len(input.ID) != 43 || len(code) != 13 {
		platform.Respond(c, nil, invalidProof())
		return
	}
	key := consentKey("finish", platform.User(c).ID, input.ID, code)
	flow, err := s.takeFlow(c.Request.Context(), key)
	if err != nil {
		platform.Respond(c, nil, err)
		return
	}
	a, err := s.completeFlow(c.Request.Context(), flow)
	platform.Respond(c, a, err)
}
