package web

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/huiyeo/yao-hot/internal/domain"
)

type interestPayload struct {
	Name            string               `json:"name"`
	Slug            string               `json:"slug"`
	Visibility      domain.Visibility    `json:"visibility"`
	SelectionMode   domain.SelectionMode `json:"selection_mode"`
	SelectionPrompt string               `json:"selection_prompt"`
	ThresholdTier1  *int                 `json:"threshold_tier1"`
	ThresholdTier2  *int                 `json:"threshold_tier2"`
	ThresholdTier3  *int                 `json:"threshold_tier3"`
	HeatMinSources  *int                 `json:"heat_min_sources"`
	Enabled         *bool                `json:"enabled"`
}

func normalizeInterestPayload(p interestPayload) (domain.Interest, error) {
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
	for _, threshold := range []int{t1, t2, t3} {
		if threshold < 0 || threshold > 100 {
			return domain.Interest{}, errors.New("thresholds must be between 0 and 100")
		}
	}

	heatMin := domain.DefaultHeatMinSources
	if p.HeatMinSources != nil {
		heatMin = *p.HeatMinSources
	}
	if heatMin < 1 || heatMin > 100 {
		return domain.Interest{}, errors.New("heat_min_sources must be between 1 and 100")
	}

	enabled := true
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
		HeatMinSources:  heatMin,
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
	if err := decodeJSON(w, r, &p); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	in, err := normalizeInterestPayload(p)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	created, err := s.store.CreateInterest(r.Context(), in, s.clk.Now())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	s.InvalidatePublicCache()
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
		HeatMinSources:  parseOptInt("heat_min_sources"),
	}
	in, err := normalizeInterestPayload(p)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if _, err := s.store.CreateInterest(r.Context(), in, s.clk.Now()); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.InvalidatePublicCache()
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

func (s *Server) handleUpdateInterestAPI(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathID(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}
	var p interestPayload
	if err := decodeJSON(w, r, &p); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	in, err := normalizeInterestPayload(p)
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
	s.InvalidatePublicCache()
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
	s.InvalidatePublicCache()
	w.WriteHeader(http.StatusNoContent)
}
