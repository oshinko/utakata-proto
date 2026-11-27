package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

func testApp(t *testing.T) *application {
	t.Helper()
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	cfg := settings{
		maxFile: 1024, maxRequest: 4096,
		defaultTTL: time.Hour, maxTTL: 24 * time.Hour, uploadTimeout: time.Minute, grace: time.Hour,
	}
	return newApplication(cfg, store{root: root}, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func uploadRequest(t *testing.T, filename, content, password string, expiry time.Time) *http.Request {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, err := form.CreateFormFile("file", filename)
	if err == nil {
		_, err = io.WriteString(part, content)
	}
	if err == nil && password != "" {
		err = form.WriteField("password", password)
	}
	if err == nil {
		err = form.WriteField("expiresAt", expiry.Format(time.RFC3339Nano))
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/shares", &body)
	request.Header.Set("Content-Type", form.FormDataContentType())
	return request
}

func TestShareLifecycleThroughHTTP(t *testing.T) {
	app := testApp(t)
	handler := app.routes()
	const filename = "日本語 <example>.html"
	const content = "<html>example</html>"
	const password = "a漢12"
	expiry := time.Now().Add(time.Hour).In(time.FixedZone("JST", 9*60*60)).Truncate(time.Second)

	upload := httptest.NewRecorder()
	handler.ServeHTTP(upload, uploadRequest(t, filename, content, password, expiry))
	if upload.Code != http.StatusSeeOther {
		t.Fatalf("upload = %d, want 303", upload.Code)
	}
	share := upload.Header().Get("Location")
	key, ok := decodeToken(strings.TrimPrefix(share, "/"))
	if !ok {
		t.Fatal("upload did not return a canonical token")
	}
	meta, err := app.store.readMetadata(key)
	if err != nil || meta.Filename != filename || !meta.ExpiresAt.Equal(expiry) || meta.ExpiresAt.Location() != time.UTC ||
		meta.RemovePasswordHash == "" || strings.Contains(meta.RemovePasswordHash, password) {
		t.Fatalf("unexpected stored metadata: %v", err)
	}

	view := httptest.NewRecorder()
	handler.ServeHTTP(view, httptest.NewRequest(http.MethodGet, share, nil))
	if view.Code != http.StatusOK || !strings.Contains(view.Body.String(), "日本語 &lt;example&gt;.html") ||
		!strings.Contains(view.Body.String(), `datetime="`+expiry.UTC().Format(time.RFC3339)+`"`) {
		t.Fatalf("share page = %d or filename was not escaped", view.Code)
	}
	download := httptest.NewRecorder()
	handler.ServeHTTP(download, httptest.NewRequest(http.MethodGet, share+"/download", nil))
	disposition, fields, err := mime.ParseMediaType(download.Header().Get("Content-Disposition"))
	if download.Code != http.StatusOK || download.Body.String() != content || err != nil ||
		disposition != "attachment" || fields["filename"] != filename ||
		download.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("download response did not preserve the file as an attachment: %d", download.Code)
	}

	for _, attempt := range []struct {
		password string
		status   int
	}{{"wrong", http.StatusForbidden}, {password, http.StatusOK}} {
		body := url.Values{"password": {attempt.password}}
		request := httptest.NewRequest(http.MethodPost, share+"/delete", strings.NewReader(body.Encode()))
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != attempt.status {
			t.Fatalf("delete = %d, want %d", response.Code, attempt.status)
		}
	}
	if _, err := app.store.root.Stat(string(key)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("deleted share directory remains or could not be checked: %v", err)
	}
	if err := app.store.deleteShare(key); err != nil {
		t.Fatalf("repeat deletion: %v", err)
	}
}

func TestExpiredPasswordlessShareIsBlockedThenRemoved(t *testing.T) {
	app := testApp(t)
	handler := app.routes()
	const token = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	key, _ := decodeToken(token)
	path := "/" + token
	now := time.Now().UTC()
	if _, err := app.store.saveContent(key, strings.NewReader(""), 1); err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path+"/download", nil))
	if response.Code != http.StatusNotFound {
		t.Fatalf("unpublished content response = %d", response.Code)
	}
	meta := metadata{
		SchemaVersion: 1, CreatedAt: now.Add(-2 * time.Hour), ExpiresAt: now.Add(-time.Hour),
		Filename: "empty.txt", ContentType: "text/plain", Size: 0,
	}
	if err := app.store.publish(t.Context(), key, meta); err != nil {
		t.Fatal(err)
	}
	data, err := app.store.root.ReadFile(string(key) + metadataName)
	if err != nil || bytes.Contains(data, []byte("removePasswordHash")) {
		t.Fatalf("passwordless metadata was not saved with the optional key omitted: %v", err)
	}
	for _, route := range []string{path, path + "/download"} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, route, nil))
		if response.Code != http.StatusGone {
			t.Fatalf("expired share response = %d, want 410", response.Code)
		}
	}
	if failures := app.store.sweep(t.Context(), now, app.cfg.grace); failures != 0 {
		t.Fatalf("sweep errors = %d", failures)
	}
	if _, err := app.store.root.Stat(string(key)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("expired share directory remains: %v", err)
	}
}

