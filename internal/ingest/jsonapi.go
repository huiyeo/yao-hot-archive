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
	maxItems := defaultJSONMaxItems
	if strings.TrimSpace(cfg.ItemURLTemplate) != "" && maxItems > maxPreviewWebItems {
		maxItems = maxPreviewWebItems
	}
	candidates, err := c.buildJSONCandidates(ctx, sourceURL, cfg, maxItems, c.clk.Now())
	if err != nil {
		return nil, err
	}
	out := make([]domain.PreviewMaterial, 0, len(candidates))
	var firstErr error
	for _, cand := range candidates {
		mat, ok, err := cand.Resolve(ctx)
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

func (c *Collector) collectJSON(ctx context.Context, src domain.Source, collectedAt time.Time, remaining int) (domain.CollectResult, string, error) {
	candidates, err := c.buildJSONCandidates(ctx, src.URL, src.Config, defaultJSONMaxItems, collectedAt)
	if err != nil {
		return domain.CollectResult{}, "", err
	}
	return c.collectCandidates(ctx, src, candidates, collectedAt, remaining)
}

func (c *Collector) buildJSONCandidates(ctx context.Context, sourceURL string, cfg domain.SourceConfig, maxItems int, fallbackTime time.Time) ([]materialCandidate, error) {
	raw, _, err := c.fetch(ctx, sourceURL, fetchOptions{})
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

	candidates := make([]materialCandidate, 0, limit)
	for i := 0; i < limit; i++ {
		elem := arr[i]
		if itemTmpl != "" {
			idStr := extractItemID(elem)
			if idStr == "" {
				continue
			}
			detailURL := strings.ReplaceAll(itemTmpl, "{id}", url.PathEscape(idStr))
			candidates = append(candidates, materialCandidate{
				Resolve: func(ctx context.Context) (domain.PreviewMaterial, bool, error) {
					detailRaw, _, err := c.fetch(ctx, detailURL, fetchOptions{})
					if err != nil {
						return domain.PreviewMaterial{}, false, err
					}
					decoded, err := decodeJSONAny(detailRaw)
					if err != nil {
						return domain.PreviewMaterial{}, false, fmt.Errorf("parse json detail %s: %w", detailURL, err)
					}
					obj, ok := decoded.(map[string]any)
					if !ok {
						return domain.PreviewMaterial{}, false, nil
					}
					mat, ok := mapJSONObjectToMaterial(obj, baseURL, titleField, urlField, bodyField, pubField, fallbackTime)
					return mat, ok, nil
				},
			})
			continue
		}

		obj, ok := elem.(map[string]any)
		if !ok {
			continue
		}
		mat, ok := mapJSONObjectToMaterial(obj, baseURL, titleField, urlField, bodyField, pubField, fallbackTime)
		if !ok {
			continue
		}
		candidates = append(candidates, materialCandidate{
			CanonicalURL: mat.CanonicalURL,
			Resolve: func(context.Context) (domain.PreviewMaterial, bool, error) {
				return mat, true, nil
			},
		})
	}
	return candidates, nil
}

func mapJSONObjectToMaterial(obj map[string]any, baseURL *url.URL, titleField, urlField, bodyField, pubField string, fallbackTime time.Time) (domain.PreviewMaterial, bool) {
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
		return domain.PreviewMaterial{}, false
	}
	return domain.PreviewMaterial{
		Title:        title,
		URL:          link,
		CanonicalURL: CanonicalizeURL(link),
		Body:         stripHTML(rawBody),
		PublishedAt:  pubTime,
	}, true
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
