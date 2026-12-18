package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

func apiJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		slog.Warn("write API response", "error", err)
	}
}

func (a *app) apiError(w http.ResponseWriter, r *http.Request, err error) {
	var public *publicError
	if errors.As(err, &public) {
		apiJSON(w, public.Status, map[string]string{"error": public.Message})
		return
	}
	slog.Error("API request failed", "method", r.Method, "path", r.URL.Path, "error", err)
	apiJSON(w, http.StatusInternalServerError, map[string]string{"error": "Internal server error."})
}

func (a *app) apiHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/status", func(w http.ResponseWriter, r *http.Request) {
		cfg, err := a.store.settingsSnapshot()
		if err != nil {
			a.apiError(w, r, err)
			return
		}
		_, count, size, err := a.store.listPastes(0)
		if err != nil {
			a.apiError(w, r, err)
			return
		}
		apiJSON(w, 200, map[string]any{"status": "ok", "paste_count": count, "quota_bytes": size, "uploads_enabled": cfg.UploadsEnabled})
	})
	mux.HandleFunc("GET /api/v1/pastes", func(w http.ResponseWriter, r *http.Request) {
		page := 0
		if raw := r.URL.Query().Get("page"); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 0 || n > 2000 {
				apiJSON(w, 400, map[string]string{"error": "Invalid page."})
				return
			}
			page = n
		}
		items, count, size, err := a.store.listPastes(page)
		if err != nil {
			a.apiError(w, r, err)
			return
		}
		if items == nil {
			items = []paste{}
		}
		type metadata struct {
			ID      string    `json:"id"`
			Created time.Time `json:"created"`
			Expires time.Time `json:"expires"`
			Size    int64     `json:"size"`
		}
		pastes := make([]metadata, 0, len(items))
		for _, p := range items {
			pastes = append(pastes, metadata{p.ID, p.Created, p.Expires, p.Size})
		}
		apiJSON(w, 200, map[string]any{"pastes": pastes, "page": page, "total": count, "quota_bytes": size, "has_next": (page+1)*50 < count})
	})
	mux.HandleFunc("GET /api/v1/pastes/{id}", func(w http.ResponseWriter, r *http.Request) {
		p, err := a.apiPaste(r.PathValue("id"))
		if err != nil {
			a.apiError(w, r, err)
			return
		}
		apiJSON(w, 200, p)
	})
	mux.HandleFunc("GET /api/v1/pastes/{id}/text", func(w http.ResponseWriter, r *http.Request) {
		p, err := a.apiPaste(r.PathValue("id"))
		if err != nil {
			a.apiError(w, r, err)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if _, err := io.WriteString(w, p.Text); err != nil {
			slog.Warn("write API paste", "error", err)
		}
	})
	mux.HandleFunc("DELETE /api/v1/pastes/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if !idPattern.MatchString(id) {
			a.apiError(w, r, &publicError{404, "Paste not found."})
			return
		}
		if err := a.store.delete(id); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				err = &publicError{404, "Paste not found."}
			}
			a.apiError(w, r, err)
			return
		}
		slog.Info("API deleted paste", "id", id)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /api/v1/settings", func(w http.ResponseWriter, r *http.Request) {
		value, err := a.store.settingsSnapshot()
		if err != nil {
			a.apiError(w, r, err)
			return
		}
		apiJSON(w, 200, value)
	})
	mux.HandleFunc("PUT /api/v1/settings", func(w http.ResponseWriter, r *http.Request) {
		media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || media != "application/json" {
			apiJSON(w, 415, map[string]string{"error": "Content-Type must be application/json."})
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 8192)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			apiJSON(w, 413, map[string]string{"error": "Request body is too large."})
			return
		}
		var fields map[string]json.RawMessage
		if json.Unmarshal(body, &fields) != nil {
			apiJSON(w, 400, map[string]string{"error": "Invalid JSON settings."})
			return
		}
		for _, key := range []string{"name", "welcome", "accent", "uploads_enabled", "max_paste_bytes", "max_storage_bytes", "max_pastes", "expiry_hours", "uploads_per_minute"} {
			if v, ok := fields[key]; !ok || string(v) == "null" {
				apiJSON(w, 400, map[string]string{"error": "All settings fields are required."})
				return
			}
		}
		var value settings
		decoder := json.NewDecoder(strings.NewReader(string(body)))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&value); err != nil {
			apiJSON(w, 400, map[string]string{"error": "Invalid JSON settings."})
			return
		}
		if err := a.store.saveSettings(value); err != nil {
			a.apiError(w, r, err)
			return
		}
		slog.Info("API updated settings")
		apiJSON(w, 200, value)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.cfg.APIToken == "" {
			apiJSON(w, 503, map[string]string{"error": "Management API is not configured."})
			return
		}
		// Browser access is deliberately not supported for this server-to-server API.
		if r.Header.Get("Origin") != "" {
			apiJSON(w, 403, map[string]string{"error": "Browser-origin API requests are not allowed."})
			return
		}
		auth := r.Header.Get("Authorization")
		supplied := strings.TrimPrefix(auth, "Bearer ")
		expectedHash := sha256.Sum256([]byte(a.cfg.APIToken))
		actualHash := sha256.Sum256([]byte(supplied))
		if !strings.HasPrefix(auth, "Bearer ") || subtle.ConstantTimeCompare(expectedHash[:], actualHash[:]) != 1 {
			if !a.apiAttempts.allow(a.cfg.clientIP(r), 20, time.Minute) {
				w.Header().Set("Retry-After", "60")
				apiJSON(w, 429, map[string]string{"error": "Too many authentication attempts."})
				return
			}
			w.Header().Set("WWW-Authenticate", `Bearer realm="apaste"`)
			apiJSON(w, 401, map[string]string{"error": "Invalid API token."})
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func (a *app) apiPaste(id string) (paste, error) {
	if !idPattern.MatchString(id) {
		return paste{}, &publicError{404, "Paste not found."}
	}
	p, err := a.store.get(id)
	if errors.Is(err, os.ErrNotExist) {
		return paste{}, &publicError{404, "Paste not found."}
	}
	return p, err
}
