package internal

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestUploadPasswordCommand(t *testing.T) {
	var output bytes.Buffer
	if err := GenerateUploadPassword(nil, strings.NewReader("ignored"), &output); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(output.String(), "\n")
	if len(lines) != 3 || lines[2] != "" || !strings.HasPrefix(lines[0], "Password: ") || !strings.HasPrefix(lines[1], "Hash: ") {
		t.Fatal("expected separate password and hash lines")
	}
	password := strings.TrimPrefix(lines[0], "Password: ")
	encoded := strings.TrimPrefix(lines[1], "Hash: ")
	if len(password) != 20 || strings.ContainsFunc(password, func(r rune) bool { return r < '!' || r > '~' }) ||
		!strings.ContainsAny(password, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") ||
		!strings.ContainsAny(password, "abcdefghijklmnopqrstuvwxyz") ||
		!strings.ContainsAny(password, "0123456789") ||
		!strings.ContainsFunc(password, func(r rune) bool {
			return r < '0' || ('9' < r && r < 'A') || ('Z' < r && r < 'a') || 'z' < r
		}) || !matchesPassword(password, encoded) {
		t.Fatal("generated password did not match the requested format or hash")
	}

	output.Reset()
	args := []string{"--stdin"}
	if err := GenerateUploadPassword(args, strings.NewReader("too short\n"), &output); err == nil || output.Len() != 0 {
		t.Fatal("short password was accepted or produced output")
	}
	const manual = " パスワードの長さを確かめる文字列 "
	if err := GenerateUploadPassword(args, strings.NewReader(manual+"\r\n"), &output); err != nil {
		t.Fatal(err)
	}
	firstHash := strings.TrimSuffix(output.String(), "\n")
	if strings.Contains(firstHash, "\n") || !matchesPassword(manual, firstHash) {
		t.Fatal("stdin did not preserve the password or produced more than one line")
	}
	output.Reset()
	if err := GenerateUploadPassword(args, strings.NewReader(manual), &output); err != nil {
		t.Fatal(err)
	}
	if firstHash == strings.TrimSuffix(output.String(), "\n") {
		t.Fatal("generating the same password reused its salt")
	}
}

func TestUploadAuthenticationLifecycle(t *testing.T) {
	app := testApp(t)
	app.cfg.uploadUsersFile = filepath.Join(t.TempDir(), "upload-users.json")
	app.cfg.uploadSessionTTL = 8 * time.Hour
	handler := app.routes()
	users := make(map[string]string)
	const password = "test password with spaces"
	for _, id := range []string{"alice", "bob"} {
		hash, err := hashPassword(password)
		if err != nil {
			t.Fatal(err)
		}
		users[id] = hash
	}
	writeUsers := func() {
		t.Helper()
		data, err := json.Marshal(users)
		if err == nil {
			err = os.WriteFile(app.cfg.uploadUsersFile, data, 0600)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	writeUsers()

	check := func(request *http.Request, cookie *http.Cookie, status int) *httptest.ResponseRecorder {
		t.Helper()
		request.Host = "localhost:8080"
		request.RemoteAddr = "127.0.0.1:43210"
		if cookie != nil {
			request.AddCookie(cookie)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != status {
			t.Fatalf("%s %s = %d, want %d", request.Method, request.URL.Path, response.Code, status)
		}
		return response
	}
	login := func(id, secret string) *http.Request {
		fields := url.Values{"userId": {id}, "password": {secret}}
		request := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(fields.Encode()))
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return request
	}
	newShare := func() *http.Request {
		return uploadRequest(t, "file.txt", "shared data", "1234", time.Now().Add(time.Hour))
	}
	getHome := func() *http.Request { return httptest.NewRequest(http.MethodGet, "/", nil) }
	if response := check(getHome(), nil, http.StatusSeeOther); response.Header().Get("Location") != "/login" {
		t.Fatal("home did not redirect to login")
	}
	page := check(httptest.NewRequest(http.MethodGet, "/login", nil), nil, http.StatusOK)
	if !strings.Contains(page.Body.String(), `action="/login"`) {
		t.Fatal("login page has no login form")
	}
	check(newShare(), nil, http.StatusForbidden)
	check(login("alice", "wrong"), nil, http.StatusForbidden)
	crossOrigin := login("alice", password)
	crossOrigin.Header.Set("Origin", "https://other.example")
	check(crossOrigin, nil, http.StatusForbidden)

	signIn := func(id string) *http.Cookie {
		t.Helper()
		response := check(login(id, password), nil, http.StatusSeeOther)
		cookies := response.Result().Cookies()
		if response.Header().Get("Location") != "/" || len(cookies) != 1 || cookies[0].Name != httpSessionCookie ||
			!cookies[0].HttpOnly || cookies[0].Secure || cookies[0].SameSite != http.SameSiteLaxMode ||
			time.Until(cookies[0].Expires) < 7*time.Hour {
			t.Fatal("login did not return the expected redirect and session cookie")
		}
		return cookies[0]
	}
	alice := signIn("alice")
	bob := signIn("bob")
	sessionKey, valid := decodeToken(alice.Value)
	if !valid {
		t.Fatal("login did not issue a canonical session token")
	}
	data, err := app.store.root.ReadFile(string(sessionKey) + metadataName)
	if err != nil || !bytes.Contains(data, []byte(`"schema":"session/v0"`)) {
		t.Fatalf("session metadata does not have the expected path or schema: %v", err)
	}
	if _, err := app.store.root.Stat(string(sessionKey) + contentName); !os.IsNotExist(err) {
		t.Fatalf("session unexpectedly has content: %v", err)
	}
	// The schema, rather than the presence of content, determines how a token can be used.
	if err := app.store.root.WriteFile(string(sessionKey)+contentName, []byte("stray content"), 0600); err != nil {
		t.Fatal(err)
	}
	// A fresh application has no memory of the session.
	handler = newApplication(app.cfg, app.store, app.log).routes()
	check(getHome(), alice, http.StatusOK)
	check(httptest.NewRequest(http.MethodGet, "/"+alice.Value, nil), nil, http.StatusNotFound)
	check(httptest.NewRequest(http.MethodGet, "/"+alice.Value+"/download", nil), nil, http.StatusNotFound)
	check(httptest.NewRequest(http.MethodPost, "/"+alice.Value+"/delete", nil), nil, http.StatusNotFound)
	path := check(newShare(), alice, http.StatusSeeOther).Header().Get("Location")
	shareAsSession := &http.Cookie{Name: httpSessionCookie, Value: strings.TrimPrefix(path, "/")}
	check(getHome(), shareAsSession, http.StatusSeeOther)
	check(newShare(), shareAsSession, http.StatusForbidden)
	check(httptest.NewRequest(http.MethodPost, "/logout", nil), shareAsSession, http.StatusSeeOther)
	check(login("alice", password), shareAsSession, http.StatusSeeOther)
	check(httptest.NewRequest(http.MethodGet, path, nil), nil, http.StatusOK)
	check(httptest.NewRequest(http.MethodGet, path+"/download", nil), nil, http.StatusOK)

	if err := os.Remove(app.cfg.uploadUsersFile); err != nil {
		t.Fatal(err)
	}
	check(login("alice", password), nil, http.StatusServiceUnavailable)
	check(newShare(), alice, http.StatusServiceUnavailable)
	if err := os.WriteFile(app.cfg.uploadUsersFile, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	check(login("alice", password), nil, http.StatusServiceUnavailable)
	check(newShare(), alice, http.StatusServiceUnavailable)
	check(httptest.NewRequest(http.MethodGet, path+"/download", nil), nil, http.StatusOK)
	replacement, err := hashPassword("replacement test password")
	if err != nil {
		t.Fatal(err)
	}
	users["alice"] = replacement
	writeUsers()
	check(newShare(), alice, http.StatusForbidden)
	check(getHome(), bob, http.StatusOK)
	alice = check(login("alice", "replacement test password"), nil, http.StatusSeeOther).Result().Cookies()[0]
	delete(users, "bob")
	writeUsers()
	check(newShare(), bob, http.StatusForbidden)
	check(getHome(), alice, http.StatusOK)

	removed := check(httptest.NewRequest(http.MethodPost, "/logout", nil), alice, http.StatusSeeOther).Result().Cookies()
	if len(removed) != 1 || removed[0].Name != httpSessionCookie || removed[0].MaxAge >= 0 {
		t.Fatal("logout did not clear the browser cookie")
	}
	check(newShare(), alice, http.StatusForbidden)
	key, _ := decodeToken(alice.Value)
	if _, err := app.store.root.Stat(string(key)); !os.IsNotExist(err) {
		t.Fatalf("logged out session still exists: %v", err)
	}

	credentials, err := app.readUploadUsers()
	if err != nil {
		t.Fatal(err)
	}
	token, err := app.store.createSession(t.Context(), session{
		UserID: "alice", CredentialHash: credentials["alice"].fingerprint(),
	}, time.Now().Add(-time.Second))
	if err != nil {
		t.Fatal(err)
	}
	check(newShare(), &http.Cookie{Name: httpSessionCookie, Value: token}, http.StatusForbidden)
	if failures := app.store.sweep(t.Context(), time.Now(), app.cfg.grace); failures != 0 {
		t.Fatalf("session sweep failed for %d entries", failures)
	}
	expiredKey, _ := decodeToken(token)
	if _, err := fs.Stat(app.store.root.FS(), string(expiredKey)); !os.IsNotExist(err) {
		t.Fatalf("expired session still exists: %v", err)
	}

	body := url.Values{"password": {"1234"}}
	request := httptest.NewRequest(http.MethodPost, path+"/delete", strings.NewReader(body.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	check(request, nil, http.StatusOK)
	check(httptest.NewRequest(http.MethodGet, path, nil), nil, http.StatusNotFound)
}

func TestUploadAuthenticationTransport(t *testing.T) {
	app := testApp(t)
	app.cfg.uploadUsersFile = filepath.Join(t.TempDir(), "upload-users.json")
	app.cfg.uploadSessionTTL = time.Hour
	password, err := hashPassword("transport test password")
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(map[string]string{"alice": password})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(app.cfg.uploadUsersFile, data, 0600); err != nil {
		t.Fatal(err)
	}
	handler := app.routes()
	publicURL := &url.URL{Scheme: "https", Host: "share.example"}
	for _, test := range []struct {
		name, target, peer, forwardedProto string
		baseURL                            *url.URL
		secure                             bool
	}{
		{"direct TLS", "https://share.example/login", "192.0.2.1:1", "", nil, true},
		{"TLS proxy without BASE_URL", "http://share.example/login", "192.0.2.1:1", "https", nil, true},
		{"TLS proxy with a different BASE_URL host", "http://backend.example:8080/login", "192.0.2.1:1", "https", publicURL, true},
		{"proxy without TLS", "http://share.example/login", "192.0.2.1:1", "http", publicURL, false},
		{"nonlocal HTTP", "http://share.example/login", "192.0.2.1:1", "", nil, false},
		{"local HTTP", "http://127.0.0.1/login", "127.0.0.1:1", "", nil, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			app.cfg.baseURL = test.baseURL
			body := url.Values{"userId": {"alice"}, "password": {"transport test password"}}
			request := httptest.NewRequest(http.MethodPost, test.target, strings.NewReader(body.Encode()))
			request.RemoteAddr = test.peer
			request.Header.Set("X-Forwarded-Proto", test.forwardedProto)
			request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != http.StatusSeeOther {
				t.Fatalf("login = %d, want 303", response.Code)
			}
			cookies := response.Result().Cookies()
			wantName := "utakata-session"
			if test.secure {
				wantName = "__Host-utakata-session"
			}
			if len(cookies) != 1 || cookies[0].Name != wantName || cookies[0].Secure != test.secure ||
				cookies[0].Path != "/" || cookies[0].Domain != "" || !cookies[0].HttpOnly {
				t.Fatal("unexpected session cookie")
			}

			sendWithCookie := func(method, path string) *httptest.ResponseRecorder {
				req := httptest.NewRequest(method, request.URL.Scheme+"://"+request.Host+path, nil)
				req.RemoteAddr = test.peer
				req.Header.Set("X-Forwarded-Proto", test.forwardedProto)
				req.AddCookie(cookies[0])
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				return rec
			}
			if home := sendWithCookie(http.MethodGet, "/"); home.Code != http.StatusOK {
				t.Fatalf("current cookie was not accepted: %d", home.Code)
			}
			logout := sendWithCookie(http.MethodPost, "/logout")
			expired := logout.Result().Cookies()
			if logout.Code != http.StatusSeeOther || len(expired) != 1 || expired[0].Name != wantName ||
				expired[0].Path != "/" || expired[0].Secure != test.secure || expired[0].MaxAge >= 0 {
				t.Fatal("logout did not clear the current cookie")
			}
		})
	}
}
