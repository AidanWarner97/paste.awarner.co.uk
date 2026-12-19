package main

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

type apiTestStore struct {
	cfg    settings
	pastes map[string]paste
}

func (s *apiTestStore) settingsSnapshot() (settings, error) { return s.cfg, nil }
func (s *apiTestStore) saveSettings(v settings) error {
	if err := v.validate(); err != nil {
		return &publicError{400, err.Error()}
	}
	s.cfg = v
	return nil
}
func (s *apiTestStore) create(text string) (paste, error) {
	p := paste{ID: "aBc123", Text: text, Size: int64(len(text)), Created: time.Now(), Expires: time.Now().Add(time.Hour)}
	s.pastes[p.ID] = p
	return p, nil
}
func (s *apiTestStore) get(id string) (paste, error) {
	p, ok := s.pastes[id]
	if !ok {
		return paste{}, os.ErrNotExist
	}
	return p, nil
}
func (s *apiTestStore) delete(id string) error {
	if _, ok := s.pastes[id]; !ok {
		return os.ErrNotExist
	}
	delete(s.pastes, id)
	return nil
}
func (s *apiTestStore) cleanup(time.Time) error { return nil }
func (s *apiTestStore) listPastes(page int) ([]paste, int, int64, error) {
	var items []paste
	for _, p := range s.pastes {
		p.Text = ""
		items = append(items, p)
	}
	return items, len(items), 0, nil
}
func newAPITestApp(t *testing.T) *app {
	t.Helper()
	a, err := newApp(config{PublicURL: "https://paste.example", TCPAddr: ":9999"}, &apiTestStore{cfg: defaultSettings(), pastes: make(map[string]paste)})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func apiWantStatus(t *testing.T, w *httptest.ResponseRecorder, status int) {
	t.Helper()
	if w.Code != status {
		t.Fatalf("status %d, want %d: %s", w.Code, status, w.Body.String())
	}
}

func apiRequest(a *app, method, path, body, token, origin string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.RemoteAddr = "192.0.2.3:1234"
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	a.handler().ServeHTTP(w, r)
	return w
}

func TestManagementAPI(t *testing.T) {
	a := newAPITestApp(t)
	token := strings.Repeat("a", 64)
	apiWantStatus(t, apiRequest(a, "GET", "/api/v1/status", "", token, ""), 503)
	a.cfg.APIToken = token
	apiWantStatus(t, apiRequest(a, "GET", "/api/v1/status", "", "", ""), 401)
	apiWantStatus(t, apiRequest(a, "GET", "/api/v1/status", "", strings.Repeat("b", 64), ""), 401)
	apiWantStatus(t, apiRequest(a, "GET", "/api/v1/status", "", token, "https://dash.awarner.co.uk"), 403)
	p, err := a.store.create("<script>private paste</script>")
	if err != nil {
		t.Fatal(err)
	}
	w := apiRequest(a, "GET", "/api/v1/status", "", token, "")
	apiWantStatus(t, w, 200)
	var status struct {
		Count   int  `json:"paste_count"`
		Enabled bool `json:"uploads_enabled"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil || status.Count != 1 || !status.Enabled {
		t.Fatalf("invalid status: %s %v", w.Body, err)
	}
	w = apiRequest(a, "GET", "/api/v1/pastes", "", token, "")
	apiWantStatus(t, w, 200)
	if !strings.Contains(w.Body.String(), p.ID) || strings.Contains(w.Body.String(), p.Text) {
		t.Fatalf("list must contain metadata only: %s", w.Body)
	}
	w = apiRequest(a, "GET", "/api/v1/pastes/"+p.ID, "", token, "")
	apiWantStatus(t, w, 200)
	var got paste
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.Text != p.Text {
		t.Fatalf("paste mismatch: %v", err)
	}
	w = apiRequest(a, "GET", "/api/v1/pastes/"+p.ID+"/text", "", token, "")
	apiWantStatus(t, w, 200)
	if w.Body.String() != p.Text || w.Header().Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Fatal("API text endpoint did not preserve the paste")
	}
	apiWantStatus(t, apiRequest(a, "GET", "/api/v1/pastes?page=-1", "", token, ""), 400)
	apiWantStatus(t, apiRequest(a, "GET", "/api/v1/pastes/invalid", "", token, ""), 404)
	w = apiRequest(a, "GET", "/api/v1/settings", "", token, "")
	apiWantStatus(t, w, 200)
	var settings settings
	if err := json.Unmarshal(w.Body.Bytes(), &settings); err != nil {
		t.Fatal(err)
	}
	settings.UploadsEnabled = false
	settings.Name = "API theme"
	data, _ := json.Marshal(settings)
	apiWantStatus(t, apiRequest(a, "PUT", "/api/v1/settings", string(data), token, ""), 200)
	actual, err := a.store.settingsSnapshot()
	if err != nil || actual != settings {
		t.Fatalf("settings not saved: %+v %v", actual, err)
	}
	for _, invalid := range []string{`{"name":"oops"}`, `null`, `{"name":null}`, strings.Replace(string(data), `"name":`, `"unknown":true,"name":`, 1)} {
		apiWantStatus(t, apiRequest(a, "PUT", "/api/v1/settings", invalid, token, ""), 400)
	}
	actual, _ = a.store.settingsSnapshot()
	if actual != settings {
		t.Fatal("invalid update changed settings")
	}
	apiWantStatus(t, apiRequest(a, "DELETE", "/api/v1/pastes/"+p.ID, "", token, ""), 204)
	apiWantStatus(t, apiRequest(a, "GET", "/api/v1/pastes/"+p.ID, "", token, ""), 404)
	apiWantStatus(t, apiRequest(a, "DELETE", "/api/v1/pastes/"+p.ID, "", token, ""), 404)
}

func TestManagementAPIBadTokenRateLimit(t *testing.T) {
	a := newAPITestApp(t)
	a.cfg.APIToken = strings.Repeat("a", 64)
	for range 20 {
		apiWantStatus(t, apiRequest(a, "GET", "/api/v1/status", "", "wrong", ""), 401)
	}

	apiWantStatus(t, apiRequest(a, "GET", "/api/v1/status", "", "wrong", ""), 429)
	apiWantStatus(t, apiRequest(a, "GET", "/api/v1/status", "", a.cfg.APIToken, ""), 200)
}

func TestManagementTokenConfiguration(t *testing.T) {
	t.Setenv("APASTE_DB_DSN", "user@tcp(127.0.0.1:3306)/apaste")
	t.Setenv("APASTE_API_TOKEN", "weak-token")
	if _, err := loadConfig(); err == nil {
		t.Fatal("weak API token accepted")
	}

	t.Setenv("APASTE_API_TOKEN", strings.Repeat("a", 64))
	if _, err := loadConfig(); err != nil {
		t.Fatalf("valid API token rejected: %v", err)
	}
}

func TestAdminPortalRemoved(t *testing.T) {
	a := newAPITestApp(t)
	a.cfg.APIToken = strings.Repeat("a", 64)
	w := apiRequest(a, "GET", "/", "", "", "")
	apiWantStatus(t, w, 200)
	if strings.Contains(w.Body.String(), "/admin") {
		t.Fatal("public page links to removed admin portal")
	}
	a.store.(*apiTestStore).pastes["adminA"] = paste{ID: "adminA", Text: "public paste", Created: time.Now(), Expires: time.Now().Add(time.Hour)}
	w = apiRequest(a, "GET", "/adminA", "", "", "")
	apiWantStatus(t, w, 200)
	if !strings.Contains(w.Body.String(), "public paste") || strings.Contains(w.Body.String(), "/admin\"") {
		t.Fatal("themed paste is unavailable or links to removed admin portal")
	}
	for _, path := range []string{"/admin", "/admin/login", "/admin/setup", "/admin/settings", "/admin/delete/aBc123", "/admin/logout", "/admin/password"} {
		for _, method := range []string{"GET", "POST"} {
			w := apiRequest(a, method, path, "", "", "")
			if w.Code != 404 && w.Code != 405 {
				t.Errorf("%s %s: got %d, want 404 or 405", method, path, w.Code)
			}
		}
	}
	apiWantStatus(t, apiRequest(a, "GET", "/api/v1/status", "", a.cfg.APIToken, ""), 200)
}
