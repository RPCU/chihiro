package auth

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/gob"
	"log/slog"

	"github.com/gorilla/sessions"
)

// SealedSessions encrypts sessions before they reach the session store. They
// hold the user's ID token and groups, so whoever can read or write the store
// must be able neither to use a session nor to make one up.
type SealedSessions struct{ aead cipher.AEAD }

func NewSealedSessions(sessionKey string) (*SealedSessions, error) {
	key, err := hkdf.Key(sha256.New, []byte(sessionKey), nil, "chihiro session", 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &SealedSessions{aead: aead}, nil
}

// Serialize ties the content to the session's ID: copied to another ID, it does
// not open.
func (s *SealedSessions) Serialize(session *sessions.Session) ([]byte, error) {
	var plain bytes.Buffer
	if err := gob.NewEncoder(&plain).Encode(session.Values); err != nil {
		return nil, err
	}
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return s.aead.Seal(nonce, nonce, plain.Bytes(), []byte(session.ID)), nil
}

// Deserialize leaves the session empty when it does not open. That is no error:
// the user is simply not signed in, and can sign in again.
func (s *SealedSessions) Deserialize(sealed []byte, session *sessions.Session) error {
	size := s.aead.NonceSize()
	if len(sealed) < size {
		slog.Warn("Ignoring a session that is not ours")
		return nil
	}
	plain, err := s.aead.Open(nil, sealed[:size], sealed[size:], []byte(session.ID))
	if err != nil {
		slog.Warn("Ignoring a session that does not open: from an older version, another key, or tampered with")
		return nil
	}
	return gob.NewDecoder(bytes.NewReader(plain)).Decode(&session.Values)
}
