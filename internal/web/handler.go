package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/huiyeo/yao-hot/internal/auth"
	"github.com/huiyeo/yao-hot/internal/clock"
	"github.com/huiyeo/yao-hot/internal/domain"
	"github.com/huiyeo/yao-hot/internal/ingest"
	"github.com/huiyeo/yao-hot/internal/store"
)

// Server wires HTTP routes for public reading pages and owner admin management.
type Server struct {
	store     *store.Store
	auth      *auth.Manager
	collector *ingest.Collector
	clk       clock.Clock
	tmpl      *templates
	mux       *http.ServeMux
}

// NewServer constructs a configured HTTP handler for yao-hot.
func NewServer(st *store.Store, am *auth.Manager, collector *ingest.Collector, clk clock.Clock) (*Server, error) {
	tmpl, err := loadTemplates()
	if err != nil {
		return nil, err
	}
	s := &Server{
		store:     st,
		auth:      am,
		collector: collector,
		clk:       clk,
		tmpl:      tmpl,
		mux:       http.NewServeMux(),
	}
	s.registerRoutes()
	return s, nil
}

// ServeHTTP delegates to the configured ServeMux.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /{$}", s.handleHomeRedirect)
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)
	s.mux.HandleFunc("GET /materials", s.handleMaterialsPage)

	s.mux.HandleFunc("GET /admin/login", s.handleLoginPage)
	s.mux.HandleFunc("POST /admin/login", s.handleLoginSubmit)
	s.mux.HandleFunc("POST /admin/logout", s.handleLogout)
	s.mux.HandleFunc("GET /admin", s.requireOwnerPage(s.handleAdminPage))
	s.mux.HandleFunc("POST /admin/interests", s.requireOwnerPage(s.handleCreateInterestForm))

	s.mux.HandleFunc("GET /admin/api/interests", s.requireOwnerAPI(s.handleListInterests))
	s.mux.HandleFunc("POST /admin/api/interests", s.requireOwnerAPI(s.handleCreateInterestAPI))
	s.mux.HandleFunc("PUT /admin/api/interests/{id}", s.requireOwnerAPI(s.handleUpdateInterestAPI))
	s.mux.HandleFunc("DELETE /admin/api/interests/{id}", s.requireOwnerAPI(s.handleDeleteInterestAPI))

	s.mux.HandleFunc("GET /admin/api/sources", s.requireOwnerAPI(s.handleListSourcesAPI))
	s.mux.HandleFunc("POST /admin/api/sources", s.requireOwnerAPI(s.handleCreateSourceAPI))
	s.mux.HandleFunc("PUT /admin/api/sources/{id}", s.requireOwnerAPI(s.handleUpdateSourceAPI))
	s.mux.HandleFunc("DELETE /admin/api/sources/{id}", s.requireOwnerAPI(s.handleDeleteSourceAPI))
	s.mux.HandleFunc("POST /admin/api/sources/preview", s.requireOwnerAPI(s.handlePreviewSourceAPI))
	s.mux.HandleFunc("POST /admin/api/sources/{id}/collect", s.requireOwnerAPI(s.handleCollectSourceAPI))
	s.mux.HandleFunc("POST /admin/sources/{id}/collect", s.requireOwnerPage(s.handleCollectSourceForm))
}

func (s *Server) requireOwnerPage(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.auth.IsOwnerRequest(r) {
			http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
			return
		}
		next(w, r)
	}
}

func (s *Server) requireOwnerAPI(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.auth.IsOwnerRequest(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		next(w, r)
	}
}

func (s *Server) handleHomeRedirect(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "/materials", http.StatusSeeOther)
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok"))
}

func (s *Server) handleMaterialsPage(w http.ResponseWriter, r *http.Request) {
	isOwner := s.auth.IsOwnerRequest(r)
	interests, err := s.store.ListInterests(r.Context(), !isOwner)
	if err != nil {
		http.Error(w, "load interests failed", http.StatusInternalServerError)
		return
	}
	materials, err := s.store.ListMaterials(r.Context(), isOwner, 200)
	if err != nil {
		http.Error(w, "load materials failed", http.StatusInternalServerError)
		return
	}
	s.tmpl.render(w, http.StatusOK, "materials.html", map[string]any{
		"PageTitle": "全部资料",
		"ActiveNav": "materials",
		"IsOwner":   isOwner,
		"Interests": interests,
		"Materials": materials,
	})
}

func (s *Server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	if s.auth.IsOwnerRequest(r) {
		http.Redirect(w, r, "/admin", http.StatusSeeOther)
		return
	}
	s.tmpl.render(w, http.StatusOK, "login.html", map[string]any{
		"PageTitle": "站主登录",
		"ActiveNav": "login",
		"IsOwner":   false,
	})
}

func (s *Server) handleLoginSubmit(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.tmpl.render(w, http.StatusBadRequest, "login.html", map[string]any{
			"PageTitle": "站主登录",
			"ActiveNav": "login",
			"Error":     "表单解析失败",
		})
		return
	}
	password := r.FormValue("password")
	if !s.auth.VerifyPassword(password) {
		s.tmpl.render(w, http.StatusUnauthorized, "login.html", map[string]any{
			"PageTitle": "站主登录",
			"ActiveNav": "login",
			"Error":     "站主密码错误",
		})
		return
	}
	http.SetCookie(w, s.auth.IssueCookie())
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, s.auth.ClearCookie())
	http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
}

