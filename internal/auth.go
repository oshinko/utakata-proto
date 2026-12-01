package internal

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"time"
)

const (
	secureSessionCookie = "__Host-utakata-session"
	httpSessionCookie   = "utakata-session"
)

func sessionCookieName(secure bool) string {
	if secure {
		return secureSessionCookie
	}
	return httpSessionCookie
}

func sessionKey(r *http.Request, cookieName string) (storageKey, bool) {
	cookie, err := r.Cookie(cookieName)
	if err != nil {
		return "", false
	}
	return decodeToken(cookie.Value)
}

type uploadCredential struct {
	encoded      string
	salt, digest []byte
}

func (c uploadCredential) fingerprint() string {
	digest := sha256.Sum256([]byte(c.encoded))
	return hex.EncodeToString(digest[:])
}

func (a *application) readUploadUsers() (map[string]uploadCredential, error) {
	data, err := os.ReadFile(a.cfg.uploadUsersFile)
	if err != nil {
		return nil, err
	}
	var hashes map[string]string
	if err := json.Unmarshal(data, &hashes); err != nil || hashes == nil {
		return nil, errors.New("invalid upload users file")
	}
	users := make(map[string]uploadCredential, len(hashes))
	for id, encoded := range hashes {
		salt, digest, ok := passwordDigest(encoded)
		if id == "" || !ok {
			return nil, errors.New("invalid upload user or password hash")
		}
		users[id] = uploadCredential{encoded: encoded, salt: salt, digest: digest}
	}
	return users, nil
}

func requestIsHTTPS(r *http.Request) bool {
	// The reverse proxy must overwrite this header, and the backend must be private.
	return r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"
}

func (a *application) login(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		a.render(w, http.StatusOK, pageData{LoginForm: true})
		return
	}
	if !a.loginRate.allow(20) {
		a.render(w, http.StatusTooManyRequests, pageData{LoginForm: true, Message: "ログイン試行が集中しています。時間をおいてお試しください。"})
		return
	}
	if err := http.NewResponseController(w).SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		a.uploadAuthUnavailable(w)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := r.ParseForm(); err != nil {
		a.render(w, http.StatusBadRequest, pageData{LoginForm: true, Message: "ログインフォームの入力が正しくありません。"})
		return
	}
	users, err := a.readUploadUsers()
	if err != nil {
		a.uploadAuthUnavailable(w)
		return
	}
	id := r.PostForm.Get("userId")
	credential, ok := users[id]
	if !ok || !verifyPassword(r.PostForm.Get("password"), credential.salt, credential.digest) {
		a.render(w, http.StatusForbidden, pageData{LoginForm: true, Message: "ID またはパスワードが正しくありません。"})
		return
	}
	a.startSession(w, r, id, credential.fingerprint())
}

func (a *application) startSession(w http.ResponseWriter, r *http.Request, id, credentialHash string) {
	secure := requestIsHTTPS(r)
	name := sessionCookieName(secure)
	if err := a.endSession(r, name); err != nil {
		a.uploadAuthUnavailable(w)
		return
	}
	expiresAt := time.Now().UTC().Add(a.cfg.uploadSessionTTL)
	sessionToken, err := a.store.createSession(r.Context(), session{UserID: id, CredentialHash: credentialHash}, expiresAt)
	if err != nil {
		a.uploadAuthUnavailable(w)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: name, Value: sessionToken, Path: "/", Expires: expiresAt,
		Secure: secure, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (a *application) requireSession(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key, valid := sessionKey(r, sessionCookieName(requestIsHTTPS(r)))
		if !valid {
			a.requireUploadLogin(w, r)
			return
		}
		meta, err := a.store.readMetadata(key)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, errInvalidMetadata) {
			a.requireUploadLogin(w, r)
			return
		}
		if err != nil {
			a.uploadAuthUnavailable(w)
			return
		}
		if meta.Schema != sessionSchema || meta.expired(time.Now()) {
			a.requireUploadLogin(w, r)
			return
		}
		users, err := a.readUploadUsers()
		if err != nil {
			a.uploadAuthUnavailable(w)
			return
		}
		credential, ok := users[meta.UserID]
		if !ok || credential.fingerprint() != meta.CredentialHash {
			a.requireUploadLogin(w, r)
			return
		}
		next(w, r)
	}
}

func (a *application) requireUploadLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		a.render(w, http.StatusForbidden, pageData{LoginRequired: true, Message: "アップロードにはログインが必要です。"})
		return
	}
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (a *application) logout(w http.ResponseWriter, r *http.Request) {
	secure := requestIsHTTPS(r)
	name := sessionCookieName(secure)
	if err := a.endSession(r, name); err != nil {
		a.uploadAuthUnavailable(w)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: name, Path: "/", MaxAge: -1,
		Secure: secure, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (a *application) endSession(r *http.Request, name string) error {
	key, valid := sessionKey(r, name)
	if !valid {
		return nil
	}
	meta, err := a.store.readMetadata(key)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, errInvalidMetadata) {
		return nil
	}
	if err != nil {
		return err
	}
	if meta.Schema == sessionSchema {
		return a.store.deleteRecord(key)
	}
	return nil
}

func (a *application) uploadAuthUnavailable(w http.ResponseWriter) {
	a.log.Warn("upload authentication storage unavailable")
	a.render(w, http.StatusServiceUnavailable, pageData{Message: "アップロード認証を利用できません。"})
}
