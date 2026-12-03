package web

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/huiyeo/yao-hot/internal/clock"
)

const defaultSiteDescription = "yao-hot —— 个人外界信息聚合平台，按关注领域精选高价值资料、聚合全站热点事件并每日 08:00 自动编发中文日报。"

// Fixed site-wide share card image (1200x630 SVG); per-article dynamic OG images are intentionally out of scope.
const siteOGCardSVG = `<?xml version="1.0" encoding="UTF-8"?>
<svg xmlns="http://www.w3.org/2000/svg" width="1200" height="630" viewBox="0 0 1200 630">
  <defs>
    <linearGradient id="bg" x1="0" y1="0" x2="1" y2="1">
      <stop offset="0%" stop-color="#0f172a"/>
      <stop offset="55%" stop-color="#1e293b"/>
      <stop offset="100%" stop-color="#1d4ed8"/>
    </linearGradient>
    <linearGradient id="badge" x1="0" y1="0" x2="1" y2="1">
      <stop offset="0%" stop-color="#3b82f6"/>
      <stop offset="100%" stop-color="#7c3aed"/>
    </linearGradient>
  </defs>
  <rect width="1200" height="630" fill="url(#bg)"/>
  <rect x="72" y="72" width="1056" height="486" rx="28" fill="rgba(255,255,255,0.06)" stroke="rgba(255,255,255,0.14)" stroke-width="2"/>
  <rect x="120" y="132" width="84" height="84" rx="22" fill="url(#badge)"/>
  <text x="162" y="187" text-anchor="middle" font-family="system-ui, -apple-system, sans-serif" font-size="36" font-weight="700" fill="#ffffff">YH</text>
  <text x="228" y="190" font-family="system-ui, -apple-system, sans-serif" font-size="56" font-weight="700" fill="#f8fafc">yao-hot</text>
  <text x="120" y="296" font-family="PingFang SC, Microsoft YaHei, system-ui, sans-serif" font-size="40" font-weight="600" fill="#e2e8f0">个人外界信息聚合 · 精选 · 事件 · 每日日报</text>
  <text x="120" y="366" font-family="PingFang SC, Microsoft YaHei, system-ui, sans-serif" font-size="26" fill="#94a3b8">按关注领域独立精选，跨信源聚合热点事件，每天 08:00 自动出刊。</text>
</svg>`

func (s *Server) handleOGCardSVG(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "image/svg+xml; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(siteOGCardSVG))
}

func (s *Server) handleRobotsTxt(w http.ResponseWriter, r *http.Request) {
	base := s.requestBaseURL(r)
	var b strings.Builder
	b.WriteString("User-agent: *\n")
	b.WriteString("Allow: /\n")
	b.WriteString("Disallow: /admin\n")
	b.WriteString("Disallow: /api/\n")
	b.WriteString("Disallow: /rss/private/\n")
	b.WriteString("Sitemap: " + base + "/sitemap.xml\n")

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(b.String()))
}

type sitemapURLSet struct {
	XMLName xml.Name     `xml:"urlset"`
	Xmlns   string       `xml:"xmlns,attr"`
	URLs    []sitemapURL `xml:"url"`
}

type sitemapURL struct {
	Loc     string `xml:"loc"`
	LastMod string `xml:"lastmod,omitempty"`
}

func formatSitemapLastMod(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.In(clock.ShanghaiLocation).Format(time.RFC3339)
}

func (s *Server) handleSitemapXML(w http.ResponseWriter, r *http.Request) {
	data, err := s.store.GetPublicSitemapData(r.Context(), 500)
	if err != nil {
		http.Error(w, "generate sitemap failed", http.StatusInternalServerError)
		return
	}
	base := s.requestBaseURL(r)
	nowMod := formatSitemapLastMod(s.clk.Now())

	urls := []sitemapURL{
		{Loc: base + "/", LastMod: nowMod},
		{Loc: base + "/digest", LastMod: nowMod},
		{Loc: base + "/digests", LastMod: nowMod},
	}
	for _, it := range data.Interests {
		urls = append(urls, sitemapURL{
			Loc:     fmt.Sprintf("%s/interests/%s", base, it.Slug),
			LastMod: formatSitemapLastMod(it.UpdatedAt),
		})
	}
	for _, m := range data.Materials {
		urls = append(urls, sitemapURL{
			Loc:     fmt.Sprintf("%s/materials/%d", base, m.MaterialID),
			LastMod: formatSitemapLastMod(m.UpdatedAt),
		})
	}
	for _, ev := range data.Events {
		urls = append(urls, sitemapURL{
			Loc:     fmt.Sprintf("%s/events/%d", base, ev.EventID),
			LastMod: formatSitemapLastMod(ev.LastActivityAt),
		})
	}
	for _, d := range data.Digests {
		urls = append(urls, sitemapURL{
			Loc:     fmt.Sprintf("%s/digest/%s", base, d.DigestDate),
			LastMod: formatSitemapLastMod(d.GeneratedAt),
		})
	}

	doc := sitemapURLSet{
		Xmlns: "http://www.sitemaps.org/schemas/sitemap/0.9",
		URLs:  urls,
	}
	var buf bytes.Buffer
	buf.WriteString(xml.Header)
	enc := xml.NewEncoder(&buf)
	enc.Indent("", "  ")
	if err := enc.Encode(doc); err != nil {
		http.Error(w, "encode sitemap failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = buf.WriteTo(w)
}

func trimMetaDescription(raw string) string {
	cleaned := strings.Join(strings.Fields(strings.TrimSpace(raw)), " ")
	if cleaned == "" {
		return defaultSiteDescription
	}
	runes := []rune(cleaned)
	if len(runes) > 160 {
		return string(runes[:157]) + "…"
	}
	return cleaned
}

// renderPage enriches template data with canonical URL, meta description, fixed site OG image,
// and Open Graph / Twitter Card metadata before rendering.
func (s *Server) renderPage(w http.ResponseWriter, r *http.Request, status int, page string, data map[string]any) {
	if data == nil {
		data = make(map[string]any)
	}
	base := s.requestBaseURL(r)
	if desc, ok := data["MetaDescription"].(string); !ok || strings.TrimSpace(desc) == "" {
		data["MetaDescription"] = defaultSiteDescription
	} else {
		data["MetaDescription"] = trimMetaDescription(desc)
	}
	if canon, ok := data["CanonicalURL"].(string); !ok || strings.TrimSpace(canon) == "" {
		path := r.URL.Path
		if path == "" {
			path = "/"
		}
		data["CanonicalURL"] = base + path
	}
	if ogType, ok := data["OGType"].(string); !ok || strings.TrimSpace(ogType) == "" {
		data["OGType"] = "website"
	}
	data["OGImageURL"] = base + "/static/og-card.svg"
	s.tmpl.render(w, status, page, data)
}
