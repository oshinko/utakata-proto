package internal

import (
	"bufio"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"html/template"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

//go:embed assets/page.html
var pageSource string

//go:embed assets/favicon.png
var favicon []byte

var pageTemplate = template.Must(template.New("page").Parse(pageSource))

const expiryInputLayout = "2006-01-02T15:04:05"

// Run starts the HTTP server and manages storage cleanup until shutdown.
func Run() error {
	cfg, err := readSettings()
	if err != nil {
		return err
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: cfg.logLevel}))
	if err := os.MkdirAll(cfg.root, 0700); err != nil {
		return err
	}
	root, err := os.OpenRoot(cfg.root)
	if err != nil {
		return err
	}
	defer root.Close()
	app := newApplication(cfg, store{root: root}, logger)
	listener, err := net.Listen("tcp", cfg.addr)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	sweepDone := make(chan struct{})
	go func() {
		defer close(sweepDone)
		ticker := time.NewTicker(cfg.gcInterval)
		defer ticker.Stop()
		for ctx.Err() == nil {
			now := time.Now()
			failures := app.store.sweep(ctx, now, cfg.grace)
			if cfg.uploadUsersFile != "" {
				failures += app.store.sweepUploadSessions(ctx, now, cfg.grace)
			}
			if failures != 0 {
				logger.Warn("storage sweep will retry", "failed_entries", failures)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()

	server := &http.Server{
		Handler:           app.routes(),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	logger.Info("listening", "address", listener.Addr().String())

	select {
	case err = <-served:
		stop()
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err = server.Shutdown(shutdown)
		cancel()
		if err != nil {
			server.Close()
		}
	}
	<-sweepDone
	return err
}

type application struct {
	cfg          settings
	store        store
	log          *slog.Logger
	uploadSlots  chan struct{}
	uploadRate   rateLimit
	loginRate    rateLimit
	deletionRate rateLimit
}

func newApplication(cfg settings, storage store, logger *slog.Logger) *application {
	return &application{cfg: cfg, store: storage, log: logger, uploadSlots: make(chan struct{}, cfg.maxConcurrentUploads)}
}

type rateLimit struct {
	mu     sync.Mutex
	window time.Time
	count  int
}

func (l *rateLimit) allow(limit int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	window := time.Now().Truncate(time.Minute)
	if !l.window.Equal(window) {
		l.window, l.count = window, 0
	}
	if l.count >= limit {
		return false
	}
	l.count++
	return true
}

func (a *application) routes() http.Handler {
	mux := http.NewServeMux()
	if a.cfg.uploadUsersFile == "" {
		mux.HandleFunc("GET /{$}", a.home)
		mux.HandleFunc("POST /shares", a.upload)
	} else {
		sameOrigin := http.NewCrossOriginProtection()
		mux.HandleFunc("GET /{$}", a.requireUploadSession(a.home))
		mux.Handle("POST /shares", sameOrigin.Handler(a.requireUploadSession(a.upload)))
		mux.HandleFunc("GET /login", a.login)
		mux.Handle("POST /login", sameOrigin.Handler(http.HandlerFunc(a.login)))
		mux.Handle("POST /logout", sameOrigin.Handler(http.HandlerFunc(a.logout)))
	}
	mux.HandleFunc("GET /{token}", a.view)
	mux.HandleFunc("GET /{token}/download", a.download)
	mux.HandleFunc("POST /{token}/delete", a.delete)
	mux.HandleFunc("GET /favicon.png", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Write(favicon)
	})
	mux.HandleFunc("GET /robots.txt", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		io.WriteString(w, "User-agent: *\nDisallow: /\n")
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Robots-Tag", "noindex")
		mux.ServeHTTP(w, r)
	})
}

type pageData struct {
	AppName                       string
	Message                       string
	DefaultExpiry, MaxExpiry, Now string
	MaxFile                       string
	Filename, Expires             string
	Size                          string
	ShareURL, SharePath           string
	CanDelete                     bool
	LoginForm, LoginRequired      bool
	CanLogout                     bool
}

func (a *application) render(w http.ResponseWriter, status int, data pageData) {
	data.AppName = a.cfg.appName
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := pageTemplate.Execute(w, data); err != nil {
		a.log.Debug("page response interrupted")
	}
}

func formatByteCount(size int64) string {
	formatted := strconv.FormatInt(size, 10)
	for i := len(formatted) - 3; i > 0; i -= 3 {
		formatted = formatted[:i] + "," + formatted[i:]
	}
	return formatted
}

func (a *application) home(w http.ResponseWriter, r *http.Request) {
	now := time.Now().UTC()
	a.render(w, http.StatusOK, pageData{
		DefaultExpiry: now.Add(a.cfg.defaultTTL).Format(expiryInputLayout),
		MaxExpiry:     now.Add(a.cfg.maxTTL).Format(expiryInputLayout),
		Now:           now.Format(expiryInputLayout),
		MaxFile:       formatByteCount(a.cfg.maxFile),
		CanLogout:     a.cfg.uploadUsersFile != "",
	})
}

func (a *application) upload(w http.ResponseWriter, r *http.Request) {
	if !a.uploadRate.allow(10) {
		a.render(w, http.StatusTooManyRequests, pageData{Message: "アップロードが集中しています。時間をおいてお試しください。"})
		return
	}
	select {
	case a.uploadSlots <- struct{}{}:
		defer func() { <-a.uploadSlots }()
	default:
		a.render(w, http.StatusTooManyRequests, pageData{Message: "同時アップロード数の上限に達しました。"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), a.cfg.uploadTimeout)
	defer cancel()
	deadline, _ := ctx.Deadline()
	if err := http.NewResponseController(w).SetReadDeadline(deadline); err != nil && !errors.Is(err, http.ErrNotSupported) {
		a.render(w, http.StatusInternalServerError, pageData{Message: "アップロードを開始できませんでした。"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, a.cfg.maxRequest)
	form, err := r.MultipartReader()
	if err != nil {
		a.render(w, http.StatusBadRequest, pageData{Message: "アップロードフォームの形式が正しくありません。"})
		return
	}

	var random [32]byte
	rand.Read(random[:])
	token := base64.RawURLEncoding.EncodeToString(random[:])
	key := shareKey(hex.EncodeToString(random[:]))
	meta := metadata{SchemaVersion: 1}
	fields := make(map[string]string, 2)
	for {
		part, err := form.NextRawPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			a.uploadError(w, ctx, err)
			return
		}
		disposition, params, err := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
		if err != nil || disposition != "form-data" {
			a.render(w, http.StatusBadRequest, pageData{Message: "アップロードフォームの項目が正しくありません。"})
			return
		}
		name := params["name"]
		switch name {
		case "file":
			filename := params["filename"]
			if meta.Filename != "" || !validFilename(filename) {
				a.render(w, http.StatusBadRequest, pageData{Message: "有効な名前のファイルを1つ選んでください。"})
				return
			}
			source := bufio.NewReader(part)
			sample, err := source.Peek(512)
			if err != nil && !errors.Is(err, io.EOF) {
				a.uploadError(w, ctx, err)
				return
			}
			meta.Filename, meta.ContentType = filename, http.DetectContentType(sample)
			meta.Size, err = a.store.saveContent(key, source, a.cfg.maxFile)
			if err != nil {
				a.uploadError(w, ctx, err)
				return
			}
		case "expiresAt", "password":
			_, isFile := params["filename"]
			if _, exists := fields[name]; exists || isFile {
				a.render(w, http.StatusBadRequest, pageData{Message: "アップロードフォームの項目が正しくありません。"})
				return
			}
			value, err := io.ReadAll(io.LimitReader(part, maxPasswordBytes+1))
			if err != nil {
				a.uploadError(w, ctx, err)
				return
			}
			if len(value) > maxPasswordBytes {
				a.render(w, http.StatusBadRequest, pageData{Message: "フォームの入力が長すぎます。"})
				return
			}
			fields[name] = string(value)
		default:
			a.render(w, http.StatusBadRequest, pageData{Message: "アップロードフォームに不明な項目があります。"})
			return
		}
	}
	if _, err := io.Copy(io.Discard, r.Body); err != nil {
		a.uploadError(w, ctx, err)
		return
	}
	if meta.Filename == "" {
		a.render(w, http.StatusBadRequest, pageData{Message: "ファイルを1つ選んでください。"})
		return
	}
	expiry := fields["expiresAt"]
	meta.ExpiresAt, err = time.Parse(time.RFC3339Nano, expiry)
	if err != nil {
		// A native form without JavaScript submits the displayed UTC value without an offset.
		if len(expiry) == 16 {
			expiry += ":00"
		}
		meta.ExpiresAt, err = time.Parse(expiryInputLayout, expiry)
	}
	if err != nil {
		a.render(w, http.StatusBadRequest, pageData{Message: "有効期限の日時を指定してください。"})
		return
	}
	if password := fields["password"]; password != "" {
		if !utf8.ValidString(password) || utf8.RuneCountInString(password) < 4 {
			a.render(w, http.StatusBadRequest, pageData{Message: "削除パスワードは4文字以上で指定してください。"})
			return
		}
		meta.RemovePasswordHash, err = hashPassword(password)
		if err != nil {
			a.render(w, http.StatusInternalServerError, pageData{Message: "削除パスワードを設定できませんでした。"})
			return
		}
	}
	meta.CreatedAt = time.Now().UTC()
	meta.ExpiresAt = meta.ExpiresAt.UTC()
	if !meta.ExpiresAt.After(meta.CreatedAt) || meta.ExpiresAt.After(meta.CreatedAt.Add(a.cfg.maxTTL)) {
		a.render(w, http.StatusBadRequest, pageData{Message: "有効期限には、現在より後で上限を超えない日時を指定してください。"})
		return
	}
	if err := a.store.publish(ctx, key, meta); err != nil {
		a.uploadError(w, ctx, err)
		return
	}
	http.Redirect(w, r, "/"+token, http.StatusSeeOther)
}

func (a *application) uploadError(w http.ResponseWriter, ctx context.Context, err error) {
	var requestLimit *http.MaxBytesError
	var pathError *fs.PathError
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded):
		a.render(w, http.StatusRequestTimeout, pageData{Message: "アップロードの制限時間を超えました。"})
	case errors.Is(err, errFileTooLarge), errors.As(err, &requestLimit):
		a.render(w, http.StatusRequestEntityTooLarge, pageData{Message: "ファイルまたはリクエストがサイズ上限を超えました。"})
	case errors.As(err, &pathError):
		a.log.Warn("upload storage operation failed")
		a.render(w, http.StatusInternalServerError, pageData{Message: "ファイルを保存できませんでした。"})
	default:
		a.render(w, http.StatusBadRequest, pageData{Message: "アップロードを完了できませんでした。"})
	}
}

func (a *application) loadShare(w http.ResponseWriter, r *http.Request) (shareKey, metadata, bool) {
	key, valid := decodeToken(r.PathValue("token"))
	if !valid {
		a.render(w, http.StatusNotFound, pageData{Message: "共有が見つかりません。"})
		return "", metadata{}, false
	}
	meta, err := a.store.readMetadata(key)
	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, errInvalidMetadata):
		a.render(w, http.StatusNotFound, pageData{Message: "共有が見つかりません。"})
	case err != nil:
		a.log.Warn("share metadata read failed")
		a.render(w, http.StatusServiceUnavailable, pageData{Message: "共有情報を読み取れませんでした。"})
	case !time.Now().Before(meta.ExpiresAt):
		a.render(w, http.StatusGone, pageData{Message: "共有の有効期限が切れました。"})
	default:
		return key, meta, true
	}
	return "", metadata{}, false
}

