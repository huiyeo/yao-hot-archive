package web

import (
	"bytes"
	"container/list"
	"net/http"
	"sync"
	"time"
)

const (
	defaultGuestCacheTTL           = 60 * time.Second
	defaultGuestCacheMaxEntries    = 256
	defaultGuestCacheMaxTotalBytes = 8 << 20   // 8 MiB hard cap (ADR-0003)
	defaultGuestCacheMaxEntryBytes = 512 << 10 // 512 KiB per single response
)

type cachedResponse struct {
	status      int
	contentType string
	body        []byte
	storedAt    time.Time
}

type cacheItem struct {
	key  string
	resp cachedResponse
}

type guestCache struct {
	mu            sync.Mutex
	ttl           time.Duration
	maxEntries    int
	maxTotalBytes int
	maxEntryBytes int
	totalBytes    int
	ll            *list.List
	items         map[string]*list.Element
}

func newGuestCache(ttl time.Duration, maxEntries, maxTotalBytes, maxEntryBytes int) *guestCache {
	if ttl <= 0 {
		ttl = defaultGuestCacheTTL
	}
	if maxEntries <= 0 {
		maxEntries = defaultGuestCacheMaxEntries
	}
	if maxTotalBytes <= 0 {
		maxTotalBytes = defaultGuestCacheMaxTotalBytes
	}
	if maxEntryBytes <= 0 {
		maxEntryBytes = defaultGuestCacheMaxEntryBytes
	}
	return &guestCache{
		ttl:           ttl,
		maxEntries:    maxEntries,
		maxTotalBytes: maxTotalBytes,
		maxEntryBytes: maxEntryBytes,
		ll:            list.New(),
		items:         make(map[string]*list.Element),
	}
}

func (c *guestCache) Get(key string, now time.Time) (cachedResponse, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	elem, ok := c.items[key]
	if !ok {
		return cachedResponse{}, false
	}
	item := elem.Value.(*cacheItem)
	if now.Sub(item.resp.storedAt) >= c.ttl {
		c.removeElementLocked(elem)
		return cachedResponse{}, false
	}
	c.ll.MoveToFront(elem)
	return item.resp, true
}

func (c *guestCache) Set(key string, resp cachedResponse, now time.Time) {
	if len(resp.body) > c.maxEntryBytes {
		return
	}
	resp.storedAt = now
	bodyCopy := make([]byte, len(resp.body))
	copy(bodyCopy, resp.body)
	resp.body = bodyCopy

	c.mu.Lock()
	defer c.mu.Unlock()

	if existing, ok := c.items[key]; ok {
		c.removeElementLocked(existing)
	}

	// Evict expired entries from tail first.
	for elem := c.ll.Back(); elem != nil; {
		prev := elem.Prev()
		item := elem.Value.(*cacheItem)
		if now.Sub(item.resp.storedAt) >= c.ttl {
			c.removeElementLocked(elem)
		}
		elem = prev
	}

	// Evict least-recently-used entries until caps are satisfied.
	for c.ll.Len() > 0 && (c.ll.Len() >= c.maxEntries || c.totalBytes+len(resp.body) > c.maxTotalBytes) {
		c.removeElementLocked(c.ll.Back())
	}
	if len(resp.body) > c.maxTotalBytes {
		return
	}

	elem := c.ll.PushFront(&cacheItem{key: key, resp: resp})
	c.items[key] = elem
	c.totalBytes += len(resp.body)
}

func (c *guestCache) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ll.Init()
	c.items = make(map[string]*list.Element)
	c.totalBytes = 0
}

func (c *guestCache) removeElementLocked(elem *list.Element) {
	if elem == nil {
		return
	}
	item := elem.Value.(*cacheItem)
	c.ll.Remove(elem)
	delete(c.items, item.key)
	c.totalBytes -= len(item.resp.body)
	if c.totalBytes < 0 {
		c.totalBytes = 0
	}
}

type captureResponseWriter struct {
	header http.Header
	status int
	buf    bytes.Buffer
}

func newCaptureResponseWriter() *captureResponseWriter {
	return &captureResponseWriter{
		header: make(http.Header),
		status: http.StatusOK,
	}
}

func (w *captureResponseWriter) Header() http.Header {
	return w.header
}

func (w *captureResponseWriter) WriteHeader(statusCode int) {
	w.status = statusCode
}

func (w *captureResponseWriter) Write(p []byte) (int, error) {
	return w.buf.Write(p)
}

// InvalidatePublicCache immediately clears all cached guest HTML and public RSS responses.
func (s *Server) InvalidatePublicCache() {
	if s != nil && s.cache != nil {
		s.cache.Clear()
	}
}

func (s *Server) withGuestCache(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || s.cache == nil {
			next(w, r)
			return
		}
		// Strict isolation: owner responses NEVER read from or write into guest cache.
		if s.auth.IsOwnerRequest(r) {
			w.Header().Set("X-Cache", "BYPASS")
			w.Header().Set("Cache-Control", "private, no-store")
			next(w, r)
			return
		}

		key := s.requestBaseURL(r) + r.URL.RequestURI()
		now := s.clk.Now()
		if cached, ok := s.cache.Get(key, now); ok {
			if cached.contentType != "" {
				w.Header().Set("Content-Type", cached.contentType)
			}
			w.Header().Set("X-Cache", "HIT")
			w.Header().Set("Cache-Control", "public, max-age=60")
			w.WriteHeader(cached.status)
			_, _ = w.Write(cached.body)
			return
		}

		rec := newCaptureResponseWriter()
		next(rec, r)

		for k, vals := range rec.header {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		if rec.status == http.StatusOK {
			s.cache.Set(key, cachedResponse{
				status:      rec.status,
				contentType: rec.header.Get("Content-Type"),
				body:        rec.buf.Bytes(),
			}, s.clk.Now())
			w.Header().Set("X-Cache", "MISS")
			w.Header().Set("Cache-Control", "public, max-age=60")
		}
		w.WriteHeader(rec.status)
		_, _ = w.Write(rec.buf.Bytes())
	}
}
