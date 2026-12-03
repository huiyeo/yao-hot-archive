package web

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/huiyeo/yao-hot/internal/clock"
	"github.com/huiyeo/yao-hot/internal/domain"
	"github.com/huiyeo/yao-hot/internal/store"
)

type rssDocument struct {
	XMLName xml.Name   `xml:"rss"`
	Version string     `xml:"version,attr"`
	Channel rssChannel `xml:"channel"`
}

type rssChannel struct {
	Title         string    `xml:"title"`
	Link          string    `xml:"link"`
	Description   string    `xml:"description"`
	Language      string    `xml:"language"`
	LastBuildDate string    `xml:"lastBuildDate,omitempty"`
	Items         []rssItem `xml:"item"`
}

type rssItem struct {
	Title       string  `xml:"title"`
	Link        string  `xml:"link"`
	GUID        rssGUID `xml:"guid"`
	PubDate     string  `xml:"pubDate,omitempty"`
	Description string  `xml:"description"`
}

type rssGUID struct {
	IsPermaLink bool   `xml:"isPermaLink,attr"`
	Value       string `xml:",chardata"`
}

func writeRSS(w http.ResponseWriter, doc rssDocument, private bool) {
	var buf bytes.Buffer
	buf.WriteString(xml.Header)
	enc := xml.NewEncoder(&buf)
	enc.Indent("", "  ")
	if err := enc.Encode(doc); err != nil {
		http.Error(w, "encode rss failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
	if private {
		w.Header().Set("Cache-Control", "private, no-store")
	}
	w.WriteHeader(http.StatusOK)
	_, _ = buf.WriteTo(w)
}

func (s *Server) buildInterestRSSDoc(r *http.Request, interest domain.Interest, cards []domain.SelectedCard) rssDocument {
	base := s.requestBaseURL(r)
	items := make([]rssItem, 0, len(cards))
	for _, c := range cards {
		title := strings.TrimSpace(c.ZhTitle)
		if title == "" {
			title = c.OriginalTitle
		}
		var descParts []string
		if strings.TrimSpace(c.ZhSummary) != "" {
			descParts = append(descParts, strings.TrimSpace(c.ZhSummary))
		}
		if strings.TrimSpace(c.SelectionReason) != "" {
			descParts = append(descParts, "入选理由："+strings.TrimSpace(c.SelectionReason))
		}
		if c.SourceName != "" {
			descParts = append(descParts, fmt.Sprintf("信源：%s · 评分 %.1f", c.SourceName, c.AverageScore))
		}
		pubTime := c.SelectedAt
		if pubTime.IsZero() {
			pubTime = c.PublishedAt
		}
		link := fmt.Sprintf("%s/materials/%d", base, c.MaterialID)
		items = append(items, rssItem{
			Title: title,
			Link:  link,
			GUID: rssGUID{
				IsPermaLink: false,
				Value:       fmt.Sprintf("yao-hot:interest:%s:material:%d", interest.Slug, c.MaterialID),
			},
			PubDate:     formatRSSDate(pubTime),
			Description: strings.Join(descParts, "\n\n"),
		})
	}
	return rssDocument{
		Version: "2.0",
		Channel: rssChannel{
			Title:         fmt.Sprintf("%s 精选 · yao-hot", interest.Name),
			Link:          fmt.Sprintf("%s/interests/%s", base, interest.Slug),
			Description:   fmt.Sprintf("yao-hot「%s」关注领域精选订阅", interest.Name),
			Language:      "zh-CN",
			LastBuildDate: formatRSSDate(s.clk.Now()),
			Items:         items,
		},
	}
}

func (s *Server) buildDigestRSSDoc(r *http.Request, digests []domain.DailyDigest, ownerEdition bool) rssDocument {
	base := s.requestBaseURL(r)
	items := make([]rssItem, 0, len(digests))
	for _, d := range digests {
		if d.TotalItems == 0 {
			continue
		}
		var lines []string
		for _, col := range d.Columns {
			lines = append(lines, fmt.Sprintf("【%s】", col.InterestName))
			for _, it := range col.Items {
				line := fmt.Sprintf("- %s（%s，%.1f 分）", it.DisplayTitle(), it.SourceName, it.Score)
				if strings.TrimSpace(it.ZhSummary) != "" {
					line += "：" + strings.TrimSpace(it.ZhSummary)
				}
				lines = append(lines, line)
			}
		}
		guidScope := "public"
		titlePrefix := "公开日报"
		if ownerEdition {
			guidScope = "owner"
			titlePrefix = "站主完整日报"
		}
		items = append(items, rssItem{
			Title: fmt.Sprintf("yao-hot %s · %s（%d 条）", titlePrefix, d.DigestDate, d.TotalItems),
			Link:  fmt.Sprintf("%s/digest/%s", base, d.DigestDate),
			GUID: rssGUID{
				IsPermaLink: false,
				Value:       fmt.Sprintf("yao-hot:digest:%s:%s", guidScope, d.DigestDate),
			},
			PubDate:     formatRSSDate(d.GeneratedAt),
			Description: strings.Join(lines, "\n"),
		})
	}

	channelTitle := "每日日报 · yao-hot"
	channelDesc := "yao-hot 每日公开要闻汇总"
	if ownerEdition {
		channelTitle = "站主完整日报 · yao-hot"
		channelDesc = "yao-hot 站主完整每日要闻汇总（含私密关注领域）"
	}
	return rssDocument{
		Version: "2.0",
		Channel: rssChannel{
			Title:         channelTitle,
			Link:          fmt.Sprintf("%s/digest", base),
			Description:   channelDesc,
			Language:      "zh-CN",
			LastBuildDate: formatRSSDate(s.clk.Now()),
			Items:         items,
		},
	}
}

func formatRSSDate(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.In(clock.ShanghaiLocation).Format(time.RFC1123Z)
}

func (s *Server) handlePublicInterestRSS(w http.ResponseWriter, r *http.Request) {
	slug := strings.TrimSpace(r.PathValue("slug"))
	if slug == "" {
		http.NotFound(w, r)
		return
	}
	// Public RSS path is strictly limited to enabled public interests (private -> 404 invisible).
	interest, err := s.store.GetInterestBySlug(r.Context(), slug, false)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, "load interest failed", http.StatusInternalServerError)
		return
	}
	cards, err := s.store.ListSelectedCardsByInterest(r.Context(), interest.ID, false, 50)
	if err != nil {
		http.Error(w, "load selections failed", http.StatusInternalServerError)
		return
	}
	writeRSS(w, s.buildInterestRSSDoc(r, interest, cards), false)
}

