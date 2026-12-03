package testkit

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/huiyeo/yao-hot/internal/app"
	"github.com/huiyeo/yao-hot/internal/backup"
	"github.com/huiyeo/yao-hot/internal/clock"
)

// HarnessOption customizes the test Harness app configuration.
type HarnessOption func(*Harness)

// WithMaxResponseBody sets the maximum external HTTP response size in bytes.
func WithMaxResponseBody(maxBytes int64) HarnessOption {
	return func(h *Harness) {
		h.maxResponseBody = maxBytes
	}
}

// WithMaxFetchConcurrency sets the maximum concurrent outbound HTTP fetches.
func WithMaxFetchConcurrency(n int) HarnessOption {
	return func(h *Harness) {
		h.maxFetchConcurrency = n
	}
}

// WithR2Config enables Cloudflare R2 backup against a mock S3 endpoint on ExternalMock.
// If cfg.Endpoint is empty, it defaults to ExternalMock.URL + "/r2".
func WithR2Config(cfg backup.R2Config) HarnessOption {
	return func(h *Harness) {
		h.r2Config = cfg
		h.r2Enabled = true
	}
}

// WithDefaultSeed enables the built-in first-boot four-domain seed import on this Harness.
// By default, NewHarness disables default seeding so isolated feature tests start from an empty DB.
func WithDefaultSeed() HarnessOption {
	return func(h *Harness) {
		h.seedDefaults = true
	}
}

type prefixRoute struct {
	prefix  string
	handler http.HandlerFunc
}

// Harness runs a real yao-hot App backed by a temporary SQLite file,
// a local mock external HTTP server, and a controllable FakeClock.
// All external network requests are strictly confined to the local mock server.
type Harness struct {
	T             *testing.T
	DBPath        string
	AdminPassword string
	Clock         *clock.FakeClock
	App           *app.App
	Server        *httptest.Server
	ExternalMock  *httptest.Server

	maxResponseBody     int64
	maxFetchConcurrency int
	r2Config            backup.R2Config
	r2Enabled           bool
	seedDefaults        bool

	extMu          sync.RWMutex
	extRoutes      map[string]http.HandlerFunc
	extPrefixRoute []prefixRoute
	extRequests    []string
}

// NewHarness creates and starts a complete black-box test environment.
func NewHarness(t *testing.T, opts ...HarnessOption) *Harness {
	t.Helper()

	h := &Harness{
		T:             t,
		DBPath:        filepath.Join(t.TempDir(), "yao-hot.db"),
		AdminPassword: "secret-owner-password",
		Clock:         clock.NewFake(time.Date(2026, 12, 2, 8, 0, 0, 0, clock.ShanghaiLocation)),
		extRoutes:     make(map[string]http.HandlerFunc),
	}
	for _, opt := range opts {
		opt(h)
	}

	h.ExternalMock = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.extMu.Lock()
		h.extRequests = append(h.extRequests, r.Method+" "+r.URL.RequestURI())
		handler, ok := h.extRoutes[r.URL.Path]
		if !ok {
			for _, pr := range h.extPrefixRoute {
				if strings.HasPrefix(r.URL.Path, pr.prefix) {
					handler = pr.handler
					ok = true
					break
				}
			}
		}
		h.extMu.Unlock()

		if !ok {
			http.NotFound(w, r)
			return
		}
		handler(w, r)
	}))

	h.startApp()

	t.Cleanup(func() {
		h.stopApp()
		h.ExternalMock.Close()
	})

	return h
}

func (h *Harness) startApp() {
	h.T.Helper()

	mockURL, err := url.Parse(h.ExternalMock.URL)
	if err != nil {
		h.T.Fatalf("parse external mock URL: %v", err)
	}

	// Confine all outbound HTTP requests strictly to ExternalMock (never touch public internet).
	httpClient := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &confinedTransport{
			allowedHost: mockURL.Host,
			base:        h.ExternalMock.Client().Transport,
		},
	}

	r2Cfg := h.r2Config
	if h.r2Enabled && r2Cfg.Endpoint == "" {
		r2Cfg.Endpoint = h.ExternalMock.URL + "/r2"
	}

	application, err := app.New(app.Config{
		DBPath:              h.DBPath,
		AdminPassword:       h.AdminPassword,
		SessionSecret:       "test-session-secret-fixed-32bytes",
		MaxResponseBody:     h.maxResponseBody,
		MaxFetchConcurrency: h.maxFetchConcurrency,
		JinaReaderBaseURL:   h.ExternalMock.URL + "/jina",
		R2:                  r2Cfg,
		DisableDefaultSeed:  !h.seedDefaults,
		Clock:               h.Clock,
		HTTPClient:          httpClient,
	})
	if err != nil {
		h.T.Fatalf("app.New failed: %v", err)
	}

	h.App = application
	h.Server = httptest.NewServer(application.Handler())
}

