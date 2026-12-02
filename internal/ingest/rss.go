package ingest

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/huiyeo/yao-hot/internal/clock"
	"github.com/huiyeo/yao-hot/internal/domain"
	"github.com/huiyeo/yao-hot/internal/store"
)

const defaultMaxBodyBytes int64 = 5 << 20 // 5 MiB

// Collector fetches external RSS/Atom feeds via the injected HTTP client seam.
type Collector struct {
	httpClient   *http.Client
	store        *store.Store
	clk          clock.Clock
	maxBodyBytes int64
}

// NewCollector creates a Collector wired to the external HTTP and Clock seams.
func NewCollector(httpClient *http.Client, st *store.Store, clk clock.Clock, maxBodyBytes int64) *Collector {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second}
	}
	if clk == nil {
		clk = clock.RealClock{}
	}
	if maxBodyBytes <= 0 {
		maxBodyBytes = defaultMaxBodyBytes
	}
	return &Collector{
		httpClient:   httpClient,
		store:        st,
		clk:          clk,
		maxBodyBytes: maxBodyBytes,
	}
}

// PreviewRSS fetches and parses an RSS 2.0 or Atom feed without writing anything to SQLite.
func (c *Collector) PreviewRSS(ctx context.Context, feedURL string) ([]domain.PreviewItem, error) {
	raw, err := c.fetchBody(ctx, feedURL)
	if err != nil {
		return nil, err
	}
	items, err := parseFeed(raw, c.clk.Now())
	if err != nil {
		return nil, err
	}
	return items, nil
}

// CollectSource fetches a configured RSS 信源 and inserts deduplicated 资料 into SQLite.
func (c *Collector) CollectSource(ctx context.Context, sourceID int64) (domain.CollectResult, error) {
	src, err := c.store.GetSource(ctx, sourceID)
	if err != nil {
		return domain.CollectResult{}, err
	}
	if src.Kind != domain.SourceKindRSS {
		return domain.CollectResult{}, fmt.Errorf("unsupported source kind %q", src.Kind)
	}

	items, err := c.PreviewRSS(ctx, src.URL)
	if err != nil {
		return domain.CollectResult{}, err
	}

	collectedAt := c.clk.Now()
	result := domain.CollectResult{
		SourceID: src.ID,
		Fetched:  len(items),
	}
	for _, it := range items {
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
			return domain.CollectResult{}, err
		}
		if inserted {
			result.Inserted++
		} else {
			result.Duplicate++
		}
	}
	return result, nil
}

func (c *Collector) fetchBody(ctx context.Context, feedURL string) ([]byte, error) {
	trimmed := strings.TrimSpace(feedURL)
	if trimmed == "" {
		return nil, errors.New("feed url is required")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, trimmed, nil)
	if err != nil {
		return nil, fmt.Errorf("build feed request: %w", err)
	}
	req.Header.Set("User-Agent", "yao-hot/0.1 (+https://hot.524070.xyz)")
	req.Header.Set("Accept", "application/rss+xml, application/atom+xml, application/xml, text/xml;q=0.9, */*;q=0.1")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch feed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("fetch feed status %d", resp.StatusCode)
	}

	limited := io.LimitReader(resp.Body, c.maxBodyBytes+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, fmt.Errorf("read feed body: %w", err)
	}
	if int64(len(data)) > c.maxBodyBytes {
		return nil, fmt.Errorf("feed response exceeds %d bytes limit", c.maxBodyBytes)
	}
	return data, nil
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

func parseFeed(data []byte, fallbackTime time.Time) ([]domain.PreviewItem, error) {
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
		out := make([]domain.PreviewItem, 0, len(doc.Channel.Items))
		for _, it := range doc.Channel.Items {
			link := strings.TrimSpace(it.Link)
			if link == "" {
				link = strings.TrimSpace(it.GUID)
			}
			title := cleanText(it.Title)
			if title == "" && link == "" {
				continue
			}
			rawBody := it.Content
			if strings.TrimSpace(rawBody) == "" {
				rawBody = it.Description
			}
			pub := parseFeedDate(firstNonEmpty(it.PubDate, it.DCDate), fallbackTime)
			out = append(out, domain.PreviewItem{
				Title:        title,
				URL:          link,
				CanonicalURL: CanonicalizeURL(link),
				Body:         stripHTML(rawBody),
				PublishedAt:  pub,
			})
		}
		return out, nil

	case "feed":
		var doc atomFeed
		if err := xml.Unmarshal(data, &doc); err != nil {
			return nil, fmt.Errorf("parse atom: %w", err)
		}
		out := make([]domain.PreviewItem, 0, len(doc.Entries))
		for _, e := range doc.Entries {
			link := pickAtomLink(e.Links, e.ID)
			title := cleanText(e.Title)
			if title == "" && link == "" {
				continue
			}
			rawBody := e.Content
			if strings.TrimSpace(rawBody) == "" {
				rawBody = e.Summary
			}
			pub := parseFeedDate(firstNonEmpty(e.Published, e.Updated), fallbackTime)
			out = append(out, domain.PreviewItem{
				Title:        title,
				URL:          link,
				CanonicalURL: CanonicalizeURL(link),
				Body:         stripHTML(rawBody),
				PublishedAt:  pub,
			})
		}
		return out, nil

	default:
		return nil, fmt.Errorf("unsupported feed root element %q", rootName)
	}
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
