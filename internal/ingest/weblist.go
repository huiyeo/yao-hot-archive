package ingest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/andybalholm/cascadia"
	"golang.org/x/net/html"

	"github.com/huiyeo/yao-hot/internal/domain"
)

const defaultWebListMaxItems = 20

type webListEntry struct {
	Title        string
	URL          string
	CanonicalURL string
}

func extractWebListLinks(raw []byte, baseURLStr string, cfg domain.SourceConfig) ([]webListEntry, error) {
	selector := strings.TrimSpace(cfg.ListSelector)
	if selector == "" {
		return nil, errors.New("web_list list_selector is required")
	}
	listSel, err := cascadia.Compile(selector)
	if err != nil {
		return nil, fmt.Errorf("invalid list_selector %q: %w", selector, err)
	}

	var linkSel cascadia.Selector
	if s := strings.TrimSpace(cfg.LinkSelector); s != "" {
		linkSel, err = cascadia.Compile(s)
		if err != nil {
			return nil, fmt.Errorf("invalid link_selector %q: %w", s, err)
		}
	}

	var titleSel cascadia.Selector
	if s := strings.TrimSpace(cfg.TitleSelector); s != "" {
		titleSel, err = cascadia.Compile(s)
		if err != nil {
			return nil, fmt.Errorf("invalid title_selector %q: %w", s, err)
		}
	}

	baseURL, err := url.Parse(strings.TrimSpace(baseURLStr))
	if err != nil {
		return nil, fmt.Errorf("parse web_list base url: %w", err)
	}

	doc, err := html.Parse(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("parse web_list html: %w", err)
	}

	anchorSel, _ := cascadia.Compile("a[href]")
	nodes := cascadia.QueryAll(doc, listSel)

	seen := make(map[string]struct{}, len(nodes))
	entries := make([]webListEntry, 0, min(len(nodes), defaultWebListMaxItems))

	for _, node := range nodes {
		if len(entries) >= defaultWebListMaxItems {
			break
		}
		linkNode := findLinkNode(node, linkSel, anchorSel)
		if linkNode == nil {
			continue
		}
		rawHref := strings.TrimSpace(getAttr(linkNode, "href"))
		if rawHref == "" || strings.HasPrefix(rawHref, "#") {
			continue
		}
		parsedHref, err := url.Parse(rawHref)
		if err != nil {
			continue
		}
		resolved := baseURL.ResolveReference(parsedHref)
		scheme := strings.ToLower(resolved.Scheme)
		if scheme != "http" && scheme != "https" {
			continue
		}
		absURL := resolved.String()
		canonical := CanonicalizeURL(absURL)
		if canonical == "" {
			continue
		}
		if _, dup := seen[canonical]; dup {
			continue
		}
		seen[canonical] = struct{}{}

		title := extractEntryTitle(node, linkNode, titleSel)
		entries = append(entries, webListEntry{
			Title:        title,
			URL:          absURL,
			CanonicalURL: canonical,
		})
	}
	return entries, nil
}

func findLinkNode(node *html.Node, linkSel, anchorSel cascadia.Selector) *html.Node {
	if linkSel != nil {
		return cascadia.Query(node, linkSel)
	}
	if node.Type == html.ElementNode && strings.EqualFold(node.Data, "a") && getAttr(node, "href") != "" {
		return node
	}
	return cascadia.Query(node, anchorSel)
}

func extractEntryTitle(container, linkNode *html.Node, titleSel cascadia.Selector) string {
	if titleSel != nil {
		if tn := cascadia.Query(container, titleSel); tn != nil {
			if txt := cleanInlineText(tn); txt != "" {
				return txt
			}
		}
	}
	if txt := cleanInlineText(linkNode); txt != "" {
		return txt
	}
	if attr := strings.TrimSpace(getAttr(linkNode, "title")); attr != "" {
		return attr
	}
	return cleanInlineText(container)
}

func getAttr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return a.Val
		}
	}
	return ""
}

func (c *Collector) fetchAndExtractWebEntry(ctx context.Context, entry webListEntry, cfg domain.SourceConfig, fallbackTime time.Time) (domain.PreviewMaterial, bool, error) {
	articleData, ct, err := c.fetch(ctx, entry.URL, fetchOptions{
		UseJina:    cfg.UseJinaReader,
		PreferHTML: strings.TrimSpace(cfg.ContentSelector) != "",
	})
	if err != nil {
		return domain.PreviewMaterial{}, false, err
	}
	body, fallbackTitle, err := extractArticleContent(articleData, ct, cfg.ContentSelector)
	if err != nil {
		return domain.PreviewMaterial{}, false, err
	}
	title := entry.Title
	if title == "" {
		title = fallbackTitle
	}
	if title == "" && body == "" {
		return domain.PreviewMaterial{}, false, nil
	}
	return domain.PreviewMaterial{
		Title:        title,
		URL:          entry.URL,
		CanonicalURL: entry.CanonicalURL,
		Body:         body,
		PublishedAt:  fallbackTime,
	}, true, nil
}

func (c *Collector) previewWebList(ctx context.Context, listURL string, cfg domain.SourceConfig) ([]domain.PreviewMaterial, error) {
	listData, _, err := c.fetch(ctx, listURL, fetchOptions{UseJina: cfg.UseJinaReader, PreferHTML: true})
	if err != nil {
		return nil, err
	}
	entries, err := extractWebListLinks(listData, listURL, cfg)
	if err != nil {
		return nil, err
	}
	limit := min(len(entries), maxPreviewWebItems)
	now := c.clk.Now()
	out := make([]domain.PreviewMaterial, 0, limit)
	var firstErr error
	for _, entry := range entries[:limit] {
		mat, ok, err := c.fetchAndExtractWebEntry(ctx, entry, cfg, now)
		if err != nil {
			if errors.Is(err, ErrResponseTooLarge) {
				return nil, err
			}
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if ok {
			out = append(out, mat)
		}
	}
	if len(out) == 0 && firstErr != nil {
		return nil, firstErr
	}
	return out, nil
}

func (c *Collector) collectWebList(ctx context.Context, src domain.Source, collectedAt time.Time, remaining int) (domain.CollectResult, string, error) {
	listData, _, err := c.fetch(ctx, src.URL, fetchOptions{UseJina: src.Config.UseJinaReader, PreferHTML: true})
	if err != nil {
		return domain.CollectResult{}, "", err
	}
	entries, err := extractWebListLinks(listData, src.URL, src.Config)
	if err != nil {
		return domain.CollectResult{}, "", err
	}

	candidates := make([]materialCandidate, len(entries))
	for i := range entries {
		entry := entries[i]
		candidates[i] = materialCandidate{
			CanonicalURL: entry.CanonicalURL,
			Resolve: func(ctx context.Context) (domain.PreviewMaterial, bool, error) {
				return c.fetchAndExtractWebEntry(ctx, entry, src.Config, collectedAt)
			},
		}
	}
	return c.collectCandidates(ctx, src, candidates, collectedAt, remaining)
}
