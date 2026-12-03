package web

import (
	"net/http"
	"strings"

	"github.com/huiyeo/yao-hot/internal/domain"
	"github.com/huiyeo/yao-hot/internal/store"
)

type manualSelectionCorrectionRequest struct {
	MaterialID int64    `json:"material_id"`
	InterestID int64    `json:"interest_id"`
	Action     string   `json:"action"`
	Score      *float64 `json:"score"`
	Note       string   `json:"note"`
}

type unlockSelectionRequest struct {
	MaterialID int64  `json:"material_id"`
	InterestID int64  `json:"interest_id"`
	Reprocess  bool   `json:"reprocess"`
	Note       string `json:"note"`
}

type moveMaterialEventRequest struct {
	MaterialID    int64  `json:"material_id"`
	TargetEventID int64  `json:"target_event_id"`
	Relation      string `json:"relation"`
	Note          string `json:"note"`
}

type mergeEventsRequest struct {
	SourceEventID int64  `json:"source_event_id"`
	TargetEventID int64  `json:"target_event_id"`
	Note          string `json:"note"`
}

type splitMaterialEventRequest struct {
	MaterialID int64  `json:"material_id"`
	Title      string `json:"title"`
	Note       string `json:"note"`
}

type unlockEventGroupingRequest struct {
	MaterialID int64  `json:"material_id"`
	Reprocess  bool   `json:"reprocess"`
	Note       string `json:"note"`
}

func (s *Server) handleCorrectSelectionAPI(w http.ResponseWriter, r *http.Request) {
	var req manualSelectionCorrectionRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	res, err := s.store.CorrectMaterialSelection(r.Context(), store.ManualSelectionCorrectionInput{
		MaterialID: req.MaterialID,
		InterestID: req.InterestID,
		Action:     domain.ManualSelectionAction(strings.TrimSpace(req.Action)),
		Score:      req.Score,
		Note:       req.Note,
		Now:        s.clk.Now(),
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	s.InvalidatePublicCache()
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleUnlockSelectionAPI(w http.ResponseWriter, r *http.Request) {
	var req unlockSelectionRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	res, err := s.store.UnlockMaterialSelection(r.Context(), req.MaterialID, req.InterestID, req.Reprocess, req.Note, s.clk.Now())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	s.InvalidatePublicCache()
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleMoveMaterialEventAPI(w http.ResponseWriter, r *http.Request) {
	var req moveMaterialEventRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	res, err := s.store.MoveMaterialToEvent(r.Context(), store.MoveMaterialEventInput{
		MaterialID:    req.MaterialID,
		TargetEventID: req.TargetEventID,
		Relation:      domain.EventRelation(strings.TrimSpace(req.Relation)),
		Note:          req.Note,
		Now:           s.clk.Now(),
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	s.InvalidatePublicCache()
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleMergeEventsAPI(w http.ResponseWriter, r *http.Request) {
	var req mergeEventsRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	res, err := s.store.MergeEvents(r.Context(), req.SourceEventID, req.TargetEventID, req.Note, s.clk.Now())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	s.InvalidatePublicCache()
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleSplitMaterialEventAPI(w http.ResponseWriter, r *http.Request) {
	var req splitMaterialEventRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	res, err := s.store.SplitMaterialToNewEvent(r.Context(), store.SplitMaterialEventInput{
		MaterialID: req.MaterialID,
		Title:      req.Title,
		Note:       req.Note,
		Now:        s.clk.Now(),
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	s.InvalidatePublicCache()
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleUnlockEventGroupingAPI(w http.ResponseWriter, r *http.Request) {
	var req unlockEventGroupingRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	grouping, err := s.store.UnlockMaterialEventGrouping(r.Context(), req.MaterialID, req.Reprocess, req.Note, s.clk.Now())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	s.InvalidatePublicCache()
	writeJSON(w, http.StatusOK, map[string]any{
		"material_id":    req.MaterialID,
		"event_grouping": grouping,
	})
}

func (s *Server) handleListAdminEventsAPI(w http.ResponseWriter, r *http.Request) {
	opts, err := s.store.ListEventOptions(r.Context(), 200)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, opts)
}
