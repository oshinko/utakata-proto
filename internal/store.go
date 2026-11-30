package internal

import (
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"mime"
	"os"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	metadataName     = "/metadata.json"
	contentName      = "/content"
	maxMetadataBytes = 32 * 1024 // Accommodates JSON escaping of a user ID from the login form.
	maxPasswordBytes = 256
	shareSchema      = "share/v0"
	sessionSchema    = "session/v0"
)

var (
	errInvalidMetadata = errors.New("invalid metadata")
	errFileTooLarge    = errors.New("file exceeds size limit")
)

type storageKey string

func issueToken() (string, storageKey) {
	var random [32]byte
	rand.Read(random[:])
	return base64.RawURLEncoding.EncodeToString(random[:]), tokenStorageKey(random[:])
}

func decodeToken(token string) (storageKey, bool) {
	if len(token) != 43 {
		return "", false
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil || len(raw) != 32 {
		return "", false
	}
	return tokenStorageKey(raw), true
}

func tokenStorageKey(raw []byte) storageKey {
	digest := sha256.Sum256(raw)
	return storageKey(hex.EncodeToString(digest[:]))
}

type metadata struct {
	Schema    string    `json:"schema"`
	ExpiresAt time.Time `json:"expiresAt"`
}

func (meta metadata) expired(now time.Time) bool {
	return !now.Before(meta.ExpiresAt)
}

type shareMetadata struct {
	metadata
	CreatedAt          time.Time `json:"createdAt"`
	Filename           string    `json:"filename"`
	ContentType        string    `json:"contentType"`
	Size               int64     `json:"size"`
	RemovePasswordHash string    `json:"removePasswordHash,omitempty"`
}

type storedMetadata struct {
	shareMetadata
	session
	// Decode size as a pointer to distinguish a missing field from an empty file.
	FileSize *int64 `json:"size"`
}

func validFilename(name string) bool {
	return name != "" && name != "." && name != ".." && len(name) <= 255 && utf8.ValidString(name) &&
		!strings.ContainsAny(name, "/\\") && strings.IndexFunc(name, unicode.IsControl) == -1
}

const (
	passwordIterations = 600_000
	passwordFormat     = "pbkdf2-sha256$600000"
)

func hashPassword(password string) (string, error) {
	var salt [16]byte
	rand.Read(salt[:])
	digest, err := pbkdf2.Key(sha256.New, password, salt[:], passwordIterations, sha256.Size)
	if err != nil {
		return "", err
	}
	return passwordFormat + "$" + hex.EncodeToString(salt[:]) + "$" + hex.EncodeToString(digest), nil
}

func passwordDigest(encoded string) (salt, digest []byte, ok bool) {
	remainder, ok := strings.CutPrefix(encoded, passwordFormat+"$")
	if !ok {
		return nil, nil, false
	}
	saltHex, digestHex, ok := strings.Cut(remainder, "$")
	if !ok || len(saltHex) != 32 || len(digestHex) != 64 {
		return nil, nil, false
	}
	salt, saltErr := hex.DecodeString(saltHex)
	digest, digestErr := hex.DecodeString(digestHex)
	return salt, digest, saltErr == nil && digestErr == nil
}

func matchesPassword(password, encoded string) bool {
	salt, digest, ok := passwordDigest(encoded)
	return ok && verifyPassword(password, salt, digest)
}

func verifyPassword(password string, salt, digest []byte) bool {
	if password == "" || len(password) > maxPasswordBytes {
		return false
	}
	actual, err := pbkdf2.Key(sha256.New, password, salt, passwordIterations, sha256.Size)
	return err == nil && subtle.ConstantTimeCompare(actual, digest) == 1
}

type store struct {
	root *os.Root
}

func (s store) saveContent(key storageKey, source io.Reader, maxBytes int64) (int64, error) {
	if err := s.root.Mkdir(string(key), 0700); err != nil {
		return 0, err
	}
	f, err := s.root.OpenFile(string(key)+contentName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return 0, err
	}
	n, copyErr := io.Copy(f, io.LimitReader(source, maxBytes+1))
	closeErr := f.Close()
	if n > maxBytes {
		return n, errFileTooLarge
	}
	return n, errors.Join(copyErr, closeErr)
}

func (s store) publish(ctx context.Context, key storageKey, meta shareMetadata) error {
	meta.Schema = shareSchema
	data, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	return s.writeMetadata(ctx, key, data)
}

func (s store) writeMetadata(ctx context.Context, key storageKey, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f, err := s.root.OpenFile(string(key)+metadataName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(data)
	return errors.Join(writeErr, f.Close(), ctx.Err())
}

func (s store) readMetadata(key storageKey) (storedMetadata, error) {
	f, err := s.root.Open(string(key) + metadataName)
	if err != nil {
		return storedMetadata{}, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxMetadataBytes+1))
	if err != nil {
		return storedMetadata{}, err
	}
	var meta storedMetadata
	if len(data) > maxMetadataBytes || json.Unmarshal(data, &meta) != nil || meta.ExpiresAt.IsZero() {
		return storedMetadata{}, errInvalidMetadata
	}
	switch meta.Schema {
	case shareSchema:
		if meta.CreatedAt.IsZero() || !meta.ExpiresAt.After(meta.CreatedAt) ||
			!validFilename(meta.Filename) || meta.FileSize == nil || *meta.FileSize < 0 {
			return storedMetadata{}, errInvalidMetadata
		}
		if _, _, err := mime.ParseMediaType(meta.ContentType); err != nil {
			return storedMetadata{}, errInvalidMetadata
		}
		if meta.RemovePasswordHash != "" {
			if _, _, ok := passwordDigest(meta.RemovePasswordHash); !ok {
				return storedMetadata{}, errInvalidMetadata
			}
		}
		meta.Size = *meta.FileSize
	case sessionSchema:
		if meta.UserID == "" || len(meta.CredentialHash) != sha256.Size*2 {
			return storedMetadata{}, errInvalidMetadata
		}
	default:
		return storedMetadata{}, errInvalidMetadata
	}
	return meta, nil
}

func (s store) deleteRecord(key storageKey) error {
	if err := s.remove(string(key) + metadataName); err != nil {
		return err
	}
	if _, err := s.root.Stat(string(key) + metadataName); !errors.Is(err, fs.ErrNotExist) {
		if err == nil {
			return errors.New("metadata is still present")
		}
		return err
	}
	if err := s.remove(string(key) + contentName); err != nil {
		return err
	}
	// Remove only the empty directory, so any leftover data remains discoverable by the sweep.
	return s.remove(string(key))
}

func (s store) remove(path string) error {
	err := s.root.Remove(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

func (s store) sweep(ctx context.Context, now time.Time, grace time.Duration) int {
	directory, err := s.root.Open(".")
	if err != nil {
		return 1
	}
	defer directory.Close()
	failures := 0
	for ctx.Err() == nil {
		entries, err := directory.ReadDir(128)
		for _, entry := range entries {
			if ctx.Err() != nil {
				return failures
			}
			name := entry.Name()
			if !entry.IsDir() || len(name) != 64 || strings.ToLower(name) != name {
				continue
			}
			if _, err := hex.DecodeString(name); err != nil {
				continue
			}
			if err := s.sweepRecord(storageKey(name), now, grace); err != nil {
				failures++
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				failures++
			}
			break
		}
	}
	return failures
}

func (s store) sweepRecord(key storageKey, now time.Time, grace time.Duration) error {
	meta, err := s.readMetadata(key)
	if err == nil {
		if !meta.expired(now) {
			return nil
		}
		return s.deleteRecord(key)
	}
	if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, errInvalidMetadata) {
		return err
	}

	candidates := []string{string(key) + metadataName, string(key) + contentName}
	var newest time.Time
	for _, path := range candidates {
		info, err := s.root.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if info.ModTime().After(newest) {
			newest = info.ModTime()
		}
	}
	if newest.IsZero() {
		dir, err := s.root.Lstat(string(key))
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		newest = dir.ModTime()
	}
	if now.Before(newest.Add(grace)) {
		return nil
	}
	if _, err := s.readMetadata(key); !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, errInvalidMetadata) {
		return err
	}
	return s.deleteRecord(key)
}