func (s *Server) handleAdminPage(w http.ResponseWriter, r *http.Request) {
	interests, err := s.store.ListInterests(r.Context(), false)
	if err != nil {
		http.Error(w, "load interests failed", http.StatusInternalServerError)
		return
	}
	sources, err := s.store.ListSources(r.Context())
	if err != nil {
		http.Error(w, "load sources failed", http.StatusInternalServerError)
		return
	}
	s.tmpl.render(w, http.StatusOK, "admin.html", map[string]any{
		"PageTitle": "站主后台",
		"ActiveNav": "admin",
		"IsOwner":   true,
		"Interests": interests,
		"Sources":   sources,
	})
}

type interestPayload struct {
	Name            string               `json:"name"`
	Slug            string               `json:"slug"`
	Visibility      domain.Visibility    `json:"visibility"`
	SelectionMode   domain.SelectionMode `json:"selection_mode"`
	SelectionPrompt string               `json:"selection_prompt"`
	ThresholdTier1  *int                 `json:"threshold_tier1"`
	ThresholdTier2  *int                 `json:"threshold_tier2"`
	ThresholdTier3  *int                 `json:"threshold_tier3"`
	Enabled         *bool                `json:"enabled"`
}

func normalizeInterestPayload(p interestPayload, defaultEnabled bool) (domain.Interest, error) {
	name := strings.TrimSpace(p.Name)
	slug := strings.TrimSpace(p.Slug)
	if name == "" || slug == "" {
		return domain.Interest{}, errors.New("name and slug are required")
	}
	vis := p.Visibility
	if vis == "" {
		vis = domain.VisibilityPrivate
	}
	if !vis.Valid() {
		return domain.Interest{}, errors.New("invalid visibility")
	}
	mode := p.SelectionMode
	if mode == "" {
		mode = domain.SelectionModePerItem
	}
	if !mode.Valid() {
		return domain.Interest{}, errors.New("invalid selection_mode")
	}

	t1, t2, t3 := 60, 65, 76
	if mode == domain.SelectionModeHeatDriven {
		t1, t2, t3 = 55, 60, 68
	}
	if p.ThresholdTier1 != nil {
		t1 = *p.ThresholdTier1
	}
	if p.ThresholdTier2 != nil {
		t2 = *p.ThresholdTier2
	}
	if p.ThresholdTier3 != nil {
		t3 = *p.ThresholdTier3
	}
	if t1 < 0 || t1 > 100 || t2 < 0 || t2 > 100 || t3 < 0 || t3 > 100 {
		return domain.Interest{}, errors.New("thresholds must be between 0 and 100")
	}

	enabled := defaultEnabled
	if p.Enabled != nil {
		enabled = *p.Enabled
	}
	return domain.Interest{
		Name:            name,
		Slug:            slug,
		Visibility:      vis,
		SelectionMode:   mode,
		SelectionPrompt: p.SelectionPrompt,
		ThresholdTier1:  t1,
		ThresholdTier2:  t2,
		ThresholdTier3:  t3,
		Enabled:         enabled,
	}, nil
}

func (s *Server) handleListInterests(w http.ResponseWriter, r *http.Request) {
	items, err := s.store.ListInterests(r.Context(), false)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *Server) handleCreateInterestAPI(w http.ResponseWriter, r *http.Request) {
	var p interestPayload
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	in, err := normalizeInterestPayload(p, true)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	created, err := s.store.CreateInterest(r.Context(), in, s.clk.Now())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, created)
}

func (s *Server) handleCreateInterestForm(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}
	parseOptInt := func(key string) *int {
		raw := strings.TrimSpace(r.FormValue(key))
		if raw == "" {
			return nil
		}
		v, err := strconv.Atoi(raw)
		if err != nil {
			return nil
		}
		return &v
	}
	p := interestPayload{
		Name:            r.FormValue("name"),
		Slug:            r.FormValue("slug"),
		Visibility:      domain.Visibility(r.FormValue("visibility")),
		SelectionMode:   domain.SelectionMode(r.FormValue("selection_mode")),
		SelectionPrompt: r.FormValue("selection_prompt"),
		ThresholdTier1:  parseOptInt("threshold_tier1"),
		ThresholdTier2:  parseOptInt("threshold_tier2"),
		ThresholdTier3:  parseOptInt("threshold_tier3"),
	}
	in, err := normalizeInterestPayload(p, true)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if _, err := s.store.CreateInterest(r.Context(), in, s.clk.Now()); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

func (s *Server) handleUpdateInterestAPI(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathID(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}
	var p interestPayload
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	in, err := normalizeInterestPayload(p, true)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	in.ID = id
	updated, err := s.store.UpdateInterest(r.Context(), in, s.clk.Now())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handleDeleteInterestAPI(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathID(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}
	if err := s.store.DeleteInterest(r.Context(), id); err != nil {
		writeStoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func parsePathID(r *http.Request) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		return 0, errors.New("invalid id")
	}
	return id, nil
}

func writeStoreError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
	case errors.Is(err, store.ErrConflict):
		writeJSON(w, http.StatusConflict, map[string]string{"error": "conflict"})
	default:
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
