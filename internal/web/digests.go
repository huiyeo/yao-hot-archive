package web

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/huiyeo/yao-hot/internal/clock"
	"github.com/huiyeo/yao-hot/internal/domain"
	"github.com/huiyeo/yao-hot/internal/store"
)

type generateDigestRequest struct {
	Date string `json:"date"`
}

func (s *Server) handleLatestDigestPage(w http.ResponseWriter, r *http.Request) {
	isOwner := s.auth.IsOwnerRequest(r)
	archives, err := s.store.ListDailyDigestSummaries(r.Context(), isOwner, 90)
	if err != nil {
		http.Error(w, "load digest archives failed", http.StatusInternalServerError)
		return
	}
	digest, err := s.store.GetLatestDailyDigest(r.Context(), isOwner)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		http.Error(w, "load latest digest failed", http.StatusInternalServerError)
		return
	}
	hasDigest := err == nil
	pageTitle := "每日日报"
	if hasDigest {
		pageTitle = "每日日报 · " + digest.DigestDate
	}
	s.renderPage(w, r, http.StatusOK, "digest.html", map[string]any{
		"PageTitle":       pageTitle,
		"MetaDescription": "yao-hot 每日北京时间 08:00 自动出刊的公开要闻汇总日报。",
		"RSSFeedURL":      "/digest/rss.xml",
		"RSSFeedTitle":    "每日日报 · yao-hot",
		"ActiveNav":       "digest",
		"IsOwner":         isOwner,
		"HasDigest":       hasDigest,
		"Digest":          digest,
		"Archives":        archives,
		"ActiveDate":      digest.DigestDate,
		"TodayDate":       s.clk.Now().In(clock.ShanghaiLocation).Format("2006-01-02"),
	})
}

func (s *Server) handleDigestByDatePage(w http.ResponseWriter, r *http.Request) {
	dateStr := strings.TrimSpace(r.PathValue("date"))
	if _, err := store.ParseDigestDate(dateStr); err != nil {
		http.NotFound(w, r)
		return
	}
	isOwner := s.auth.IsOwnerRequest(r)
	digest, err := s.store.GetDailyDigest(r.Context(), dateStr, isOwner)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, "load digest failed", http.StatusInternalServerError)
		return
	}
	archives, err := s.store.ListDailyDigestSummaries(r.Context(), isOwner, 90)
	if err != nil {
		http.Error(w, "load digest archives failed", http.StatusInternalServerError)
		return
	}
	s.renderPage(w, r, http.StatusOK, "digest.html", map[string]any{
		"PageTitle":       "每日日报 · " + digest.DigestDate,
		"MetaDescription": "yao-hot " + digest.DigestDate + " 每日要闻汇总，按公开关注领域分栏呈现。",
		"OGType":          "article",
		"RSSFeedURL":      "/digest/rss.xml",
		"RSSFeedTitle":    "每日日报 · yao-hot",
		"ActiveNav":       "digest",
		"IsOwner":         isOwner,
		"HasDigest":       true,
		"Digest":          digest,
		"Archives":        archives,
		"ActiveDate":      digest.DigestDate,
		"TodayDate":       s.clk.Now().In(clock.ShanghaiLocation).Format("2006-01-02"),
	})
}

func (s *Server) handleDigestArchivePage(w http.ResponseWriter, r *http.Request) {
	isOwner := s.auth.IsOwnerRequest(r)
	archives, err := s.store.ListDailyDigestSummaries(r.Context(), isOwner, 180)
	if err != nil {
		http.Error(w, "load digest archives failed", http.StatusInternalServerError)
		return
	}
	s.renderPage(w, r, http.StatusOK, "digests.html", map[string]any{
		"PageTitle":       "历史日报归档",
		"MetaDescription": "yao-hot 历期每日要闻日报归档目录。",
		"RSSFeedURL":      "/digest/rss.xml",
		"RSSFeedTitle":    "每日日报 · yao-hot",
		"ActiveNav":       "digest",
		"IsOwner":         isOwner,
		"Archives":        archives,
		"TodayDate":       s.clk.Now().In(clock.ShanghaiLocation).Format("2006-01-02"),
	})
}

func (s *Server) handleListDigestsAPI(w http.ResponseWriter, r *http.Request) {
	isOwner := s.auth.IsOwnerRequest(r)
	archives, err := s.store.ListDailyDigestSummaries(r.Context(), isOwner, 180)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, archives)
}

func (s *Server) handleLatestDigestAPI(w http.ResponseWriter, r *http.Request) {
	isOwner := s.auth.IsOwnerRequest(r)
	digest, err := s.store.GetLatestDailyDigest(r.Context(), isOwner)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, digest)
}

func (s *Server) handleDigestByDateAPI(w http.ResponseWriter, r *http.Request) {
	dateStr := strings.TrimSpace(r.PathValue("date"))
	isOwner := s.auth.IsOwnerRequest(r)
	digest, err := s.store.GetDailyDigest(r.Context(), dateStr, isOwner)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, digest)
}

func (s *Server) handleGenerateDigestAPI(w http.ResponseWriter, r *http.Request) {
	var req generateDigestRequest
	if r.Body != nil {
		err := decodeJSON(w, r, &req)
		if err != nil && !errors.Is(err, io.EOF) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json payload"})
			return
		}
	}
	dateStr := strings.TrimSpace(req.Date)
	if dateStr == "" {
		dateStr = s.clk.Now().In(clock.ShanghaiLocation).Format("2006-01-02")
	}
	startedWall := time.Now()
	startedAt := s.clk.Now()
	digest, err := s.store.GenerateDailyDigest(r.Context(), dateStr, domain.DigestTriggerManual, startedAt)
	durMS := time.Since(startedWall).Milliseconds()
	if err != nil {
		_, _ = s.store.RecordJobRun(r.Context(), domain.JobRunLog{
			JobType:      domain.JobTypeDigest,
			TriggerMode:  domain.JobTriggerManual,
			Status:       domain.JobRunStatusFailed,
			StartedAt:    startedAt,
			FinishedAt:   s.clk.Now(),
			DurationMS:   durMS,
			Detail:       "手动生成日报：" + dateStr,
			ErrorSummary: err.Error(),
		})
		writeStoreError(w, err)
		return
	}
	_, _ = s.store.RecordJobRun(r.Context(), domain.JobRunLog{
		JobType:        domain.JobTypeDigest,
		TriggerMode:    domain.JobTriggerManual,
		Status:         domain.JobRunStatusSuccess,
		StartedAt:      startedAt,
		FinishedAt:     s.clk.Now(),
		DurationMS:     durMS,
		ProcessedCount: digest.TotalItems,
		Detail:         fmt.Sprintf("手动生成日报 %s（共 %d 条）", digest.DigestDate, digest.TotalItems),
	})
	s.InvalidatePublicCache()
	writeJSON(w, http.StatusOK, digest)
}
