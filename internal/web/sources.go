package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/huiyeo/yao-hot/internal/domain"
	"github.com/huiyeo/yao-hot/internal/store"
)

type sourcePayload struct {
	Name        string            `json:"name"`
	Kind        domain.SourceKind `json:"kind"`
	URL         string            `json:"url"`
	Tier        domain.SourceTier `json:"tier"`
	Enabled     *bool             `json:"enabled"`
	InterestIDs []int64           `json:"interest_ids"`
}

func normalizeSourcePayload(p sourcePayload, defaultEnabled bool) (domain.Source, error) {
	name := strings.TrimSpace(p.Name)
	rawURL := strings.TrimSpace(p.URL)
	if name == "" || rawURL == "" {
		return domain.Source{}, errors.New("name and url are required")
	}
	kind := p.Kind
	if kind == "" {
		kind = domain.SourceKindRSS
	}
	if !kind.Valid() {
		return domain.Source{}, errors.New("unsupported source kind")
	}
	tier := p.Tier
	if tier == 0 {
		tier = domain.SourceTierMedia
	}
	if !tier.Valid() {
		return domain.Source{}, errors.New("tier must be 1, 2, or 3")
	}
	enabled := defaultEnabled
	if p.Enabled != nil {
		enabled = *p.Enabled
	}
	return domain.Source{
		Name:        name,
		Kind:        kind,
		URL:         rawURL,
		Tier:        tier,
		Enabled:     enabled,
		InterestIDs: p.InterestIDs,
	}, nil
}

func (s *Server) handleListSourcesAPI(w http.ResponseWriter, r *http.Request) {
	items, err := s.store.ListSources(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *Server) handleCreateSourceAPI(w http.ResponseWriter, r *http.Request) {
	var p sourcePayload
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	in, err := normalizeSourcePayload(p, true)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	created, err := s.store.CreateSource(r.Context(), in, s.clk.Now())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, created)
}

func (s *Server) handleUpdateSourceAPI(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathID(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}
	var p sourcePayload
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	in, err := normalizeSourcePayload(p, true)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	in.ID = id
	updated, err := s.store.UpdateSource(r.Context(), in, s.clk.Now())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handleDeleteSourceAPI(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathID(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}
	if err := s.store.DeleteSource(r.Context(), id); err != nil {
		writeStoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type previewPayload struct {
	Kind domain.SourceKind `json:"kind"`
	URL  string            `json:"url"`
}

func (s *Server) handlePreviewSourceAPI(w http.ResponseWriter, r *http.Request) {
	var p previewPayload
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	if p.Kind == "" {
		p.Kind = domain.SourceKindRSS
	}
	if !p.Kind.Valid() {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported source kind"})
		return
	}
	items, err := s.collector.PreviewRSS(r.Context(), p.URL)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *Server) handleCollectSourceAPI(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathID(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}
	res, err := s.collector.CollectSource(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleCollectSourceForm(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathID(r)
	if err != nil {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}
	if _, err := s.collector.CollectSource(r.Context(), id); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	http.Redirect(w, r, "/materials", http.StatusSeeOther)
}
