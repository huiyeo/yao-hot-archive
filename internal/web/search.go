package web

import (
	"net/http"
	"strings"
)

func (s *Server) handleSearchPage(w http.ResponseWriter, r *http.Request) {
	isOwner := s.auth.IsOwnerRequest(r)
	q := strings.TrimSpace(r.URL.Query().Get("q"))

	navInterests, err := s.store.ListEnabledInterests(r.Context(), isOwner)
	if err != nil {
		http.Error(w, "load interests failed", http.StatusInternalServerError)
		return
	}

	result, err := s.store.SearchMaterials(r.Context(), q, isOwner, 50)
	if err != nil {
		http.Error(w, "search failed", http.StatusInternalServerError)
		return
	}

	pageTitle := "全文搜索"
	if q != "" {
		pageTitle = "搜索：" + q
	}

	s.renderPage(w, r, http.StatusOK, "search.html", map[string]any{
		"PageTitle":       pageTitle,
		"MetaDescription": "在 yao-hot 公开关注领域的精选摘要与原始资料中进行全文检索。",
		"ActiveNav":       "search",
		"IsOwner":         isOwner,
		"Interests":       navInterests,
		"Query":           q,
		"Result":          result,
	})
}

func (s *Server) handleSearchAPI(w http.ResponseWriter, r *http.Request) {
	isOwner := s.auth.IsOwnerRequest(r)
	q := strings.TrimSpace(r.URL.Query().Get("q"))

	result, err := s.store.SearchMaterials(r.Context(), q, isOwner, 50)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, result)
}
