package auth

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"log/slog"
)

// The ID token opens clusters, so the session store only ever holds it
// encrypted, with a key it does not have.
func (p *OIDCProvider) tokenCipher() (cipher.AEAD, error) {
	if p.config == nil || p.config.SessionKey == "" {
		return nil, errors.New("no session key")
	}
	key, err := hkdf.Key(sha256.New, []byte(p.config.SessionKey), nil, "chihiro session id token", 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// sealToken binds the token to its user: moved to another session, it does not
// open.
func (p *OIDCProvider) sealToken(sub, token string) (string, error) {
	if token == "" {
		return "", nil
	}
	aead, err := p.tokenCipher()
	if err != nil {
		return "", err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(aead.Seal(nonce, nonce, []byte(token), []byte(sub))), nil
}

// openToken returns "" for anything it cannot open: the user is then signed in
// without terminals.
func (p *OIDCProvider) openToken(sub, sealed string) string {
	if sealed == "" {
		return ""
	}
	raw, err := base64.StdEncoding.DecodeString(sealed)
	if err != nil {
		return ""
	}
	aead, err := p.tokenCipher()
	if err != nil || len(raw) < aead.NonceSize() {
		return ""
	}
	token, err := aead.Open(nil, raw[:aead.NonceSize()], raw[aead.NonceSize():], []byte(sub))
	if err != nil {
		slog.Warn("The session's ID token does not open, terminals stay off for it")
		return ""
	}
	return string(token)
}