func (s *Server) handlePublicDigestRSS(w http.ResponseWriter, r *http.Request) {
	summaries, err := s.store.ListDailyDigestSummaries(r.Context(), false, 14)
	if err != nil {
		http.Error(w, "load digests failed", http.StatusInternalServerError)
		return
	}
	digests := make([]domain.DailyDigest, 0, len(summaries))
	for _, sum := range summaries {
		d, err := s.store.GetDailyDigest(r.Context(), sum.DigestDate, false)
		if err != nil {
			continue
		}
		digests = append(digests, d)
	}
	writeRSS(w, s.buildDigestRSSDoc(r, digests, false), false)
}

func (s *Server) handlePrivateInterestRSS(w http.ResponseWriter, r *http.Request) {
	slug := strings.TrimSpace(r.PathValue("slug"))
	token := strings.TrimSuffix(strings.TrimSpace(r.PathValue("token")), ".xml")
	if slug == "" || token == "" {
		http.NotFound(w, r)
		return
	}
	interest, err := s.store.GetInterestBySlugAndRSSToken(r.Context(), slug, token)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, "load private interest rss failed", http.StatusInternalServerError)
		return
	}
	cards, err := s.store.ListSelectedCardsByInterest(r.Context(), interest.ID, true, 50)
	if err != nil {
		http.Error(w, "load selections failed", http.StatusInternalServerError)
		return
	}
	writeRSS(w, s.buildInterestRSSDoc(r, interest, cards), true)
}

