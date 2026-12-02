package ingest

import (
	"bytes"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/andybalholm/cascadia"
	"golang.org/x/net/html"
)

var droppedElements = map[string]struct{}{
	"script":   {},
	"style":    {},
	"noscript": {},
	"svg":      {},
	"iframe":   {},
	"nav":      {},
	"header":   {},
	"footer":   {},
	"aside":    {},
	"form":     {},
	"button":   {},
	"template": {},
}

var noisyTokenKeywords = []string{
	"navbar", "nav-", "sidebar", "footer", "cookie", "advert", "ad-slot",
	"comment", "share-bar", "breadcrumb", "related-posts",
}

var blockElements = map[string]struct{}{
	"p":          {},
	"div":        {},
	"section":    {},
	"article":    {},
	"main":       {},
	"li":         {},
	"h1":         {},
	"h2":         {},
	"h3":         {},
	"h4":         {},
	"h5":         {},
	"h6":         {},
	"blockquote": {},
	"pre":        {},
	"tr":         {},
	"br":         {},
}

// extractArticleContent extracts clean readable text (and optional fallback title)
// from an HTML or plain-text/Markdown article response.
func extractArticleContent(raw []byte, contentType, contentSelector string) (body string, fallbackTitle string, err error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", "", nil
	}

	if !looksLikeHTML(trimmed, contentType) {
		return normalizePlainText(string(trimmed)), "", nil
	}

	doc, err := html.Parse(bytes.NewReader(trimmed))
	if err != nil {
		return "", "", fmt.Errorf("parse article html: %w", err)
	}

	fallbackTitle = extractHTMLTitle(doc)

	// Explicit content selector takes priority before stripping heuristic noise.
	if selStr := strings.TrimSpace(contentSelector); selStr != "" {
		sel, err := cascadia.Compile(selStr)
		if err != nil {
			return "", "", fmt.Errorf("invalid content_selector %q: %w", selStr, err)
		}
		if matched := cascadia.Query(doc, sel); matched != nil {
			stripNoiseNodes(matched, false)
			return extractStructuredText(matched), fallbackTitle, nil
		}
	}

	// Remove non-content elements across the document before selecting main container.
	stripNoiseNodes(doc, true)

	target := pickMainContentNode(doc)
	if target == nil {
		target = doc
	}
	return extractStructuredText(target), fallbackTitle, nil
}

func looksLikeHTML(data []byte, contentType string) bool {
	ct := strings.ToLower(contentType)
	if strings.Contains(ct, "text/plain") || strings.Contains(ct, "text/markdown") {
		return false
	}
	if strings.Contains(ct, "html") || strings.Contains(ct, "xml") {
		return true
	}
	sample := strings.ToLower(string(data[:min(len(data), 512)]))
	return strings.Contains(sample, "<html") ||
		strings.Contains(sample, "<!doctype") ||
		strings.Contains(sample, "<body") ||
		strings.Contains(sample, "<article") ||
		strings.Contains(sample, "<p>") ||
		strings.Contains(sample, "<div")
}

func extractHTMLTitle(doc *html.Node) string {
	for _, selector := range []string{"article h1", "main h1", "h1", "title"} {
		sel, err := cascadia.Compile(selector)
		if err != nil {
			continue
		}
		if n := cascadia.Query(doc, sel); n != nil {
			if txt := cleanInlineText(n); txt != "" {
				return txt
			}
		}
	}
	return ""
}

func stripNoiseNodes(root *html.Node, dropSemanticChrome bool) {
	var next *html.Node
	for child := root.FirstChild; child != nil; child = next {
		next = child.NextSibling
		if child.Type == html.CommentNode {
			root.RemoveChild(child)
			continue
		}
		if child.Type != html.ElementNode {
			continue
		}
		tag := strings.ToLower(child.Data)
		if tag == "script" || tag == "style" || tag == "noscript" || tag == "svg" || tag == "iframe" || tag == "template" {
			root.RemoveChild(child)
			continue
		}
		if dropSemanticChrome {
			if _, drop := droppedElements[tag]; drop || hasNoisyClassOrID(child) {
				root.RemoveChild(child)
				continue
			}
		}
		stripNoiseNodes(child, dropSemanticChrome)
	}
}

