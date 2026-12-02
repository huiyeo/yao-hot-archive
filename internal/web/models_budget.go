package web

import (
	"math"
	"net/http"
	"strings"

	"github.com/huiyeo/yao-hot/internal/domain"
)

type modelConfigPayload struct {
	BaseURL          string   `json:"base_url"`
	Model            string   `json:"model"`
	APIKey           string   `json:"api_key"`
	ClearAPIKey      bool     `json:"clear_api_key"`
	InputPricePer1M  *float64 `json:"input_price_per_1m"`
	OutputPricePer1M *float64 `json:"output_price_per_1m"`
	Enabled          *bool    `json:"enabled"`
}

type budgetUpdatePayload struct {
	MonthlyLimitUSD float64 `json:"monthly_limit_usd"`
}

func (s *Server) handleListModelsAPI(w http.ResponseWriter, r *http.Request) {
	cfgs, err := s.store.ListModelConfigs(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	views := make([]domain.ModelStepConfigView, 0, len(cfgs))
	for _, cfg := range cfgs {
		views = append(views, cfg.View())
	}
	writeJSON(w, http.StatusOK, views)
}

func (s *Server) handleUpdateModelAPI(w http.ResponseWriter, r *http.Request) {
	step := domain.ModelStep(strings.TrimSpace(r.PathValue("step")))
	if !step.Valid() {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid model step"})
		return
	}

	var p modelConfigPayload
	if err := decodeJSON(w, r, &p); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}

	inPrice := 0.0
	if p.InputPricePer1M != nil {
		inPrice = *p.InputPricePer1M
	}
	outPrice := 0.0
	if p.OutputPricePer1M != nil {
		outPrice = *p.OutputPricePer1M
	}
	if math.IsNaN(inPrice) || math.IsInf(inPrice, 0) || inPrice < 0 ||
		math.IsNaN(outPrice) || math.IsInf(outPrice, 0) || outPrice < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "prices must be non-negative numbers"})
		return
	}

	enabled := true
	if p.Enabled != nil {
		enabled = *p.Enabled
	}

	saved, err := s.store.UpsertModelConfig(r.Context(), domain.ModelStepConfig{
		Step:             step,
		BaseURL:          strings.TrimSpace(p.BaseURL),
		Model:            strings.TrimSpace(p.Model),
		APIKey:           strings.TrimSpace(p.APIKey),
		InputPricePer1M:  inPrice,
		OutputPricePer1M: outPrice,
		Enabled:          enabled,
	}, !p.ClearAPIKey, s.clk.Now())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if s.pipeline != nil && saved.Ready() {
		s.pipeline.Trigger()
	}
	writeJSON(w, http.StatusOK, saved.View())
}

func (s *Server) handleGetBudgetAPI(w http.ResponseWriter, r *http.Request) {
	status, err := s.store.GetBudgetStatus(r.Context(), s.clk.Now())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, status)
}

func (s *Server) handleUpdateBudgetAPI(w http.ResponseWriter, r *http.Request) {
	var p budgetUpdatePayload
	if err := decodeJSON(w, r, &p); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	if math.IsNaN(p.MonthlyLimitUSD) || math.IsInf(p.MonthlyLimitUSD, 0) || p.MonthlyLimitUSD <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "monthly_limit_usd must be positive"})
		return
	}
	status, err := s.store.UpdateMonthlyBudgetLimit(r.Context(), p.MonthlyLimitUSD, s.clk.Now())
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if !status.Tripped && s.pipeline != nil {
		s.pipeline.Trigger()
	}
	writeJSON(w, http.StatusOK, status)
}

func (s *Server) handleRunPipelineAPI(w http.ResponseWriter, r *http.Request) {
	if s.pipeline == nil {
		writeJSON(w, http.StatusOK, domain.PipelineRunSummary{})
		return
	}
	summary, err := s.pipeline.ProcessPending(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, summary)
}

func (s *Server) handleListDiagnosticsAPI(w http.ResponseWriter, r *http.Request) {
	items, err := s.store.ListMaterialDiagnostics(r.Context(), 100)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *Server) handleGetDiagnosticAPI(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathID(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}
	item, err := s.store.GetMaterialDiagnostic(r.Context(), id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, item)
}

func (s *Server) handleDiagnosticsPage(w http.ResponseWriter, r *http.Request) {
	items, err := s.store.ListMaterialDiagnostics(r.Context(), 100)
	if err != nil {
		http.Error(w, "load diagnostics failed", http.StatusInternalServerError)
		return
	}
	budget, err := s.store.GetBudgetStatus(r.Context(), s.clk.Now())
	if err != nil {
		http.Error(w, "load budget failed", http.StatusInternalServerError)
		return
	}
	s.tmpl.render(w, http.StatusOK, "diagnostics.html", map[string]any{
		"PageTitle":   "内容诊断",
		"ActiveNav":   "diagnostics",
		"IsOwner":     true,
		"Budget":      budget,
		"Diagnostics": items,
	})
}