func (s *Server) handlePrivateDigestRSS(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimSuffix(strings.TrimSpace(r.PathValue("token")), ".xml")
	ok, err := s.store.ValidateOwnerDigestRSSToken(r.Context(), token)
	if err != nil {
		http.Error(w, "validate digest rss token failed", http.StatusInternalServerError)
		return
	}
	if !ok {
		http.NotFound(w, r)
		return
	}
	summaries, err := s.store.ListDailyDigestSummaries(r.Context(), true, 14)
	if err != nil {
		http.Error(w, "load digests failed", http.StatusInternalServerError)
		return
	}
	digests := make([]domain.DailyDigest, 0, len(summaries))
	for _, sum := range summaries {
		d, err := s.store.GetDailyDigest(r.Context(), sum.DigestDate, true)
		if err != nil {
			continue
		}
		digests = append(digests, d)
	}
	writeRSS(w, s.buildDigestRSSDoc(r, digests, true), true)
}

type interestRSSTokenView struct {
	InterestID int64             `json:"interest_id"`
	Name       string            `json:"name"`
	Slug       string            `json:"slug"`
	Visibility domain.Visibility `json:"visibility"`
	PublicURL  string            `json:"public_url,omitempty"`
	RSSToken   string            `json:"rss_token"`
	PrivateURL string            `json:"private_url"`
}

type rssTokensResponse struct {
	PublicDigestURL  string                 `json:"public_digest_url"`
	OwnerDigestToken string                 `json:"owner_digest_token"`
	OwnerDigestURL   string                 `json:"owner_digest_url"`
	Interests        []interestRSSTokenView `json:"interests"`
}

func privateInterestRSSPath(slug, token string) string {
	return fmt.Sprintf("/rss/private/interests/%s/%s.xml", slug, token)
}

func privateDigestRSSPath(token string) string {
	return fmt.Sprintf("/rss/private/digest/%s.xml", token)
}

func (s *Server) buildRSSTokenViews(ctx context.Context) (string, []interestRSSTokenView, error) {
	digestTok, err := s.store.GetOwnerDigestRSSToken(ctx)
	if err != nil {
		return "", nil, err
	}
	items, err := s.store.ListInterestsWithRSSTokens(ctx)
	if err != nil {
		return "", nil, err
	}
	views := make([]interestRSSTokenView, 0, len(items))
	for _, item := range items {
		v := interestRSSTokenView{
			InterestID: item.Interest.ID,
			Name:       item.Interest.Name,
			Slug:       item.Interest.Slug,
			Visibility: item.Interest.Visibility,
			RSSToken:   item.RSSToken,
			PrivateURL: privateInterestRSSPath(item.Interest.Slug, item.RSSToken),
		}
		if item.Interest.Visibility == domain.VisibilityPublic {
			v.PublicURL = fmt.Sprintf("/interests/%s/rss.xml", item.Interest.Slug)
		}
		views = append(views, v)
	}
	return digestTok, views, nil
}

func (s *Server) handleListRSSTokensAPI(w http.ResponseWriter, r *http.Request) {
	digestTok, views, err := s.buildRSSTokenViews(r.Context())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rssTokensResponse{
		PublicDigestURL:  "/digest/rss.xml",
		OwnerDigestToken: digestTok,
		OwnerDigestURL:   privateDigestRSSPath(digestTok),
		Interests:        views,
	})
}

func (s *Server) handleRotateInterestRSSTokenAPI(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathID(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}
	it, tok, err := s.store.RotateInterestRSSToken(r.Context(), id, s.clk.Now())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, interestRSSTokenView{
		InterestID: it.ID,
		Name:       it.Name,
		Slug:       it.Slug,
		Visibility: it.Visibility,
		RSSToken:   tok,
		PrivateURL: privateInterestRSSPath(it.Slug, tok),
	})
}

func (s *Server) handleRotateDigestRSSTokenAPI(w http.ResponseWriter, r *http.Request) {
	tok, err := s.store.RotateOwnerDigestRSSToken(r.Context(), s.clk.Now())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"owner_digest_token": tok,
		"owner_digest_url":   privateDigestRSSPath(tok),
	})
}
