package ingest

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"html"
	"regexp"
	"strings"
	"time"

	"github.com/huiyeo/yao-hot/internal/clock"
	"github.com/huiyeo/yao-hot/internal/domain"
)

func (c *Collector) previewRSS(ctx context.Context, sourceURL string, cfg domain.SourceConfig) ([]domain.PreviewMaterial, error) {
	raw, _, err := c.fetchURL(ctx, sourceURL, false, false)
	if err != nil {
		return nil, err
	}
	items, err := parseFeed(raw, c.clk.Now())
	if err != nil {
		return nil, err
	}
	if cfg.FetchFullText {
		limit := min(len(items), maxPreviewWebItems)
		for i := 0; i < limit; i++ {
			if err := c.enrichItemFullText(ctx, &items[i], cfg.ContentSelector); err != nil {
				return nil, err
			}
		}
	}
	return items, nil
}

func (c *Collector) collectRSS(ctx context.Context, src domain.Source, collectedAt time.Time, remaining int) (domain.CollectResult, error) {
	raw, _, err := c.fetchURL(ctx, src.URL, false, false)
	if err != nil {
		return domain.CollectResult{}, err
	}
	items, err := parseFeed(raw, collectedAt)
	if err != nil {
		return domain.CollectResult{}, err
	}
	if !src.Config.FetchFullText {
		return c.persistMaterials(ctx, src, items, collectedAt, remaining)
	}

	result := domain.CollectResult{
		SourceID: src.ID,
		Fetched:  len(items),
	}
	for _, it := range items {
		if it.CanonicalURL != "" {
			exists, err := c.store.MaterialCanonicalURLExists(ctx, it.CanonicalURL)
			if err != nil {
				return result, err
			}
			if exists {
				result.Duplicate++
				continue
			}
		}
		if src.DailyLimit > 0 && result.Inserted >= remaining {
			result.SkippedByLimit++
			continue
		}
		if err := c.enrichItemFullText(ctx, &it, src.Config.ContentSelector); err != nil {
			return result, err
		}
		mat := domain.Material{
			SourceID:           src.ID,
			Title:              it.Title,
			URL:                it.URL,
			CanonicalURL:       it.CanonicalURL,
			ContentFingerprint: ContentFingerprint(it.Title, it.Body),
			Body:               it.Body,
			PublishedAt:        it.PublishedAt,
			CollectedAt:        collectedAt,
		}
		inserted, err := c.store.InsertMaterialIfNew(ctx, mat)
		if err != nil {
			return result, err
		}
		if inserted {
			result.Inserted++
		} else {
			result.Duplicate++
		}
	}
	return result, nil
}

func (c *Collector) enrichItemFullText(ctx context.Context, item *domain.PreviewMaterial, contentSelector string) error {
	if strings.TrimSpace(item.URL) == "" {
		return nil
	}
	data, ct, err := c.fetchURL(ctx, item.URL, false, false)
	if err != nil {
		return err
	}
	body, fallbackTitle, err := extractArticleContent(data, ct, contentSelector)
	if err != nil {
		return err
	}
	if body != "" {
		item.Body = body
	}
	if item.Title == "" && fallbackTitle != "" {
		item.Title = fallbackTitle
	}
	return nil
}

type rssDocument struct {
	XMLName xml.Name   `xml:"rss"`
	Channel rssChannel `xml:"channel"`
}

type rssChannel struct {
	Items []rssItem `xml:"item"`
}

type rssItem struct {
	Title       string `xml:"title"`
	Link        string `xml:"link"`
	GUID        string `xml:"guid"`
	Description string `xml:"description"`
	Content     string `xml:"http://purl.org/rss/1.0/modules/content/ encoded"`
	PubDate     string `xml:"pubDate"`
	DCDate      string `xml:"http://purl.org/dc/elements/1.1/ date"`
}

type atomFeed struct {
	XMLName xml.Name    `xml:"feed"`
	Entries []atomEntry `xml:"entry"`
}

type atomEntry struct {
	Title     string     `xml:"title"`
	Links     []atomLink `xml:"link"`
	ID        string     `xml:"id"`
	Summary   string     `xml:"summary"`
	Content   string     `xml:"content"`
	Published string     `xml:"published"`
	Updated   string     `xml:"updated"`
}

type atomLink struct {
	Href string `xml:"href,attr"`
	Rel  string `xml:"rel,attr"`
}

