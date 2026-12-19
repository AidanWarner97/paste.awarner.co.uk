package main

import (
	"bytes"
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
	"strings"
	"time"
)

//go:embed web/*
var assets embed.FS

type app struct {
	cfg         config
	store       pasteStore
	templates   *template.Template
	uploads     limiter
	apiAttempts limiter
}

func newApp(c config, s pasteStore) (*app, error) {
	t, err := template.ParseFS(assets, "web/index.html")
	if err != nil {
		return nil, err
	}

	return &app{cfg: c, store: s, templates: t}, nil
}

type pageData struct {
	Mode, Command string
	Settings      settings
	Paste         paste
	FullPage      bool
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
