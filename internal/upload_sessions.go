package internal

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"strings"
	"time"
)

const uploadSessionsDir = "upload-sessions"

var errInvalidUploadSession = errors.New("invalid upload session")

type uploadSession struct {
	UserID         string    `json:"userId"`
	CredentialHash string    `json:"credentialHash"`
	ExpiresAt      time.Time `json:"expiresAt"`
}

func uploadSessionPath(token string) string {
	digest := sha256.Sum256([]byte(token))
	return uploadSessionsDir + "/" + hex.EncodeToString(digest[:])
}

func (s store) createUploadSession(session uploadSession) (string, error) {
	data, err := json.Marshal(session)
	if err != nil {
		return "", err
	}
	if err := s.root.MkdirAll(uploadSessionsDir, 0700); err != nil {
		return "", err
	}
	var random [32]byte
	rand.Read(random[:])
	token := base64.RawURLEncoding.EncodeToString(random[:])
	path := uploadSessionPath(token)
	file, err := s.root.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", err
	}
	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return "", errors.Join(err, s.remove(path))
	}
	return token, nil
}

func (s store) readUploadSession(path string) (uploadSession, error) {
	var session uploadSession
	data, err := s.root.ReadFile(path)
	if err != nil {
		return session, err
	}
	if json.Unmarshal(data, &session) != nil || session.UserID == "" ||
		session.ExpiresAt.IsZero() || len(session.CredentialHash) != sha256.Size*2 {
		return session, errInvalidUploadSession
	}
	return session, nil
}

func (s store) sweepUploadSessions(ctx context.Context, now time.Time, grace time.Duration) int {
	entries, err := fs.ReadDir(s.root.FS(), uploadSessionsDir)
	if errors.Is(err, fs.ErrNotExist) {
		return 0
	}
	if err != nil {
		return 1
	}
	failures := 0
	for _, entry := range entries {
		if ctx.Err() != nil {
			break
		}
		name := entry.Name()
		if !entry.Type().IsRegular() || len(name) != sha256.Size*2 ||
			strings.ToLower(name) != name {
			continue
		}
		if _, err := hex.DecodeString(name); err != nil {
			continue
		}
		path := uploadSessionsDir + "/" + name
		session, err := s.readUploadSession(path)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue
		case errors.Is(err, errInvalidUploadSession):
			info, err := entry.Info()
			if err != nil || now.Before(info.ModTime().Add(grace)) {
				continue
			}
		case err != nil:
			failures++
			continue
		case now.Before(session.ExpiresAt):
			continue
		}
		if err := s.remove(path); err != nil {
			failures++
		}
	}
	return failures
}
