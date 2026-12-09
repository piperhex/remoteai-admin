package mailbox

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"strings"
)

func (s *service) credentialCipher() (cipher.AEAD, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s.deps.Config.Get("MAILBOX_ENCRYPTION_KEY", "")))
	defer clear(key)
	if err != nil || len(key) != 32 {
		return nil, unavailable()
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, unavailable()
	}
	return cipher.NewGCM(block)
}

func (s *service) sealSecret(plain string, context []byte) (string, error) {
	aead, err := s.credentialCipher()
	if err != nil {
		return "", err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err = rand.Read(nonce); err != nil {
		return "", unavailable()
	}
	return "v1:" + base64.RawStdEncoding.EncodeToString(aead.Seal(nonce, nonce, []byte(plain), context)), nil
}

func (s *service) openSecret(encoded string, context []byte) (string, error) {
	aead, err := s.credentialCipher()
	if err != nil {
		return "", err
	}
	data, versionOK := strings.CutPrefix(encoded, "v1:")
	ciphertext, err := base64.RawStdEncoding.DecodeString(data)
	if !versionOK || err != nil || len(ciphertext) < aead.NonceSize()+aead.Overhead() {
		return "", unavailable()
	}
	nonce := ciphertext[:aead.NonceSize()]
	plain, err := aead.Open(nil, nonce, ciphertext[aead.NonceSize():], context)
	if err != nil {
		return "", unavailable()
	}
	defer clear(plain)
	return string(plain), nil
}
