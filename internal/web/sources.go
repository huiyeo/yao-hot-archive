package web

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/huiyeo/yao-hot/internal/domain"
	"github.com/huiyeo/yao-hot/internal/ingest"
	"github.com/huiyeo/yao-hot/internal/store"
)

type sourcePayload struct {
	Name                 string              `json:"name"`
	Kind                 domain.SourceKind   `json:"kind"`
	URL                  string              `json:"url"`
	Tier                 domain.SourceTier   `json:"tier"`
	Enabled              *bool               `json:"enabled"`
	FetchIntervalMinutes *int                `json:"fetch_interval_minutes"`
	DailyLimit           *int                `json:"daily_limit"`
	Config               domain.SourceConfig `json:"config"`
	PushToken            string              `json:"push_token"`
	InterestIDs          []int64             `json:"interest_ids"`
}

func normalizeSourcePayload(p sourcePayload) (domain.Source, error) {
	name := strings.TrimSpace(p.Name)
	rawURL := strings.TrimSpace(p.URL)
	kind := p.Kind
	if kind == "" {
		kind = domain.SourceKindRSS
	}
	if !kind.Valid() {
		return domain.Source{}, errors.New("unsupported source kind")
	}
	if name == "" {
		return domain.Source{}, errors.New("name is required")
	}
	if kind != domain.SourceKindPush && rawURL == "" {
		return domain.Source{}, errors.New("url is required for pullable source")
	}
	if kind == domain.SourceKindWebList && strings.TrimSpace(p.Config.ListSelector) == "" {
		return domain.Source{}, errors.New("config.list_selector is required for web_list source")
	}
	tier := p.Tier
	if tier == 0 {
		tier = domain.SourceTierMedia
	}
	if !tier.Valid() {
		return domain.Source{}, errors.New("tier must be 1, 2, or 3")
	}
	validIDs := make([]int64, 0, len(p.InterestIDs))
	for _, id := range p.InterestIDs {
		if id > 0 {
			validIDs = append(validIDs, id)
		}
	}
	if len(validIDs) == 0 {
		return domain.Source{}, errors.New("at least one interest_id is required")
	}
	enabled := true
	if p.Enabled != nil {
		enabled = *p.Enabled
	}
	interval := domain.DefaultSourceFetchIntervalMinutes
	if p.FetchIntervalMinutes != nil {
		if *p.FetchIntervalMinutes <= 0 {
			return domain.Source{}, errors.New("fetch_interval_minutes must be positive")
		}
		interval = *p.FetchIntervalMinutes
	}
	dailyLimit := domain.DefaultSourceDailyLimit
	if p.DailyLimit != nil {
		if *p.DailyLimit <= 0 {
			return domain.Source{}, errors.New("daily_limit must be positive")
		}
		dailyLimit = *p.DailyLimit
	}
	return domain.Source{
		Name:                 name,
		Kind:                 kind,
		URL:                  rawURL,
		Tier:                 tier,
		Enabled:              enabled,
		FetchIntervalMinutes: interval,
		DailyLimit:           dailyLimit,
		Config:               p.Config,
		PushToken:            strings.TrimSpace(p.PushToken),
		InterestIDs:          validIDs,
	}, nil
}

func generatePushToken() (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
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
	if err := decodeJSON(w, r, &p); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	in, err := normalizeSourcePayload(p)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if in.Kind == domain.SourceKindPush && in.PushToken == "" {
		tok, err := generatePushToken()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "generate push token failed"})
			return
		}
		in.PushToken = tok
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
	if err := decodeJSON(w, r, &p); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	in, err := normalizeSourcePayload(p)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	in.ID = id
	if in.Kind == domain.SourceKindPush && in.PushToken == "" {
		existing, err := s.store.GetSource(r.Context(), id)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		if existing.PushToken != "" {
			in.PushToken = existing.PushToken
		} else {
			tok, err := generatePushToken()
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "generate push token failed"})
				return
			}
			in.PushToken = tok
		}
	}
	updated, err := s.store.UpdateSource(r.Context(), in, s.clk.Now())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

