package internal

import (
	"context"
	"encoding/json"
	"time"
)

type session struct {
	UserID         string `json:"userId"`
	CredentialHash string `json:"credentialHash"`
}

func (s store) createSession(ctx context.Context, info session, expiresAt time.Time) (string, error) {
	data, err := json.Marshal(struct {
		metadata
		session
	}{
		metadata: metadata{Schema: sessionSchema, ExpiresAt: expiresAt},
		session:  info,
	})
	if err != nil {
		return "", err
	}
	token, key := issueToken()
	if err := s.root.Mkdir(string(key), 0700); err != nil {
		return "", err
	}
	if err := s.writeMetadata(ctx, key, data); err != nil {
		return "", err
	}
	return token, nil
}
