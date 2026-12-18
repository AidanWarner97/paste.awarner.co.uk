package main

import (
	"bytes"
	"crypto/subtle"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed web/*
var assets embed.FS

type session struct {
	CSRF    string
	Expires time.Time
}

type app struct {
	cfg         config
	store       pasteStore
	templates   *template.Template
	uploads     limiter
	logins      limiter
	setups      limiter
	passwords   limiter
	apiAttempts limiter
	authSlots   chan struct{}
	mu          sync.Mutex
	authMu      sync.Mutex
	sessions    map[string]session
	setupToken  string
}

func newApp(c config, s pasteStore) (*app, error) {
	t, err := template.ParseFS(assets, "web/index.html")
	if err != nil {
		return nil, err
	}
	a := &app{cfg: c, store: s, templates: t, authSlots: make(chan struct{}, 2), sessions: make(map[string]session)}
	hash, err := s.adminPassword()
	if err != nil {
		return nil, fmt.Errorf("read administrator: %w", err)
	}
	if hash == "" {
		a.setupToken, err = randomHex(32)
		if err != nil {
			return nil, err
		}
		slog.Warn("initial admin setup required; token is sensitive", "setup_token", a.setupToken)
	} else if err := validateHash(hash); err != nil {
		return nil, fmt.Errorf("invalid stored administrator password hash: %w", err)
	}
	return a, nil
}

type pageData struct {
	Mode, CSRF, Text, ID, Command, Notice string
	Settings                              settings
	Paste                                 paste
	Pastes                                []paste
	Count, Page, NextPage, PrevPage       int
	Bytes                                 int64
	HasNext                               bool
	FullPage                              bool
}

func (a *app) render(w http.ResponseWriter, r *http.Request, data pageData) {
	var err error
	data.Settings, err = a.store.settingsSnapshot()
	if err != nil {
		a.fail(w, r, err)
		return
	}
	u, _ := url.Parse(a.cfg.PublicURL)
	_, port, _ := net.SplitHostPort(a.cfg.TCPAddr)
	data.Command = fmt.Sprintf("cat example.txt | nc -N %s %s", u.Hostname(), port)
	var b bytes.Buffer
	if err := a.templates.ExecuteTemplate(&b, "index.html", data); err != nil {
		a.fail(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if _, err := w.Write(b.Bytes()); err != nil {
		slog.Warn("write page", "error", err)
	}
}

func (a *app) fail(w http.ResponseWriter, r *http.Request, err error) {
	var public *publicError
	if errors.As(err, &public) {
		http.Error(w, public.Message, public.Status)
		return
	}
	slog.Error("request failed", "method", r.Method, "path", r.URL.Path, "error", err)
	http.Error(w, "Internal server error.", 500)
}

func (a *app) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		a.render(w, r, pageData{Mode: "home"})
	})
	mux.HandleFunc("GET /style.css", func(w http.ResponseWriter, r *http.Request) {
		data, err := assets.ReadFile("web/style.css")
		if err != nil {
			a.fail(w, r, err)
			return
		}
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
		w.Write(data)
	})
	mux.HandleFunc("GET /theme.css", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
		settings, err := a.store.settingsSnapshot()
		if err != nil {
			a.fail(w, r, err)
			return
		}
		fmt.Fprintf(w, ":root{--accent:%s}", settings.Accent)
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprintln(w, "ok")
	})
	mux.HandleFunc("POST /paste", a.upload)
	mux.HandleFunc("GET /p/{id}", a.viewPaste)
	mux.HandleFunc("GET /raw/{id}", a.rawPaste)
	mux.HandleFunc("GET /{id}", a.viewPaste)
	mux.HandleFunc("GET /admin/login", func(w http.ResponseWriter, r *http.Request) {
		hash, err := a.store.adminPassword()
		if err != nil {
			a.fail(w, r, err)
			return
		}
		if hash == "" {
			http.Redirect(w, r, "/admin/setup", http.StatusSeeOther)
			return
		}
		a.render(w, r, pageData{Mode: "login"})
	})
	mux.HandleFunc("POST /admin/login", a.login)
	mux.HandleFunc("GET /admin/setup", a.setupPage)
	mux.HandleFunc("POST /admin/setup", a.setup)
	mux.HandleFunc("GET /admin", a.admin)
	mux.HandleFunc("POST /admin/settings", a.saveSettings)
	mux.HandleFunc("POST /admin/delete/{id}", a.deletePaste)
	mux.HandleFunc("POST /admin/logout", a.logout)
	mux.HandleFunc("POST /admin/password", a.changePassword)
	mux.Handle("/api/v1/", a.apiHandler())
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "same-origin")
		w.Header().Set("X-Robots-Tag", "noindex, nofollow, noarchive")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
		w.Header().Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		if strings.HasPrefix(a.cfg.PublicURL, "https://") {
			w.Header().Set("Strict-Transport-Security", "max-age=31536000")
		}
		mux.ServeHTTP(w, r)
	})
}

func (a *app) allowUpload(ip string) error {
	cfg, err := a.store.settingsSnapshot()
	if err != nil {
		return err
	}
	if !cfg.UploadsEnabled {
		return &publicError{503, "Uploads are temporarily paused."}
	}
	if ip == "" {
		return &publicError{400, "Cannot identify upload source."}
	}
	if !a.uploads.allow(ip, cfg.UploadsPerMinute, time.Minute) {
		return &publicError{429, "Upload rate limit reached. Try again in one minute."}
	}
	return nil
}

func (a *app) upload(w http.ResponseWriter, r *http.Request) {
	if origin := r.Header.Get("Origin"); origin != "" && origin != a.cfg.PublicURL {
		http.Error(w, "Cross-origin uploads are not allowed.", 403)
		return
	}
	if err := a.allowUpload(a.cfg.clientIP(r)); err != nil {
		w.Header().Set("Retry-After", "60")
		a.fail(w, r, err)
		return
	}
	cfg, err := a.store.settingsSnapshot()
	if err != nil {
		a.fail(w, r, err)
		return
	}
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		http.Error(w, "Use text/plain or application/x-www-form-urlencoded.", 415)
		return
	}
	var text string
	isForm := media == "application/x-www-form-urlencoded"
	switch media {
	case "text/plain":
		r.Body = http.MaxBytesReader(w, r.Body, cfg.MaxPasteBytes)
		data, err := io.ReadAll(r.Body)
		if err != nil {
			a.bodyError(w, r, err)
			return
		}
		text = string(data)
	case "application/x-www-form-urlencoded":
		r.Body = http.MaxBytesReader(w, r.Body, cfg.MaxPasteBytes*3+1024)
		if err := r.ParseForm(); err != nil {
			a.bodyError(w, r, err)
			return
		}
		text = r.PostForm.Get("text")
	default:
		http.Error(w, "Use text/plain or application/x-www-form-urlencoded.", 415)
		return
	}
	p, err := a.store.create(text)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	slog.Info("paste created", "id", p.ID, "bytes", p.Size, "transport", "http")
	if isForm {
		http.Redirect(w, r, "/"+p.ID, http.StatusSeeOther)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Location", a.cfg.PublicURL+"/"+p.ID)
	w.WriteHeader(http.StatusCreated)
	fmt.Fprintln(w, a.cfg.PublicURL+"/"+p.ID)
}

func (a *app) bodyError(w http.ResponseWriter, r *http.Request, err error) {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		http.Error(w, "Request exceeds the configured size limit.", 413)
		return
	}
	slog.Warn("invalid request body", "path", r.URL.Path, "error", err)
	http.Error(w, "Invalid request body.", 400)
}

func (a *app) readPaste(w http.ResponseWriter, r *http.Request) (paste, bool) {
	id := r.PathValue("id")
	if !idPattern.MatchString(id) {
		http.NotFound(w, r)
		return paste{}, false
	}
	p, err := a.store.get(id)
	if errors.Is(err, os.ErrNotExist) {
		http.NotFound(w, r)
		return paste{}, false
	}
	if err != nil {
		a.fail(w, r, err)
		return paste{}, false
	}
	return p, true
}

func (a *app) rawPaste(w http.ResponseWriter, r *http.Request) {
	p, ok := a.readPaste(w, r)
	if !ok {
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", `inline; filename="`+p.ID+`.txt"`)
	fmt.Fprint(w, p.Text)
}

func (a *app) viewPaste(w http.ResponseWriter, r *http.Request) {
	p, ok := a.readPaste(w, r)
	if ok {
		a.render(w, r, pageData{Mode: "paste", Paste: p, FullPage: r.URL.Query().Get("full") == "1"})
	}
}

func (a *app) login(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Origin") != a.cfg.PublicURL {
		http.Error(w, "Invalid form origin.", 403)
		return
	}
	if !a.logins.allow(a.cfg.clientIP(r), 5, 15*time.Minute) {
		w.Header().Set("Retry-After", "900")
		http.Error(w, "Too many login attempts. Try again in 15 minutes.", 429)
		return
	}
	select {
	case a.authSlots <- struct{}{}:
		defer func() { <-a.authSlots }()
	default:
		http.Error(w, "Login is busy. Try again shortly.", 503)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8192)
	if err := r.ParseForm(); err != nil {
		a.bodyError(w, r, err)
		return
	}
	a.authMu.Lock()
	defer a.authMu.Unlock()
	hash, err := a.store.adminPassword()
	if err != nil {
		a.fail(w, r, err)
		return
	}
	if hash == "" || !checkPassword(hash, r.PostForm.Get("password")) {
		slog.Warn("admin login rejected")
		http.Error(w, "Invalid password.", 401)
		return
	}
	token, err := randomHex(32)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	csrf, err := randomHex(32)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	a.mu.Lock()
	for key, sess := range a.sessions {
		if !time.Now().Before(sess.Expires) {
			delete(a.sessions, key)
		}
	}
	if old, err := r.Cookie("apaste_session"); err == nil {
		delete(a.sessions, old.Value)
	}
	if len(a.sessions) >= 128 {
		a.mu.Unlock()
		http.Error(w, "Admin session limit reached.", 503)
		return
	}
	a.sessions[token] = session{CSRF: csrf, Expires: time.Now().Add(8 * time.Hour)}
	a.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: "apaste_session", Value: token, Path: "/admin", HttpOnly: true, Secure: strings.HasPrefix(a.cfg.PublicURL, "https://"), SameSite: http.SameSiteStrictMode, MaxAge: 8 * 3600})
	slog.Info("admin signed in")
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

func (a *app) setupPage(w http.ResponseWriter, r *http.Request) {
	hash, err := a.store.adminPassword()
	if err != nil {
		a.fail(w, r, err)
		return
	}
	if hash != "" {
		http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
		return
	}
	a.render(w, r, pageData{Mode: "setup"})
}

func (a *app) setup(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Origin") != a.cfg.PublicURL {
		http.Error(w, "Invalid form origin.", 403)
		return
	}
	if !a.setups.allow(a.cfg.clientIP(r), 5, 15*time.Minute) {
		w.Header().Set("Retry-After", "900")
		http.Error(w, "Too many attempts. Try again in 15 minutes.", 429)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8192)
	if err := r.ParseForm(); err != nil {
		a.bodyError(w, r, err)
		return
	}
	a.authMu.Lock()
	defer a.authMu.Unlock()
	existing, err := a.store.adminPassword()
	if err != nil {
		a.fail(w, r, err)
		return
	}
	if existing != "" {
		http.Error(w, "Administrator is already configured.", 409)
		return
	}
	if a.setupToken == "" || subtle.ConstantTimeCompare([]byte(a.setupToken), []byte(r.PostForm.Get("token"))) != 1 {
		http.Error(w, "Invalid setup token.", 403)
		return
	}
	password := r.PostForm.Get("password")
	if password != r.PostForm.Get("confirm") {
		http.Error(w, "Passwords do not match.", 400)
		return
	}
	hash, err := passwordHash(password)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	if err := a.store.createAdmin(hash); err != nil {
		a.fail(w, r, err)
		return
	}
	a.setupToken = ""
	slog.Info("initial administrator configured")
	http.Redirect(w, r, "/admin/login?setup=done", http.StatusSeeOther)
}

func (a *app) changePassword(w http.ResponseWriter, r *http.Request) {
	if _, ok := a.authorize(w, r); !ok {
		return
	}
	if !a.passwords.allow(a.cfg.clientIP(r), 5, 15*time.Minute) {
		w.Header().Set("Retry-After", "900")
		http.Error(w, "Too many attempts. Try again in 15 minutes.", 429)
		return
	}
	select {
	case a.authSlots <- struct{}{}:
		defer func() { <-a.authSlots }()
	default:
		http.Error(w, "Password change is busy. Try again shortly.", 503)
		return
	}
	a.authMu.Lock()
	defer a.authMu.Unlock()
	old, err := a.store.adminPassword()
	if err != nil {
		a.fail(w, r, err)
		return
	}
	if !checkPassword(old, r.PostForm.Get("current_password")) {
		http.Error(w, "Invalid current password.", 401)
		return
	}
	password := r.PostForm.Get("password")
	if password != r.PostForm.Get("confirm") {
		http.Error(w, "Passwords do not match.", 400)
		return
	}
	hash, err := passwordHash(password)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	updated, err := a.store.changeAdmin(old, hash)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	if !updated {
		http.Error(w, "Administrator password changed; sign in again.", 409)
		return
	}
	a.mu.Lock()
	clear(a.sessions)
	a.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: "apaste_session", Path: "/admin", MaxAge: -1, HttpOnly: true, Secure: strings.HasPrefix(a.cfg.PublicURL, "https://"), SameSite: http.SameSiteStrictMode})
	slog.Info("administrator password changed; sessions revoked")
	http.Redirect(w, r, "/admin/login?password=changed", http.StatusSeeOther)
}

func (a *app) authorize(w http.ResponseWriter, r *http.Request) (session, bool) {
	cookie, err := r.Cookie("apaste_session")
	if err != nil {
		http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
		return session{}, false
	}
	a.mu.Lock()
	sess, ok := a.sessions[cookie.Value]
	if ok && !time.Now().Before(sess.Expires) {
		delete(a.sessions, cookie.Value)
		ok = false
	}
	a.mu.Unlock()
	if !ok {
		http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
		return session{}, false
	}
	if r.Method == http.MethodPost {
		r.Body = http.MaxBytesReader(w, r.Body, 8192)
		if err := r.ParseForm(); err != nil {
			a.bodyError(w, r, err)
			return session{}, false
		}
		if r.Header.Get("Origin") != a.cfg.PublicURL || subtle.ConstantTimeCompare([]byte(sess.CSRF), []byte(r.PostForm.Get("csrf"))) != 1 {
			http.Error(w, "Invalid form token or origin. Reload the admin page.", 403)
			return session{}, false
		}
	}
	return sess, true
}

func (a *app) admin(w http.ResponseWriter, r *http.Request) {
	sess, ok := a.authorize(w, r)
	if !ok {
		return
	}
	page := 0
	if value := r.URL.Query().Get("page"); value != "" {
		n, err := strconv.Atoi(value)
		if err != nil || n < 0 || n > 2000 {
			http.Error(w, "Invalid page.", 400)
			return
		}
		page = n
	}
	pastes, count, size, err := a.store.listPastes(page)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	notice := ""
	switch r.URL.Query().Get("done") {
	case "settings":
		notice = "Settings saved."
	case "delete":
		notice = "Paste deleted."
	}
	a.render(w, r, pageData{Mode: "admin", CSRF: sess.CSRF, Pastes: pastes, Count: count, Bytes: size, Page: page, NextPage: page + 1, PrevPage: page - 1, HasNext: (page+1)*50 < count, Notice: notice})
}

func (a *app) saveSettings(w http.ResponseWriter, r *http.Request) {
	if _, ok := a.authorize(w, r); !ok {
		return
	}
	s := settings{Name: r.PostForm.Get("name"), Welcome: r.PostForm.Get("welcome"), Accent: r.PostForm.Get("accent"), UploadsEnabled: r.PostForm.Get("uploads_enabled") == "on"}
	fields := []struct {
		name string
		dest *int64
	}{
		{"max_paste_bytes", &s.MaxPasteBytes}, {"max_storage_bytes", &s.MaxStorageBytes},
	}
	for _, field := range fields {
		n, err := strconv.ParseInt(r.PostForm.Get(field.name), 10, 64)
		if err != nil {
			http.Error(w, "Invalid number: "+field.name, 400)
			return
		}
		*field.dest = n
	}
	intFields := []struct {
		name string
		dest *int
	}{
		{"max_pastes", &s.MaxPastes}, {"expiry_hours", &s.ExpiryHours}, {"uploads_per_minute", &s.UploadsPerMinute},
	}
	for _, field := range intFields {
		n, err := strconv.Atoi(r.PostForm.Get(field.name))
		if err != nil {
			http.Error(w, "Invalid number: "+field.name, 400)
			return
		}
		*field.dest = n
	}
	if err := a.store.saveSettings(s); err != nil {
		a.fail(w, r, err)
		return
	}
	slog.Info("admin updated settings")
	http.Redirect(w, r, "/admin?done=settings", http.StatusSeeOther)
}

func (a *app) deletePaste(w http.ResponseWriter, r *http.Request) {
	if _, ok := a.authorize(w, r); !ok {
		return
	}
	id := r.PathValue("id")
	if !idPattern.MatchString(id) {
		http.NotFound(w, r)
		return
	}
	if err := a.store.delete(id); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			http.NotFound(w, r)
		} else {
			a.fail(w, r, err)
		}
		return
	}
	slog.Info("admin deleted paste", "id", id)
	http.Redirect(w, r, "/admin?done=delete", http.StatusSeeOther)
}

func (a *app) logout(w http.ResponseWriter, r *http.Request) {
	if _, ok := a.authorize(w, r); !ok {
		return
	}
	cookie, _ := r.Cookie("apaste_session")
	a.mu.Lock()
	delete(a.sessions, cookie.Value)
	a.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: "apaste_session", Path: "/admin", Value: "", MaxAge: -1, HttpOnly: true, Secure: strings.HasPrefix(a.cfg.PublicURL, "https://"), SameSite: http.SameSiteStrictMode})
	http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
}
