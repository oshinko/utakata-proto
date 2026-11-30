package internal

import (
	"bytes"
	"context"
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
	"sync"
	"testing"
	"time"
)

func testApp(t *testing.T) *application {
	t.Helper()
	return testAppWithSettings(t, settings{
		appName: "Utakata",
		maxFile: 1024, maxRequest: 4096, maxConcurrentUploads: 4,
		defaultTTL: time.Hour, maxTTL: 24 * time.Hour, uploadTimeout: time.Minute, grace: time.Hour,
	})
}

func testAppWithSettings(t *testing.T, cfg settings) *application {
	t.Helper()
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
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

func TestAppNameOnHome(t *testing.T) {
	t.Setenv("UPLOAD_USERS_FILE", "")
	for _, test := range []struct {
		name, configured, displayed string
	}{
		{"default", "", "Utakata"},
		{"custom", "開発 & <共有>", "開発 &amp; &lt;共有&gt;"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("APP_NAME", test.configured)
			cfg, err := readSettings()
			if err != nil {
				t.Fatal(err)
			}
			response := httptest.NewRecorder()
			testAppWithSettings(t, cfg).routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/", nil))
			page := response.Body.String()
			if response.Code != http.StatusOK ||
				!strings.Contains(page, "<title>"+test.displayed+" | ファイル共有</title>") ||
				!strings.Contains(page, `<header><a href="/">`+test.displayed+"</a></header>") ||
				!strings.Contains(page, "<h1>ファイルを共有</h1>") {
				t.Fatal("page did not display the service name and existing subtitles")
			}
		})
	}
}

func TestUploadSettings(t *testing.T) {
	for _, key := range []string{"MAX_FILE_SIZE", "UPLOAD_REQUEST_OVERHEAD", "MAX_CONCURRENT_UPLOADS", "UPLOAD_TIMEOUT", "GC_GRACE_PERIOD"} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := readSettings()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.maxFile != 1073741824 || cfg.maxRequest != 1074790400 {
		t.Fatalf("size defaults = %d, %d, want 1073741824, 1074790400", cfg.maxFile, cfg.maxRequest)
	}
	if cfg.maxConcurrentUploads != 4 || cfg.uploadTimeout != 15*time.Minute || cfg.grace != 2*time.Hour {
		t.Fatalf("defaults = %d, %v, %v", cfg.maxConcurrentUploads, cfg.uploadTimeout, cfg.grace)
	}

	t.Setenv("MAX_FILE_SIZE", "4096")
	t.Setenv("UPLOAD_REQUEST_OVERHEAD", "512")
	t.Setenv("MAX_CONCURRENT_UPLOADS", "2")
	t.Setenv("UPLOAD_TIMEOUT", "30m")
	t.Setenv("GC_GRACE_PERIOD", "3h")
	cfg, err = readSettings()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.maxFile != 4096 || cfg.maxRequest != 4608 {
		t.Fatalf("size overrides = %d, %d, want 4096, 4608", cfg.maxFile, cfg.maxRequest)
	}
	if cfg.maxConcurrentUploads != 2 || cfg.uploadTimeout != 30*time.Minute || cfg.grace != 3*time.Hour {
		t.Fatalf("overrides = %d, %v, %v", cfg.maxConcurrentUploads, cfg.uploadTimeout, cfg.grace)
	}

	for _, tc := range []struct {
		name, key, value, message string
	}{
		{"zero request overhead", "UPLOAD_REQUEST_OVERHEAD", "0", "UPLOAD_REQUEST_OVERHEAD must be a positive byte count"},
		{"oversized derived request limit", "MAX_FILE_SIZE", "9223372036854775806", "MAX_FILE_SIZE plus UPLOAD_REQUEST_OVERHEAD must be below"},
		{"zero concurrency", "MAX_CONCURRENT_UPLOADS", "0", "MAX_CONCURRENT_UPLOADS must be a positive integer"},
		{"negative concurrency", "MAX_CONCURRENT_UPLOADS", "-1", "MAX_CONCURRENT_UPLOADS must be a positive integer"},
		{"fractional concurrency", "MAX_CONCURRENT_UPLOADS", "1.5", "MAX_CONCURRENT_UPLOADS must be a positive integer"},
		{"overflowing concurrency", "MAX_CONCURRENT_UPLOADS", "9223372036854775808", "MAX_CONCURRENT_UPLOADS must be a positive integer"},
		{"invalid timeout", "UPLOAD_TIMEOUT", "30", "UPLOAD_TIMEOUT must be a positive duration"},
		{"invalid grace", "GC_GRACE_PERIOD", "-1h", "GC_GRACE_PERIOD must be a positive duration"},
		{"equal durations", "GC_GRACE_PERIOD", "30m", "GC_GRACE_PERIOD must exceed UPLOAD_TIMEOUT"},
		{"short grace", "GC_GRACE_PERIOD", "29m", "GC_GRACE_PERIOD must exceed UPLOAD_TIMEOUT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(tc.key, tc.value)
			if _, err := readSettings(); err == nil || !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("readSettings() error = %v, want %q", err, tc.message)
			}
		})
	}
}