func hasNoisyClassOrID(n *html.Node) bool {
	if n.Data == "html" || n.Data == "body" || n.Data == "article" || n.Data == "main" {
		return false
	}
	for _, attr := range n.Attr {
		key := strings.ToLower(attr.Key)
		if key != "class" && key != "id" && key != "role" {
			continue
		}
		val := strings.ToLower(attr.Val)
		if key == "role" && (val == "navigation" || val == "banner" || val == "contentinfo" || val == "complementary") {
			return true
		}
		for _, kw := range noisyTokenKeywords {
			if strings.Contains(val, kw) {
				return true
			}
		}
	}
	return false
}

func pickMainContentNode(doc *html.Node) *html.Node {
	// Prefer <article> or <main> when they carry meaningful body content.
	for _, tag := range []string{"article", "main"} {
		sel, err := cascadia.Compile(tag)
		if err != nil {
			continue
		}
		var best *html.Node
		bestLen := 0
		for _, n := range cascadia.QueryAll(doc, sel) {
			l := utf8.RuneCountInString(extractStructuredText(n))
			if l > bestLen {
				bestLen = l
				best = n
			}
		}
		if best != nil && bestLen >= 20 {
			return best
		}
	}

	// Score candidate containers by paragraph text density.
	bodySel, _ := cascadia.Compile("body")
	body := cascadia.Query(doc, bodySel)
	if body == nil {
		return doc
	}

	var best *html.Node
	bestScore := 0
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			tag := strings.ToLower(n.Data)
			if tag == "div" || tag == "section" {
				score := scoreCandidateNode(n)
				if score > bestScore {
					bestScore = score
					best = n
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(body)
	if best != nil && bestScore >= 20 {
		return best
	}
	return body
}

func scoreCandidateNode(n *html.Node) int {
	pChars := 0
	linkChars := 0
	var count func(*html.Node, bool, bool)
	count = func(cur *html.Node, inP, inA bool) {
		if cur.Type == html.TextNode {
			length := utf8.RuneCountInString(strings.TrimSpace(cur.Data))
			if inP {
				pChars += length
			}
			if inA {
				linkChars += length
			}
			return
		}
		if cur.Type == html.ElementNode {
			tag := strings.ToLower(cur.Data)
			if tag == "p" {
				inP = true
			}
			if tag == "a" {
				inA = true
			}
		}
		for c := cur.FirstChild; c != nil; c = c.NextSibling {
			count(c, inP, inA)
		}
	}
	count(n, false, false)
	if pChars == 0 {
		return 0
	}
	return pChars - linkChars/2
}

func extractStructuredText(root *html.Node) string {
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		switch n.Type {
		case html.TextNode:
			b.WriteString(n.Data)
		case html.ElementNode:
			tag := strings.ToLower(n.Data)
			_, isBlock := blockElements[tag]
			if isBlock {
				b.WriteByte('\n')
			}
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				walk(c)
			}
			if isBlock {
				b.WriteByte('\n')
			}
		default:
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				walk(c)
			}
		}
	}
	walk(root)
	return normalizePlainText(b.String())
}

func cleanInlineText(root *html.Node) string {
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.TextNode {
			b.WriteString(n.Data)
			b.WriteByte(' ')
			return
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(root)
	return strings.Join(strings.Fields(b.String()), " ")
}

func normalizePlainText(raw string) string {
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	cleaned := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.Join(strings.Fields(line), " ")
		if line != "" {
			cleaned = append(cleaned, line)
		}
	}
	return strings.Join(cleaned, "\n")
}
