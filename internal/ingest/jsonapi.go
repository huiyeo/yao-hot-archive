package ingest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/huiyeo/yao-hot/internal/clock"
	"github.com/huiyeo/yao-hot/internal/domain"
)

const defaultJSONMaxItems = 30

func (c *Collector) previewJSON(ctx context.Context, sourceURL string, cfg domain.SourceConfig) ([]domain.PreviewMaterial, error) {
	maxItems := cfg.MaxItems
	if maxItems <= 0 {
		maxItems = defaultJSONMaxItems
	}
	if strings.TrimSpace(cfg.ItemURLTemplate) != "" && maxItems > maxPreviewWebItems {
		maxItems = maxPreviewWebItems
	}
	items, err := c.fetchJSONMaterials(ctx, sourceURL, cfg, maxItems, c.clk.Now())
	if err != nil {
		return nil, err
	}
	return items, nil
}

func (c *Collector) collectJSON(ctx context.Context, src domain.Source, collectedAt time.Time, remaining int) (domain.CollectResult, error) {
	maxItems := src.Config.MaxItems
	if maxItems <= 0 {
		maxItems = defaultJSONMaxItems
	}
	items, err := c.fetchJSONMaterials(ctx, src.URL, src.Config, maxItems, collectedAt)
	if err != nil {
		return domain.CollectResult{}, err
	}
	return c.persistMaterials(ctx, src, items, collectedAt, remaining)
}

func (c *Collector) fetchJSONMaterials(ctx context.Context, sourceURL string, cfg domain.SourceConfig, maxItems int, fallbackTime time.Time) ([]domain.PreviewMaterial, error) {
	raw, _, err := c.fetchURL(ctx, sourceURL, false, false)
	if err != nil {
		return nil, err
	}
	root, err := decodeJSONAny(raw)
	if err != nil {
		return nil, fmt.Errorf("parse json source: %w", err)
	}

	target := root
	if path := strings.TrimSpace(cfg.ItemsPath); path != "" {
		v, ok := lookupJSONPath(root, path)
		if !ok {
			return nil, fmt.Errorf("json items_path %q not found", path)
		}
		target = v
	}

	arr, ok := target.([]any)
	if !ok {
		return nil, errors.New("json items_path must resolve to an array")
	}

	titleField := strings.TrimSpace(cfg.TitleField)
	if titleField == "" {
		titleField = "title"
	}
	urlField := strings.TrimSpace(cfg.URLField)
	if urlField == "" {
		urlField = "url"
	}
	bodyField := strings.TrimSpace(cfg.BodyField)
	pubField := strings.TrimSpace(cfg.PublishedField)
	itemTmpl := strings.TrimSpace(cfg.ItemURLTemplate)

	baseURL, _ := url.Parse(strings.TrimSpace(sourceURL))

	limit := len(arr)
	if maxItems > 0 && limit > maxItems {
		limit = maxItems
	}

	out := make([]domain.PreviewMaterial, 0, limit)
	for i := 0; i < limit; i++ {
		elem := arr[i]
		var obj map[string]any

		if itemTmpl != "" {
			idStr := extractItemID(elem)
			if idStr == "" {
				continue
			}
			detailURL := strings.ReplaceAll(itemTmpl, "{id}", url.PathEscape(idStr))
			detailRaw, _, err := c.fetchURL(ctx, detailURL, false, false)
			if err != nil {
				return nil, err
			}
			decoded, err := decodeJSONAny(detailRaw)
			if err != nil {
				return nil, fmt.Errorf("parse json detail %s: %w", detailURL, err)
			}
			m, ok := decoded.(map[string]any)
			if !ok {
				continue
			}
			obj = m
		} else {
			m, ok := elem.(map[string]any)
			if !ok {
				continue
			}
			obj = m
		}

		rawTitle := jsonStringAt(obj, titleField)
		rawLink := jsonStringAt(obj, urlField)
		if rawLink != "" && baseURL != nil {
			if parsed, err := url.Parse(rawLink); err == nil && !parsed.IsAbs() {
				rawLink = baseURL.ResolveReference(parsed).String()
			}
		}
		rawBody := ""
		if bodyField != "" {
			rawBody = jsonStringAt(obj, bodyField)
		}
		pubTime := fallbackTime.In(clock.ShanghaiLocation)
		if pubField != "" {
			if v, ok := lookupJSONPath(obj, pubField); ok {
				pubTime = parseJSONTimestamp(v, fallbackTime)
			}
		}

		title := cleanText(rawTitle)
		link := strings.TrimSpace(rawLink)
		if title == "" && link == "" {
			continue
		}
		out = append(out, domain.PreviewMaterial{
			Title:        title,
			URL:          link,
			CanonicalURL: CanonicalizeURL(link),
			Body:         stripHTML(rawBody),
			PublishedAt:  pubTime,
		})
	}
	return out, nil
}

func decodeJSONAny(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

func lookupJSONPath(root any, path string) (any, bool) {
	cur := root
	for _, seg := range strings.Split(path, ".") {
		seg = strings.TrimSpace(seg)
		if seg == "" {
			continue
		}
		obj, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		next, exists := obj[seg]
		if !exists {
			return nil, false
		}
		cur = next
	}
	return cur, true
}

func jsonStringAt(obj map[string]any, path string) string {
	v, ok := lookupJSONPath(obj, path)
	if !ok || v == nil {
		return ""
	}
	switch t := v.(type) {
	case string:
		return strings.TrimSpace(t)
	case json.Number:
		return t.String()
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(t)
	default:
		return ""
	}
}

func extractItemID(elem any) string {
	switch t := elem.(type) {
	case json.Number:
		return t.String()
	case string:
		return strings.TrimSpace(t)
	case float64:
		return strconv.FormatInt(int64(t), 10)
	case map[string]any:
		return jsonStringAt(t, "id")
	default:
		return ""
	}
}

func parseJSONTimestamp(v any, fallback time.Time) time.Time {
	switch t := v.(type) {
	case json.Number:
		if n, err := t.Int64(); err == nil {
			return unixToShanghai(n)
		}
		if f, err := t.Float64(); err == nil {
			return unixToShanghai(int64(f))
		}
	case float64:
		return unixToShanghai(int64(t))
	case string:
		s := strings.TrimSpace(t)
		if s == "" {
			return fallback.In(clock.ShanghaiLocation)
		}
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return unixToShanghai(n)
		}
		return parseFeedDate(s, fallback)
	}
	return fallback.In(clock.ShanghaiLocation)
}

func unixToShanghai(n int64) time.Time {
	if n > 1e12 {
		return time.UnixMilli(n).In(clock.ShanghaiLocation)
	}
	return time.Unix(n, 0).In(clock.ShanghaiLocation)
}