func (a *application) view(w http.ResponseWriter, r *http.Request) {
	_, meta, ok := a.loadShare(w, r)
	if !ok {
		return
	}
	sharePath := "/" + r.PathValue("token")
	origin := url.URL{Scheme: "http", Host: r.Host}
	if r.TLS != nil {
		origin.Scheme = "https"
	}
	if a.cfg.baseURL != nil {
		origin = *a.cfg.baseURL
	}
	origin.Path = sharePath
	a.render(w, http.StatusOK, pageData{
		Filename: meta.Filename, Size: formatByteCount(meta.Size), Expires: meta.ExpiresAt.Format(time.RFC3339Nano),
		SharePath: sharePath, ShareURL: origin.String(), CanDelete: meta.RemovePasswordHash != "",
	})
}

func (a *application) download(w http.ResponseWriter, r *http.Request) {
	key, meta, ok := a.loadShare(w, r)
	if !ok {
		return
	}
	content, err := a.store.root.Open(string(key) + contentName)
	if errors.Is(err, fs.ErrNotExist) {
		a.render(w, http.StatusNotFound, pageData{Message: "ファイルが見つかりません。"})
		return
	}
	if err != nil {
		a.log.Warn("share content read failed")
		a.render(w, http.StatusServiceUnavailable, pageData{Message: "ファイルを読み取れませんでした。"})
		return
	}
	defer content.Close()
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": meta.Filename}))
	w.Header().Set("Content-Type", meta.ContentType)
	w.Header().Set("Content-Length", strconv.FormatInt(meta.Size, 10))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		if _, err := io.Copy(w, content); err != nil {
			a.log.Debug("download interrupted")
		}
	}
}

func (a *application) delete(w http.ResponseWriter, r *http.Request) {
	if !a.deletionRate.allow(20) {
		a.render(w, http.StatusTooManyRequests, pageData{Message: "削除の試行が集中しています。時間をおいてお試しください。"})
		return
	}
	key, meta, ok := a.loadShare(w, r)
	if !ok {
		return
	}
	if err := http.NewResponseController(w).SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		a.render(w, http.StatusInternalServerError, pageData{Message: "削除処理を開始できませんでした。"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := r.ParseForm(); err != nil {
		a.render(w, http.StatusBadRequest, pageData{Message: "削除フォームの形式が正しくありません。"})
		return
	}
	if !matchesPassword(r.PostForm.Get("password"), meta.RemovePasswordHash) {
		a.render(w, http.StatusForbidden, pageData{Message: "このパスワードでは共有を削除できません。"})
		return
	}
	if err := a.store.deleteShare(key); err != nil {
		a.log.Warn("share deletion incomplete")
		a.render(w, http.StatusServiceUnavailable, pageData{Message: "削除を確認できませんでした。"})
		return
	}
	a.render(w, http.StatusOK, pageData{Message: "共有を削除しました。"})
}
