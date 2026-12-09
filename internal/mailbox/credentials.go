package mailbox

import (
	"encoding/json"
	"regexp"
	"strings"
	"unicode"
)

type authMethod string

const (
	oauth       authMethod = "oauth"
	appPassword authMethod = "appPassword"
)

type mailCredential struct {
	method  authMethod
	secret  string
	servers *mailServers
}

type credentials struct {
	Provider          string       `json:"provider"`
	Email             string       `json:"email"`
	AuthMethod        authMethod   `json:"authMethod"`
	AuthorizationCode string       `json:"authorizationCode"`
	Servers           *mailServers `json:"servers"`
}

var googleAppPassword = regexp.MustCompile(`^[a-zA-Z0-9]{16}$`)
var googleGroupingSpaces = strings.NewReplacer(" ", "", "\u00a0", "", "\u202f", "")

func supportsAppPassword(provider string) bool {
	return provider == "other" || provider == "gmail" || providers[provider].defaultMethod == appPassword
}

func (input credentials) password() (mailCredential, error) {
	method := input.AuthMethod
	if method == "" {
		method = providers[input.Provider].defaultMethod
	}
	if method != appPassword || !supportsAppPassword(input.Provider) {
		return mailCredential{}, invalid()
	}
	if err := input.Servers.validateFor(input.Provider); err != nil {
		return mailCredential{}, err
	}
	code := strings.TrimSpace(input.AuthorizationCode)
	if input.Provider == "other" && code != "" {
		code = input.AuthorizationCode
	}
	if code == "" || len(code) > 1024 || strings.IndexFunc(code, unicode.IsControl) >= 0 {
		return mailCredential{}, invalid()
	}
	if input.Provider == "gmail" {
		code = googleGroupingSpaces.Replace(code)
		if !googleAppPassword.MatchString(code) {
			return mailCredential{}, invalid()
		}
	}
	return mailCredential{method: method, secret: code, servers: input.Servers}, nil
}

// Existing accounts use the original ciphertext. New login types use an independently
// authenticated envelope so removing its tag cannot reinterpret a password as a refresh token.
const loginEnvelopeTag = "login:"

type storedLogin struct {
	Method  authMethod   `json:"method"`
	Secret  string       `json:"secret"`
	Servers *mailServers `json:"servers,omitempty"`
}

func (a account) loginContext() []byte { return append(a.secretContext(), "\x00mailbox-login:v1"...) }

func (s *service) sealCredential(a account, credential mailCredential) (string, error) {
	if p, ok := providers[a.Provider]; ok && credential.method == p.defaultMethod && credential.servers == nil {
		return s.sealSecret(credential.secret, a.secretContext())
	}
	if (a.Provider != "gmail" && a.Provider != "other") || credential.method != appPassword {
		return "", invalid()
	}
	if err := credential.servers.validateFor(a.Provider); err != nil {
		return "", err
	}
	encoded, err := json.Marshal(storedLogin{credential.method, credential.secret, credential.servers})
	if err != nil {
		return "", unavailable()
	}
	defer clear(encoded)
	sealed, err := s.sealSecret(string(encoded), a.loginContext())
	if err != nil {
		return "", err
	}
	return loginEnvelopeTag + sealed, nil
}

func (s *service) openCredential(a account) (mailCredential, error) {
	encoded, tagged := strings.CutPrefix(a.EncryptedSecret, loginEnvelopeTag)
	if !tagged {
		p, ok := providers[a.Provider]
		if !ok {
			return mailCredential{}, unavailable()
		}
		secret, err := s.openSecret(encoded, a.secretContext())
		return mailCredential{method: p.defaultMethod, secret: secret}, err
	}
	if a.Provider != "gmail" && a.Provider != "other" {
		return mailCredential{}, unavailable()
	}
	plain, err := s.openSecret(encoded, a.loginContext())
	if err != nil {
		return mailCredential{}, err
	}
	var login storedLogin
	if json.Unmarshal([]byte(plain), &login) != nil || login.Method != appPassword ||
		login.Secret == "" || login.Servers.validateFor(a.Provider) != nil {
		return mailCredential{}, unavailable()
	}
	return mailCredential{method: login.Method, secret: login.Secret, servers: login.Servers}, nil
}
