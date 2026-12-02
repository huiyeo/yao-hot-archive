package ingest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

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

	maxItems := cfg.MaxItems
	if maxItems <= 0 {
		maxItems = defaultWebListMaxItems
	}

	seen := make(map[string]struct{}, len(nodes))
	entries := make([]webListEntry, 0, min(len(nodes), maxItems))

	for _, node := range nodes {
		if len(entries) >= maxItems {
			break
		}
		linkNode := findLinkNode(node, linkSel, anchorSel)
		if linkNode == nil {
			continue
		}
		rawHref := strings.TrimSpace(getAttr(linkNode, "href"))
		if rawHref == "" || strings.HasPrefix(rawHref, "#") || strings.HasPrefix(strings.ToLower(rawHref), "javascript:") {
			continue
		}
		parsedHref, err := url.Parse(rawHref)
		if err != nil {
			continue
		}
		absURL := baseURL.ResolveReference(parsedHref).String()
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

func (c *Collector) fetchWebListMaterials(ctx context.Context, listURL string, cfg domain.SourceConfig, skipExisting bool, maxToFetch int) ([]domain.PreviewMaterial, int, error) {
	listData, _, err := c.fetchURL(ctx, listURL, cfg.UseJinaReader, true)
	if err != nil {
		return nil, 0, err
	}
	entries, err := extractWebListLinks(listData, listURL, cfg)
	if err != nil {
		return nil, 0, err
	}

	now := c.clk.Now()
	out := make([]domain.PreviewMaterial, 0, len(entries))
	skippedExisting := 0

	for _, entry := range entries {
		if skipExisting {
			exists, err := c.store.MaterialCanonicalURLExists(ctx, entry.CanonicalURL)
			if err != nil {
				return nil, skippedExisting, err
			}
			if exists {
				skippedExisting++
				continue
			}
		}
		if maxToFetch > 0 && len(out) >= maxToFetch {
			break
		}

		articleData, ct, err := c.fetchURL(ctx, entry.URL, cfg.UseJinaReader, false)
		if err != nil {
			return nil, skippedExisting, err
		}
		body, fallbackTitle, err := extractArticleContent(articleData, ct, cfg.ContentSelector)
		if err != nil {
			return nil, skippedExisting, err
		}
		title := entry.Title
		if title == "" {
			title = fallbackTitle
		}
		if title == "" && body == "" {
			continue
		}
		out = append(out, domain.PreviewMaterial{
			Title:        title,
			URL:          entry.URL,
			CanonicalURL: entry.CanonicalURL,
			Body:         body,
			PublishedAt:  now,
		})
	}
	return out, skippedExisting, nil
}