type pausedUploadResponse struct {
	*httptest.ResponseRecorder
	started chan<- struct{}
	resume  <-chan struct{}
}

func (r pausedUploadResponse) SetReadDeadline(time.Time) error {
	r.started <- struct{}{}
	<-r.resume
	return nil
}

func TestConcurrentUploadsRejectExcessRequests(t *testing.T) {
	t.Setenv("MAX_CONCURRENT_UPLOADS", "2")
	cfg, err := readSettings()
	if err != nil {
		t.Fatal(err)
	}
	handler := testAppWithSettings(t, cfg).routes()
	expiry := time.Now().Add(time.Hour)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	started := make(chan struct{}, 2)
	resume := make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	var workers sync.WaitGroup
	defer workers.Wait()
	defer release()

	completed := make(chan int, 2)
	for range 2 {
		request := uploadRequest(t, "file.txt", "content", "", expiry)
		response := pausedUploadResponse{httptest.NewRecorder(), started, resume}
		workers.Go(func() {
			handler.ServeHTTP(response, request)
			completed <- response.Code
		})
	}
	for range 2 {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("two uploads were not admitted")
		}
	}

	excess := make(chan int, 1)
	request := uploadRequest(t, "file.txt", "content", "", expiry)
	workers.Go(func() {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		excess <- response.Code
	})
	select {
	case status := <-excess:
		if status != http.StatusTooManyRequests {
			t.Fatalf("excess upload = %d, want 429", status)
		}
	case <-ctx.Done():
		t.Fatal("excess upload did not return while both slots were held")
	}

	release()
	for range 2 {
		select {
		case status := <-completed:
			if status != http.StatusSeeOther {
				t.Fatalf("admitted upload = %d, want 303", status)
			}
		case <-ctx.Done():
			t.Fatal("admitted uploads did not finish")
		}
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, uploadRequest(t, "file.txt", "content", "", expiry))
	if response.Code != http.StatusSeeOther {
		t.Fatalf("upload after a slot was freed = %d, want 303", response.Code)
	}
}

