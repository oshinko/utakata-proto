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
	secureUploadSessionCookie = "__Host-utakata-upload-session"
	httpUploadSessionCookie   = "utakata-upload-session"
)

func uploadSessionCookieName(secure bool) string {
	if secure {
		return secureUploadSessionCookie
	}
	return httpUploadSessionCookie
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
		a.render(w, http.StatusForbidden, pageData{LoginForm: true, Message: "利用者 ID またはパスワードが正しくありません。"})
		return
	}
	a.startUploadSession(w, r, id, credential.fingerprint())
}

func (a *application) startUploadSession(w http.ResponseWriter, r *http.Request, id, credentialHash string) {
	secure := requestIsHTTPS(r)
	name := uploadSessionCookieName(secure)
	if cookie, err := r.Cookie(name); err == nil && len(cookie.Value) == 43 {
		if err := a.store.remove(uploadSessionPath(cookie.Value)); err != nil {
			a.uploadAuthUnavailable(w)
			return
		}
	}
	session := uploadSession{
		UserID: id, CredentialHash: credentialHash,
		ExpiresAt: time.Now().UTC().Add(a.cfg.uploadSessionTTL),
	}
	token, err := a.store.createUploadSession(session)
	if err != nil {
		a.uploadAuthUnavailable(w)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: name, Value: token, Path: "/", Expires: session.ExpiresAt,
		Secure: secure, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (a *application) requireUploadSession(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie(uploadSessionCookieName(requestIsHTTPS(r)))
		if err != nil || len(cookie.Value) != 43 {
			a.requireUploadLogin(w, r)
			return
		}
		session, err := a.store.readUploadSession(uploadSessionPath(cookie.Value))
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, errInvalidUploadSession) {
			a.requireUploadLogin(w, r)
			return
		}
		if err != nil {
			a.uploadAuthUnavailable(w)
			return
		}
		if !time.Now().Before(session.ExpiresAt) {
			a.requireUploadLogin(w, r)
			return
		}
		users, err := a.readUploadUsers()
		if err != nil {
			a.uploadAuthUnavailable(w)
			return
		}
		credential, ok := users[session.UserID]
		if !ok || credential.fingerprint() != session.CredentialHash {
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
	name := uploadSessionCookieName(secure)
	if cookie, err := r.Cookie(name); err == nil && len(cookie.Value) == 43 {
		if err := a.store.remove(uploadSessionPath(cookie.Value)); err != nil {
			a.uploadAuthUnavailable(w)
			return
		}
	}
	http.SetCookie(w, &http.Cookie{
		Name: name, Path: "/", MaxAge: -1,
		Secure: secure, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (a *application) uploadAuthUnavailable(w http.ResponseWriter) {
	a.log.Warn("upload authentication storage unavailable")
	a.render(w, http.StatusServiceUnavailable, pageData{Message: "アップロード認証を利用できません。"})
}