func parseFeed(data []byte, fallbackTime time.Time) ([]domain.PreviewMaterial, error) {
	rootName, err := detectRootElement(data)
	if err != nil {
		return nil, fmt.Errorf("parse xml root: %w", err)
	}
	switch strings.ToLower(rootName) {
	case "rss":
		var doc rssDocument
		if err := xml.Unmarshal(data, &doc); err != nil {
			return nil, fmt.Errorf("parse rss: %w", err)
		}
		out := make([]domain.PreviewMaterial, 0, len(doc.Channel.Items))
		for _, it := range doc.Channel.Items {
			if m, ok := buildPreviewMaterial(it.Title, firstNonEmpty(it.Link, it.GUID), firstNonEmpty(it.Content, it.Description), firstNonEmpty(it.PubDate, it.DCDate), fallbackTime); ok {
				out = append(out, m)
			}
		}
		return out, nil

	case "feed":
		var doc atomFeed
		if err := xml.Unmarshal(data, &doc); err != nil {
			return nil, fmt.Errorf("parse atom: %w", err)
		}
		out := make([]domain.PreviewMaterial, 0, len(doc.Entries))
		for _, e := range doc.Entries {
			if m, ok := buildPreviewMaterial(e.Title, pickAtomLink(e.Links, e.ID), firstNonEmpty(e.Content, e.Summary), firstNonEmpty(e.Published, e.Updated), fallbackTime); ok {
				out = append(out, m)
			}
		}
		return out, nil

	default:
		return nil, fmt.Errorf("unsupported xml root element %q", rootName)
	}
}

func buildPreviewMaterial(rawTitle, rawLink, rawBody, rawDate string, fallbackTime time.Time) (domain.PreviewMaterial, bool) {
	link := strings.TrimSpace(rawLink)
	title := cleanText(rawTitle)
	if title == "" && link == "" {
		return domain.PreviewMaterial{}, false
	}
	return domain.PreviewMaterial{
		Title:        title,
		URL:          link,
		CanonicalURL: CanonicalizeURL(link),
		Body:         stripHTML(rawBody),
		PublishedAt:  parseFeedDate(rawDate, fallbackTime),
	}, true
}

func detectRootElement(data []byte) (string, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	for {
		tok, err := dec.Token()
		if err != nil {
			return "", err
		}
		if se, ok := tok.(xml.StartElement); ok {
			return se.Name.Local, nil
		}
	}
}

func pickAtomLink(links []atomLink, fallbackID string) string {
	for _, l := range links {
		if (l.Rel == "" || l.Rel == "alternate") && strings.TrimSpace(l.Href) != "" {
			return strings.TrimSpace(l.Href)
		}
	}
	for _, l := range links {
		if strings.TrimSpace(l.Href) != "" {
			return strings.TrimSpace(l.Href)
		}
	}
	return strings.TrimSpace(fallbackID)
}

var (
	blockTagRe = regexp.MustCompile(`(?i)</?(p|div|br|li|h[1-6]|tr|blockquote)[^>]*>`)
	anyTagRe   = regexp.MustCompile(`<[^>]+>`)
)

func stripHTML(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	withBreaks := blockTagRe.ReplaceAllString(raw, "\n")
	noTags := anyTagRe.ReplaceAllString(withBreaks, " ")
	unescaped := html.UnescapeString(noTags)

	lines := strings.Split(unescaped, "\n")
	cleaned := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.Join(strings.Fields(line), " ")
		if line != "" {
			cleaned = append(cleaned, line)
		}
	}
	return strings.Join(cleaned, "\n")
}

func cleanText(raw string) string {
	return strings.Join(strings.Fields(html.UnescapeString(anyTagRe.ReplaceAllString(raw, " "))), " ")
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

var feedDateLayouts = []string{
	time.RFC1123Z,
	time.RFC1123,
	time.RFC3339Nano,
	time.RFC3339,
	time.RFC822Z,
	time.RFC822,
	"Mon, 2 Jan 2006 15:04:05 -0700",
	"Mon, 2 Jan 2006 15:04:05 MST",
	"2006-01-02 15:04:05",
	"2006-01-02",
}

func parseFeedDate(raw string, fallback time.Time) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return fallback.In(clock.ShanghaiLocation)
	}
	for _, layout := range feedDateLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.In(clock.ShanghaiLocation)
		}
	}
	return fallback.In(clock.ShanghaiLocation)
}
