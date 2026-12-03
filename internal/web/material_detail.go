package web

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/huiyeo/yao-hot/internal/domain"
	"github.com/huiyeo/yao-hot/internal/llm"
	"github.com/huiyeo/yao-hot/internal/store"
)

func (s *Server) handleMaterialDetailPage(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathID(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	isOwner := s.auth.IsOwnerRequest(r)
	detail, err := s.store.GetMaterialDetail(r.Context(), id, isOwner)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, "load material failed", http.StatusInternalServerError)
		return
	}

	navInterests, err := s.store.ListEnabledInterests(r.Context(), isOwner)
	if err != nil {
		http.Error(w, "load interests failed", http.StatusInternalServerError)
		return
	}

	desc := detail.Material.Body
	for _, sel := range detail.Selections {
		if strings.TrimSpace(sel.ZhSummary) != "" {
			desc = sel.ZhSummary
			break
		}
	}
	s.renderPage(w, r, http.StatusOK, "material_detail.html", map[string]any{
		"PageTitle":       detail.DisplayTitle,
		"MetaDescription": desc,
		"OGType":          "article",
		"ActiveNav":       "materials",
		"IsOwner":         isOwner,
		"Interests":       navInterests,
		"Detail":          detail,
		"CanTranslate":    detail.TranslationEligible || isOwner,
	})
}

func (s *Server) handleMaterialDetailAPI(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathID(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}
	isOwner := s.auth.IsOwnerRequest(r)
	detail, err := s.store.GetMaterialDetail(r.Context(), id, isOwner)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

func (s *Server) handleTranslateMaterialAPI(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathID(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}
	isOwner := s.auth.IsOwnerRequest(r)
	detail, err := s.store.GetMaterialDetail(r.Context(), id, isOwner)
	if err != nil {
		writeStoreError(w, err)
		return
	}

	// Anti-abuse guard: guests can only trigger on-demand full-text translation
	// for 精选 materials or materials belonging to a 达标热门事件.
	if !isOwner && !detail.TranslationEligible {
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error": "仅精选或达标热门事件的资料支持按需全文翻译",
		})
		return
	}

	// Fast path: already cached in SQLite (works even when budget is tripped).
	if detail.Translation != nil {
		writeJSON(w, http.StatusOK, detail.Translation)
		return
	}

	if strings.TrimSpace(detail.Material.Body) == "" && strings.TrimSpace(detail.Material.Title) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "该资料正文为空，无法翻译"})
		return
	}
	if s.translator == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "全文翻译服务尚未启用"})
		return
	}

	tr, err := s.translateMaterialSingleflight(r.Context(), detail.Material)
	if err != nil {
		switch {
		case errors.Is(err, llm.ErrBudgetTripped):
			writeJSON(w, http.StatusTooManyRequests, map[string]string{
				"error": "当月预算熔断已触发，已暂停按需全文翻译付费调用，请等待下月恢复或调整月度预算上限",
			})
		case errors.Is(err, llm.ErrModelNotConfigured):
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error": "全文翻译模型尚未启用或未配置接口地址",
			})
		default:
			writeJSON(w, http.StatusBadGateway, map[string]string{
				"error": "全文翻译失败：" + err.Error(),
			})
		}
		return
	}
	writeJSON(w, http.StatusOK, tr)
}

func (s *Server) translateMaterialSingleflight(ctx context.Context, mat domain.Material) (domain.MaterialTranslation, error) {
	s.translateMu.Lock()
	if flight, ok := s.translateFlights[mat.ID]; ok {
		s.translateMu.Unlock()
		select {
		case <-flight.done:
			return flight.res, flight.err
		case <-ctx.Done():
			return domain.MaterialTranslation{}, ctx.Err()
		}
	}

	flight := &translateFlight{done: make(chan struct{})}
	s.translateFlights[mat.ID] = flight
	s.translateMu.Unlock()

	defer func() {
		s.translateMu.Lock()
		delete(s.translateFlights, mat.ID)
		s.translateMu.Unlock()
		close(flight.done)
	}()

	// Re-check SQLite cache after acquiring leadership to avoid racing with a just-finished flight.
	if cached, err := s.store.GetMaterialTranslation(ctx, mat.ID); err == nil && cached != nil {
		flight.res = *cached
		return flight.res, nil
	}

	// Detach from a single caller's cancellation so concurrent waiters still receive the translation.
	callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 90*time.Second)
	defer cancel()

	translatedBody, modelName, err := s.translator.TranslateFullText(callCtx, mat)
	if err != nil {
		flight.err = err
		return domain.MaterialTranslation{}, err
	}

	saved, err := s.store.SaveMaterialTranslation(callCtx, mat.ID, translatedBody, modelName, s.clk.Now())
	if err != nil {
		flight.err = err
		return domain.MaterialTranslation{}, err
	}
	flight.res = saved
	return saved, nil
}
