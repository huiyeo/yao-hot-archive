package web

import (
	"errors"
	"net/http"
	"strings"

	"github.com/huiyeo/yao-hot/internal/clock"
	"github.com/huiyeo/yao-hot/internal/domain"
	"github.com/huiyeo/yao-hot/internal/store"
)

// InterestColumn groups one 关注领域 with its promoted 精选 cards for the ADR-0007 multi-column board.
type InterestColumn struct {
	Interest domain.Interest
	Cards    []domain.SelectedCard
}

func (s *Server) handleHomePage(w http.ResponseWriter, r *http.Request) {
	isOwner := s.auth.IsOwnerRequest(r)
	interests, err := s.store.ListEnabledInterests(r.Context(), isOwner)
	if err != nil {
		http.Error(w, "load interests failed", http.StatusInternalServerError)
		return
	}

	columns := make([]InterestColumn, 0, len(interests))
	totalSelected := 0
	for _, it := range interests {
		cards, err := s.store.ListSelectedCardsByInterest(r.Context(), it.ID, isOwner, 12)
		if err != nil {
			http.Error(w, "load selections failed", http.StatusInternalServerError)
			return
		}
		totalSelected += len(cards)
		columns = append(columns, InterestColumn{
			Interest: it,
			Cards:    cards,
		})
	}

	hotEvents, err := s.store.ListHotEvents(r.Context(), isOwner, s.clk.Now(), 10)
	if err != nil {
		http.Error(w, "load hot events failed", http.StatusInternalServerError)
		return
	}

	s.tmpl.render(w, http.StatusOK, "home.html", map[string]any{
		"PageTitle":     "首页精选",
		"ActiveNav":     "home",
		"IsOwner":       isOwner,
		"Interests":     interests,
		"HotEvents":     hotEvents,
		"Columns":       columns,
		"TotalSelected": totalSelected,
		"NowLabel":      s.clk.Now().In(clock.ShanghaiLocation).Format("2006-01-02 15:04"),
	})
}

func (s *Server) handleInterestPage(w http.ResponseWriter, r *http.Request) {
	slug := strings.TrimSpace(r.PathValue("slug"))
	if slug == "" {
		http.NotFound(w, r)
		return
	}
	isOwner := s.auth.IsOwnerRequest(r)

	interest, err := s.store.GetInterestBySlug(r.Context(), slug, isOwner)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, "load interest failed", http.StatusInternalServerError)
		return
	}

	navInterests, err := s.store.ListEnabledInterests(r.Context(), isOwner)
	if err != nil {
		http.Error(w, "load interests failed", http.StatusInternalServerError)
		return
	}

	cards, err := s.store.ListSelectedCardsByInterest(r.Context(), interest.ID, isOwner, 100)
	if err != nil {
		http.Error(w, "load selections failed", http.StatusInternalServerError)
		return
	}

	s.tmpl.render(w, http.StatusOK, "interest.html", map[string]any{
		"PageTitle": interest.Name,
		"ActiveNav": "interest:" + interest.Slug,
		"IsOwner":   isOwner,
		"Interests": navInterests,
		"Interest":  interest,
		"Cards":     cards,
	})
}