type previewPayload struct {
	Kind      domain.SourceKind     `json:"kind"`
	URL       string                `json:"url"`
	Config    domain.SourceConfig   `json:"config"`
	Materials []ingest.PushMaterial `json:"materials"`
}

func (s *Server) handlePreviewSourceAPI(w http.ResponseWriter, r *http.Request) {
	var p previewPayload
	if err := decodeJSON(w, r, &p); err != nil {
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
	if p.Kind == domain.SourceKindPush {
		items, err := ingest.NormalizePushMaterials(p.Materials, s.clk.Now())
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, items)
		return
	}
	items, err := s.collector.PreviewSource(r.Context(), p.Kind, p.URL, p.Config)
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
	startedWall := time.Now()
	startedAt := s.clk.Now()
	res, err := s.collector.CollectSource(r.Context(), id)
	durMS := time.Since(startedWall).Milliseconds()
	if err != nil {
		_, _ = s.store.RecordJobRun(r.Context(), domain.JobRunLog{
			JobType:      domain.JobTypeIngest,
			TriggerMode:  domain.JobTriggerManual,
			Status:       domain.JobRunStatusFailed,
			StartedAt:    startedAt,
			FinishedAt:   s.clk.Now(),
			DurationMS:   durMS,
			Detail:       fmt.Sprintf("手动采集信源 #%d", id),
			ErrorSummary: err.Error(),
		})
		switch {
		case errors.Is(err, store.ErrNotFound):
			writeStoreError(w, err)
		case errors.Is(err, ingest.ErrSourceNotPullable):
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		case errors.Is(err, ingest.ErrSourceBusy):
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		default:
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		}
		return
	}
	_, _ = s.store.RecordJobRun(r.Context(), domain.JobRunLog{
		JobType:        domain.JobTypeIngest,
		TriggerMode:    domain.JobTriggerManual,
		Status:         domain.JobRunStatusSuccess,
		StartedAt:      startedAt,
		FinishedAt:     s.clk.Now(),
		DurationMS:     durMS,
		ProcessedCount: res.Inserted,
		Detail:         fmt.Sprintf("手动采集信源 #%d：抓取 %d，新增 %d，去重 %d", id, res.Fetched, res.Inserted, res.Duplicate),
	})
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

type externalPushPayload struct {
	Title       string                `json:"title"`
	URL         string                `json:"url"`
	Body        string                `json:"body"`
	PublishedAt string                `json:"published_at"`
	Materials   []ingest.PushMaterial `json:"materials"`
}

func extractPushToken(r *http.Request) string {
	authHeader := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(authHeader) > 7 && strings.EqualFold(authHeader[:7], "Bearer ") {
		return strings.TrimSpace(authHeader[7:])
	}
	return strings.TrimSpace(r.Header.Get("X-Push-Token"))
}

func (s *Server) handleExternalPushAPI(w http.ResponseWriter, r *http.Request) {
	token := extractPushToken(r)
	src, err := s.collector.AuthenticatePushToken(r.Context(), token)
	if err != nil {
		if errors.Is(err, ingest.ErrInvalidPushToken) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "authentication failed"})
		return
	}

	var p externalPushPayload
	if err := decodeJSON(w, r, &p); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}

	materials := p.Materials
	if len(materials) == 0 && (strings.TrimSpace(p.Title) != "" || strings.TrimSpace(p.URL) != "") {
		materials = []ingest.PushMaterial{{
			Title:       p.Title,
			URL:         p.URL,
			Body:        p.Body,
			PublishedAt: p.PublishedAt,
		}}
	}

	res, err := s.collector.IngestPushForSource(r.Context(), src, materials)
	if err != nil {
		if errors.Is(err, ingest.ErrInvalidPushPayload) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}