func TestOversizedUnpublishedUploadIsCollectedAfterGrace(t *testing.T) {
	app := testApp(t)
	response := httptest.NewRecorder()
	app.routes().ServeHTTP(response, uploadRequest(t, "large.txt", strings.Repeat("x", 1025), "", time.Now().Add(time.Hour)))
	if response.Code != http.StatusRequestEntityTooLarge || response.Header().Get("Location") != "" {
		t.Fatalf("oversized upload = %d, expected 413 and no URL", response.Code)
	}
	dir, err := app.store.root.Open(".")
	if err != nil {
		t.Fatal(err)
	}
	entries, err := dir.ReadDir(-1)
	dir.Close()
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected one unpublished share: %v", err)
	}
	content := entries[0].Name() + contentName
	if failures := app.store.sweep(t.Context(), time.Now(), app.cfg.grace); failures != 0 {
		t.Fatalf("early sweep errors = %d", failures)
	}
	if _, err := app.store.root.Stat(content); err != nil {
		t.Fatalf("sweep removed content during grace: %v", err)
	}
	if failures := app.store.sweep(t.Context(), time.Now().Add(2*app.cfg.grace), app.cfg.grace); failures != 0 {
		t.Fatalf("late sweep errors = %d", failures)
	}
	if _, err := app.store.root.Stat(content); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("unpublished content remains beyond grace: %v", err)
	}
}

func TestPartialMetadataStaysUnpublishedAndIsCollectedAfterGrace(t *testing.T) {
	app := testApp(t)
	const token = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	key, _ := decodeToken(token)
	if _, err := app.store.saveContent(key, strings.NewReader("payload"), 7); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	meta := metadata{
		SchemaVersion: 1, CreatedAt: now, ExpiresAt: now.Add(4 * app.cfg.grace),
		Filename: "example.txt", ContentType: "text/plain", Size: 7,
	}
	data, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate interruption after every field was written but before the closing brace.
	if err := app.store.root.WriteFile(string(key)+metadataName, data[:len(data)-1], 0600); err != nil {
		t.Fatal(err)
	}

	handler := app.routes()
	for _, path := range []string{"/" + token, "/" + token + "/download"} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusNotFound {
			t.Fatalf("partial metadata response = %d, want 404", response.Code)
		}
	}
	if failures := app.store.sweep(t.Context(), now, app.cfg.grace); failures != 0 {
		t.Fatalf("early sweep errors = %d", failures)
	}
	for _, name := range []string{metadataName, contentName} {
		if _, err := app.store.root.Stat(string(key) + name); err != nil {
			t.Fatalf("sweep removed %s before grace: %v", name, err)
		}
	}
	if failures := app.store.sweep(t.Context(), now.Add(2*app.cfg.grace), app.cfg.grace); failures != 0 {
		t.Fatalf("late sweep errors = %d", failures)
	}
	if _, err := app.store.root.Stat(string(key)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("partial share was not collected: %v", err)
	}
}

