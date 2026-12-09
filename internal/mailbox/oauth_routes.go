package mailbox

import (
	"encoding/base64"
	"html/template"
	"net/http"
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
	if _, err := s.credentialCipher(); err == nil {
		enabled = append(enabled, "qq", "netease163", "netease126", "icloud")
		for _, provider := range []string{"gmail", "outlook"} {
			if _, ok := oauthConfig(s.deps.Config, provider); ok {
				enabled = append(enabled, provider)
			}
		}
	}
	c.JSON(http.StatusOK, gin.H{"providers": enabled})
}

func (s *service) startOAuth(c *gin.Context) {
	var input struct{ Provider, Email string }
	if decode(c, &input) != nil {
		platform.Respond(c, nil, invalid())
		return
	}
	opts, ok := oauthConfig(s.deps.Config, input.Provider)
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

var callbackPage = template.Must(template.New("consent").Parse(`<!doctype html>
<html lang="{{.Language}}"><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>{{.Copy.Title}}</title><style>
:root { color-scheme:light dark; font:100%/1.6 system-ui,sans-serif }
main { max-width:30rem; margin:12vh auto; padding:1.5rem }
h1 { font-size:1.45rem } code { display:block; font-size:1.4rem; letter-spacing:.12em; user-select:all }
</style><main><h1>{{.Copy.Title}}</h1>{{if .Code}}<p>{{.Copy.Instructions}}</p><code>{{.Code}}</code>
{{else}}<p>{{.Copy.Failure}}</p>{{end}}</main></html>`))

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