func (h *Harness) stopApp() {
	if h.Server != nil {
		h.Server.Close()
		h.Server = nil
	}
	if h.App != nil {
		_ = h.App.Close()
		h.App = nil
	}
}

// Restart shuts down and re-opens the real App on the same SQLite database file.
func (h *Harness) Restart() {
	h.T.Helper()
	h.stopApp()
	h.startApp()
}

// HandleExternal registers a mock HTTP handler at path on the local external server
// and returns its full URL.
func (h *Harness) HandleExternal(path string, fn http.HandlerFunc) string {
	h.extMu.Lock()
	h.extRoutes[path] = fn
	h.extMu.Unlock()
	return h.ExternalMock.URL + path
}

// HandleExternalPrefix registers a prefix handler on ExternalMock (e.g. "/jina/").
func (h *Harness) HandleExternalPrefix(prefix string, fn http.HandlerFunc) string {
	h.extMu.Lock()
	defer h.extMu.Unlock()
	for i := range h.extPrefixRoute {
		if h.extPrefixRoute[i].prefix == prefix {
			h.extPrefixRoute[i].handler = fn
			return h.ExternalMock.URL + prefix
		}
	}
	h.extPrefixRoute = append(h.extPrefixRoute, prefixRoute{prefix: prefix, handler: fn})
	return h.ExternalMock.URL + prefix
}

// HandleExternalXML serves an XML payload with application/xml content type.
func (h *Harness) HandleExternalXML(path, xmlBody string) string {
	return h.HandleExternal(path, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		_, _ = io.WriteString(w, xmlBody)
	})
}

// HandleExternalHTML serves an HTML payload with text/html content type.
func (h *Harness) HandleExternalHTML(path, htmlBody string) string {
	return h.HandleExternal(path, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, htmlBody)
	})
}

// HandleExternalJSON serves a JSON payload with application/json content type.
func (h *Harness) HandleExternalJSON(path, jsonBody string) string {
	return h.HandleExternal(path, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = io.WriteString(w, jsonBody)
	})
}

// ExternalRequests returns a snapshot of recorded requests sent to ExternalMock.
func (h *Harness) ExternalRequests() []string {
	h.extMu.RLock()
	defer h.extMu.RUnlock()
	out := make([]string, len(h.extRequests))
	copy(out, h.extRequests)
	return out
}

// ResetExternalRequests clears recorded requests sent to ExternalMock.
func (h *Harness) ResetExternalRequests() {
	h.extMu.Lock()
	h.extRequests = nil
	h.extMu.Unlock()
}

// NewClient returns an HTTP client with its own cookie jar and no automatic redirects.
func (h *Harness) NewClient() *http.Client {
	jar, err := cookiejar.New(nil)
	if err != nil {
		h.T.Fatalf("create cookie jar: %v", err)
	}
	return &http.Client{
		Jar: jar,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// LoginAsOwner logs in using the configured owner password and returns an authenticated client.
func (h *Harness) LoginAsOwner() *http.Client {
	h.T.Helper()
	client := h.NewClient()
	form := url.Values{"password": {h.AdminPassword}}
	resp, err := client.Post(h.Server.URL+"/admin/login", "application/x-www-form-urlencoded", strings.NewReader(form.Encode()))
	if err != nil {
		h.T.Fatalf("POST /admin/login: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther && resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		h.T.Fatalf("expected login success, got %d: %s", resp.StatusCode, string(body))
	}
	return client
}

// DoJSON sends a JSON HTTP request against the app server.
func (h *Harness) DoJSON(client *http.Client, method, path string, payload any) (*http.Response, []byte) {
	h.T.Helper()
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			h.T.Fatalf("marshal payload: %v", err)
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, h.Server.URL+path, body)
	if err != nil {
		h.T.Fatalf("new request %s %s: %v", method, path, err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		h.T.Fatalf("do request %s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		h.T.Fatalf("read response body: %v", err)
	}
	return resp, respBytes
}

// GetHTML performs a GET request and returns the response and UTF-8 body string.
func (h *Harness) GetHTML(client *http.Client, path string) (*http.Response, string) {
	h.T.Helper()
	resp, err := client.Get(h.Server.URL + path)
	if err != nil {
		h.T.Fatalf("GET %s: %v", path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		h.T.Fatalf("read GET %s body: %v", path, err)
	}
	return resp, string(raw)
}

type confinedTransport struct {
	allowedHost string
	base        http.RoundTripper
}

func (t *confinedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host != t.allowedHost {
		return nil, fmt.Errorf("external HTTP blocked in test harness: host %q is not local mock %q", req.URL.Host, t.allowedHost)
	}
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(req)
}
