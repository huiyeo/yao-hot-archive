package web

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/huiyeo/yao-hot/internal/backup"
	"github.com/huiyeo/yao-hot/internal/domain"
)

type jobSummaryCard struct {
	JobType  domain.JobType
	JobLabel string
	Latest   *domain.JobRunLog
}

func (s *Server) handleAdminJobsPage(w http.ResponseWriter, r *http.Request) {
	filterType := domain.JobType(strings.TrimSpace(r.URL.Query().Get("job_type")))
	if filterType != "" && !filterType.Valid() {
		filterType = ""
	}
	runs, err := s.store.ListJobRuns(r.Context(), filterType, 100)
	if err != nil {
		http.Error(w, "load job runs failed", http.StatusInternalServerError)
		return
	}
	allRecent, err := s.store.ListJobRuns(r.Context(), "", 200)
	if err != nil {
		http.Error(w, "load job summary failed", http.StatusInternalServerError)
		return
	}

	latestByType := make(map[domain.JobType]*domain.JobRunLog, len(domain.AllJobTypes))
	for i := range allRecent {
		rec := allRecent[i]
		if _, exists := latestByType[rec.JobType]; !exists {
			copyRec := rec
			latestByType[rec.JobType] = &copyRec
		}
	}
	cards := make([]jobSummaryCard, 0, len(domain.AllJobTypes))
	for _, jt := range domain.AllJobTypes {
		cards = append(cards, jobSummaryCard{
			JobType:  jt,
			JobLabel: jt.Label(),
			Latest:   latestByType[jt],
		})
	}

	r2Configured := s.maintenance != nil && s.maintenance.R2Configured()
	s.tmpl.render(w, http.StatusOK, "jobs.html", map[string]any{
		"PageTitle":    "运行记录与维护任务",
		"ActiveNav":    "jobs",
		"IsOwner":      true,
		"R2Configured": r2Configured,
		"SummaryCards": cards,
		"Runs":         runs,
		"FilterType":   string(filterType),
		"AllJobTypes":  domain.AllJobTypes,
	})
}

func (s *Server) handleListJobRunsAPI(w http.ResponseWriter, r *http.Request) {
	filterType := domain.JobType(strings.TrimSpace(r.URL.Query().Get("job_type")))
	limit := 50
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			limit = v
		}
	}
	runs, err := s.store.ListJobRuns(r.Context(), filterType, limit)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	r2Configured := s.maintenance != nil && s.maintenance.R2Configured()
	writeJSON(w, http.StatusOK, map[string]any{
		"r2_configured": r2Configured,
		"runs":          runs,
	})
}

func (s *Server) handleRunExpiryJobAPI(w http.ResponseWriter, r *http.Request) {
	if s.maintenance == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "maintenance service unavailable"})
		return
	}
	res, err := s.maintenance.RunExpiry(r.Context(), domain.JobTriggerManual)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"error": err.Error(),
			"run":   res.Run,
		})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleRunBodyCleanupJobAPI(w http.ResponseWriter, r *http.Request) {
	if s.maintenance == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "maintenance service unavailable"})
		return
	}
	res, err := s.maintenance.RunBodyCleanup(r.Context(), domain.JobTriggerManual)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"error": err.Error(),
			"run":   res.Run,
		})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleRunR2BackupJobAPI(w http.ResponseWriter, r *http.Request) {
	if s.maintenance == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "maintenance service unavailable"})
		return
	}
	res, err := s.maintenance.RunR2Backup(r.Context(), domain.JobTriggerManual)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, backup.ErrR2NotConfigured) {
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]any{
			"error": err.Error(),
			"run":   res.Run,
		})
		return
	}
	writeJSON(w, http.StatusOK, res)
}