func TestSweepRetainsMetadataSavedWithoutIssuingURL(t *testing.T) {
	app := testApp(t)
	key, _ := decodeToken("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
	if _, err := app.store.saveContent(key, strings.NewReader("payload"), 7); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	meta := metadata{
		SchemaVersion: 1, CreatedAt: now, ExpiresAt: now.Add(4 * app.cfg.grace),
		Filename: "example.txt", ContentType: "text/plain", Size: 7,
	}
	if err := app.store.publish(t.Context(), key, meta); err != nil {
		t.Fatal(err)
	}
	if failures := app.store.sweep(t.Context(), now.Add(2*app.cfg.grace), app.cfg.grace); failures != 0 {
		t.Fatalf("sweep errors = %d", failures)
	}
	for _, name := range []string{metadataName, contentName} {
		if _, err := app.store.root.Stat(string(key) + name); err != nil {
			t.Fatalf("sweep removed %s before expiration: %v", name, err)
		}
	}
	if failures := app.store.sweep(t.Context(), meta.ExpiresAt, app.cfg.grace); failures != 0 {
		t.Fatalf("expired sweep errors = %d", failures)
	}
	if _, err := app.store.root.Stat(string(key)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("expired share was not collected: %v", err)
	}
}

func TestSweepDefersMetadataReadErrors(t *testing.T) {
	app := testApp(t)
	key, _ := decodeToken("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
	if _, err := app.store.saveContent(key, strings.NewReader("payload"), 7); err != nil {
		t.Fatal(err)
	}
	// Reading a directory as a file fails before JSON validation.
	if err := app.store.root.Mkdir(string(key)+metadataName, 0700); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(2 * app.cfg.grace)
	if failures := app.store.sweep(t.Context(), now, app.cfg.grace); failures != 1 {
		t.Fatalf("sweep errors = %d, want a deferred read error", failures)
	}
	if _, err := app.store.root.Stat(string(key) + contentName); err != nil {
		t.Fatalf("sweep removed content before confirming metadata: %v", err)
	}
	if err := app.store.root.Remove(string(key) + metadataName); err != nil {
		t.Fatal(err)
	}
	if failures := app.store.sweep(t.Context(), now, app.cfg.grace); failures != 0 {
		t.Fatalf("retry sweep errors = %d", failures)
	}
	if _, err := app.store.root.Stat(string(key)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("orphaned share was not collected after retry: %v", err)
	}
}

func TestRequestLimitAlsoCoversDataAfterTheMultipartForm(t *testing.T) {
	app := testApp(t)
	request := uploadRequest(t, "small.txt", "x", "", time.Now().Add(time.Hour))
	request.Body = io.NopCloser(io.MultiReader(request.Body, strings.NewReader(strings.Repeat("x", 4096))))
	request.ContentLength = -1
	response := httptest.NewRecorder()
	app.routes().ServeHTTP(response, request)
	if response.Code != http.StatusRequestEntityTooLarge || response.Header().Get("Location") != "" {
		t.Fatalf("oversized request = %d, expected 413 and no URL", response.Code)
	}
}

func TestUploadFormAndAbsoluteExpiryValidation(t *testing.T) {
	app := testApp(t)
	handler := app.routes()
	home := httptest.NewRecorder()
	handler.ServeHTTP(home, httptest.NewRequest(http.MethodGet, "/", nil))
	for _, expected := range []string{`1,024 バイト`, `type="datetime-local"`, `minlength="4"`} {
		if !strings.Contains(home.Body.String(), expected) {
			t.Errorf("upload form is missing %q", expected)
		}
	}
	now := time.Now()
	for _, test := range []struct {
		name, password string
		expiry         time.Time
	}{
		{"past expiry", "", now.Add(-time.Minute)},
		{"expiry past the configured limit", "", now.Add(app.cfg.maxTTL + time.Minute)},
		{"three-character password", "a漢1", now.Add(time.Hour)},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, uploadRequest(t, "example.txt", "payload", test.password, test.expiry))
			if response.Code != http.StatusBadRequest || response.Header().Get("Location") != "" {
				t.Fatalf("upload = %d, expected 400 and no URL", response.Code)
			}
		})
	}
}
