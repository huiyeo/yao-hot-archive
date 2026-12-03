package web

import (
	"errors"
	"net/http"

	"github.com/huiyeo/yao-hot/internal/domain"
	"github.com/huiyeo/yao-hot/internal/llm"
	"github.com/huiyeo/yao-hot/internal/store"
)

func (s *Server) handleRecomputeEmbeddingsAPI(w http.ResponseWriter, r *http.Request) {
	if s.pipeline == nil {
		writeJSON(w, http.StatusOK, domain.EmbeddingRecomputeSummary{})
		return
	}
	summary, err := s.pipeline.RecomputeRecentEmbeddings(r.Context())
	if err != nil {
		if errors.Is(err, llm.ErrModelNotConfigured) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "免费向量模型尚未启用或未配置接口地址"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, summary)
}

func (s *Server) handleRefreshHeatAPI(w http.ResponseWriter, r *http.Request) {
	if s.pipeline == nil {
		writeJSON(w, http.StatusOK, domain.HeatRefreshSummary{})
		return
	}
	summary, err := s.pipeline.RefreshHeatSnapshots(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, summary)
}

func (s *Server) handleHotEventsAPI(w http.ResponseWriter, r *http.Request) {
	isOwner := s.auth.IsOwnerRequest(r)
	events, err := s.store.ListHotEvents(r.Context(), isOwner, s.clk.Now(), 20)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, events)
}

func (s *Server) handleEventDetailAPI(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathID(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}
	isOwner := s.auth.IsOwnerRequest(r)
	order := domain.ParseTimelineOrder(r.URL.Query().Get("order"))

	detail, err := s.store.GetEventDetail(r.Context(), id, isOwner, order, s.clk.Now())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

func (s *Server) handleEventDetailPage(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathID(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	isOwner := s.auth.IsOwnerRequest(r)
	order := domain.ParseTimelineOrder(r.URL.Query().Get("order"))

	detail, err := s.store.GetEventDetail(r.Context(), id, isOwner, order, s.clk.Now())
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, "load event failed", http.StatusInternalServerError)
		return
	}

	navInterests, err := s.store.ListEnabledInterests(r.Context(), isOwner)
	if err != nil {
		http.Error(w, "load interests failed", http.StatusInternalServerError)
		return
	}

	desc := detail.Event.Summary
	if desc == "" {
		desc = "事件「" + detail.Event.Title + "」的跨信源聚合时间线与最新进展。"
	}
	s.renderPage(w, r, http.StatusOK, "event.html", map[string]any{
		"PageTitle":       detail.Event.Title,
		"MetaDescription": desc,
		"OGType":          "article",
		"ActiveNav":       "home",
		"IsOwner":         isOwner,
		"Interests":       navInterests,
		"Detail":          detail,
		"Order":           detail.Order,
	})
}