func TestShareLifecycleThroughHTTP(t *testing.T) {
	app := testApp(t)
	handler := app.routes()
	const filename = "日本語 <example>.html"
	const htmlContent = "<html>example</html>"
	content := htmlContent + strings.Repeat(" ", 1024-len(htmlContent))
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
	if err != nil || meta.Schema != shareSchema || meta.Filename != filename || !meta.ExpiresAt.Equal(expiry) || meta.ExpiresAt.Location() != time.UTC ||
		meta.RemovePasswordHash == "" || strings.Contains(meta.RemovePasswordHash, password) {
		t.Fatalf("unexpected stored metadata: %v", err)
	}

	view := httptest.NewRecorder()
	handler.ServeHTTP(view, httptest.NewRequest(http.MethodGet, share, nil))
	if view.Code != http.StatusOK || !strings.Contains(view.Body.String(), "日本語 &lt;example&gt;.html") ||
		!strings.Contains(view.Body.String(), `datetime="`+expiry.UTC().Format(time.RFC3339)+`"`) {
		t.Fatalf("share page = %d or filename was not escaped", view.Code)
	}
	if !strings.Contains(view.Body.String(), "<dd>1,024 バイト</dd>") {
		t.Fatal("share page did not format the file size with a thousands separator")
	}
	download := httptest.NewRecorder()
	handler.ServeHTTP(download, httptest.NewRequest(http.MethodGet, share+"/download", nil))
	disposition, fields, err := mime.ParseMediaType(download.Header().Get("Content-Disposition"))
	if download.Code != http.StatusOK || download.Body.String() != content || err != nil ||
		disposition != "attachment" || fields["filename"] != filename ||
		download.Header().Get("X-Content-Type-Options") != "nosniff" ||
		download.Header().Get("Content-Length") != "1024" {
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
	if err := app.store.deleteRecord(key); err != nil {
		t.Fatalf("repeat deletion: %v", err)
	}
}

func TestExpiredPasswordlessShareIsBlockedThenRemoved(t *testing.T) {
	app := testApp(t)
	handler := app.routes()
	const token = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	key, _ := decodeToken(token)
	if key != "66687aadf862bd776c8fc18b8e9f8e20089714856ee233b3902a591d0d5f2925" {
		t.Fatalf("storage key = %q, want SHA-256 of the decoded token", key)
	}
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
	meta := shareMetadata{
		metadata: metadata{ExpiresAt: now.Add(-time.Hour)}, CreatedAt: now.Add(-2 * time.Hour),
		Filename: "empty.txt", ContentType: "text/plain", Size: 0,
	}
	if err := app.store.publish(t.Context(), key, meta); err != nil {
		t.Fatal(err)
	}
	data, err := app.store.root.ReadFile(string(key) + metadataName)
	if err != nil || bytes.Contains(data, []byte("removePasswordHash")) || !bytes.Contains(data, []byte(`"schema":"share/v0"`)) {
		t.Fatalf("passwordless metadata was not saved with the optional key omitted: %v", err)
	}
	for _, route := range []string{path, path + "/download"} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, route, nil))
		if response.Code != http.StatusGone {
			t.Fatalf("expired share response = %d, want 410", response.Code)
		}
	}
	sessionToken, err := app.store.createSession(t.Context(), session{
		UserID: "alice", CredentialHash: strings.Repeat("0", 64),
	}, meta.ExpiresAt)
	if err != nil {
		t.Fatal(err)
	}
	sessionKey, _ := decodeToken(sessionToken)
	if failures := app.store.sweep(t.Context(), now, app.cfg.grace); failures != 0 {
		t.Fatalf("sweep errors = %d", failures)
	}
	if _, err := app.store.root.Stat(string(key)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("expired share directory remains: %v", err)
	}
	if _, err := app.store.root.Stat(string(sessionKey)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("expired session directory remains: %v", err)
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
	meta := shareMetadata{
		metadata: metadata{Schema: shareSchema, ExpiresAt: now.Add(4 * app.cfg.grace)}, CreatedAt: now,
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

func TestShareMetadataRequiresRecognizedSchema(t *testing.T) {
	app := testApp(t)
	handler := app.routes()
	now := time.Now().UTC()
	for _, schema := range []string{"", "other", "share", "share/v1"} {
		token, key := issueToken()
		if _, err := app.store.saveContent(key, strings.NewReader("payload"), 7); err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(struct {
			Schema      string    `json:"schema,omitempty"`
			CreatedAt   time.Time `json:"createdAt"`
			ExpiresAt   time.Time `json:"expiresAt"`
			Filename    string    `json:"filename"`
			ContentType string    `json:"contentType"`
			Size        int64     `json:"size"`
		}{schema, now, now.Add(time.Hour), "example.txt", "text/plain", 7})
		if err != nil {
			t.Fatal(err)
		}
		if err := app.store.writeMetadata(t.Context(), key, data); err != nil {
			t.Fatal(err)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/"+token, nil))
		if response.Code != http.StatusNotFound {
			t.Fatalf("share with schema %q returned %d, want 404", schema, response.Code)
		}
	}
}

func TestSweepRetainsMetadataSavedWithoutIssuingURL(t *testing.T) {
	app := testApp(t)
	key, _ := decodeToken("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
	if _, err := app.store.saveContent(key, strings.NewReader("payload"), 7); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	meta := shareMetadata{
		metadata: metadata{ExpiresAt: now.Add(4 * app.cfg.grace)}, CreatedAt: now,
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
