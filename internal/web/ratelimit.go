package web

import (
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

type rateLimitTier int

const (
	rateTierPublic rateLimitTier = iota
	rateTierSearch
	rateTierTranslate
)

const (
	defaultPublicRatePerMin    = 60
	defaultSearchRatePerMin    = 20
	defaultTranslateRatePerMin = 10
	defaultRateWindow          = time.Minute
	maxTrackedIPsPerTier       = 4096
)

// RateLimitConfig configures per-IP per-minute thresholds for each public access tier.
type RateLimitConfig struct {
	PublicPerMin    int
	SearchPerMin    int
	TranslatePerMin int
}

type ipBucket struct {
	tokens     float64
	lastRefill time.Time
}

type tierLimiter struct {
	mu      sync.Mutex
	limit   int
	window  time.Duration
	buckets map[string]*ipBucket
}

func newTierLimiter(limit int, window time.Duration) *tierLimiter {
	return &tierLimiter{
		limit:   limit,
		window:  window,
		buckets: make(map[string]*ipBucket),
	}
}

func (l *tierLimiter) Allow(ip string, now time.Time) (bool, int) {
	if l.limit <= 0 {
		return true, 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	b, ok := l.buckets[ip]
	if !ok {
		if len(l.buckets) >= maxTrackedIPsPerTier {
			l.evictStaleLocked(now)
		}
		b = &ipBucket{
			tokens:     float64(l.limit),
			lastRefill: now,
		}
		l.buckets[ip] = b
	} else {
		elapsed := now.Sub(b.lastRefill)
		if elapsed > 0 {
			refill := elapsed.Seconds() * (float64(l.limit) / l.window.Seconds())
			b.tokens = math.Min(float64(l.limit), b.tokens+refill)
			b.lastRefill = now
		}
	}

	if b.tokens >= 1.0 {
		b.tokens -= 1.0
		return true, 0
	}

	needed := 1.0 - b.tokens
	ratePerSec := float64(l.limit) / l.window.Seconds()
	waitSec := int(math.Ceil(needed / ratePerSec))
	if waitSec < 1 {
		waitSec = 1
	}
	return false, waitSec
}

func (l *tierLimiter) evictStaleLocked(now time.Time) {
	cutoff := now.Add(-2 * l.window)
	for ip, b := range l.buckets {
		if b.lastRefill.Before(cutoff) {
			delete(l.buckets, ip)
		}
	}
	if len(l.buckets) >= maxTrackedIPsPerTier {
		// Evict oldest single entry to keep memory strictly bounded.
		var oldestIP string
		var oldestTime time.Time
		for ip, b := range l.buckets {
			if oldestIP == "" || b.lastRefill.Before(oldestTime) {
				oldestIP = ip
				oldestTime = b.lastRefill
			}
		}
		if oldestIP != "" {
			delete(l.buckets, oldestIP)
		}
	}
}

type tieredRateLimiter struct {
	tiers map[rateLimitTier]*tierLimiter
}

func newTieredRateLimiter(cfg RateLimitConfig) *tieredRateLimiter {
	pub := cfg.PublicPerMin
	if pub <= 0 {
		pub = defaultPublicRatePerMin
	}
	search := cfg.SearchPerMin
	if search <= 0 {
		search = defaultSearchRatePerMin
	}
	translate := cfg.TranslatePerMin
	if translate <= 0 {
		translate = defaultTranslateRatePerMin
	}
	return &tieredRateLimiter{
		tiers: map[rateLimitTier]*tierLimiter{
			rateTierPublic:    newTierLimiter(pub, defaultRateWindow),
			rateTierSearch:    newTierLimiter(search, defaultRateWindow),
			rateTierTranslate: newTierLimiter(translate, defaultRateWindow),
		},
	}
}

func (rl *tieredRateLimiter) Allow(tier rateLimitTier, ip string, now time.Time) (bool, int) {
	if rl == nil {
		return true, 0
	}
	tl, ok := rl.tiers[tier]
	if !ok {
		return true, 0
	}
	return tl.Allow(ip, now)
}

// extractClientIP extracts the client IP respecting Caddy-forwarded headers
// (X-Forwarded-For leftmost IP, then X-Real-IP, then RemoteAddr).
func extractClientIP(r *http.Request) string {
	if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
		first := xff
		if idx := strings.IndexByte(xff, ','); idx >= 0 {
			first = xff[:idx]
		}
		if ip := normalizeIP(first); ip != "" {
			return ip
		}
	}
	if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" {
		if ip := normalizeIP(xri); ip != "" {
			return ip
		}
	}
	if ip := normalizeIP(r.RemoteAddr); ip != "" {
		return ip
	}
	return "unknown"
}

func normalizeIP(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(raw); err == nil {
		raw = host
	}
	raw = strings.Trim(raw, "[]")
	if parsed := net.ParseIP(raw); parsed != nil {
		return parsed.String()
	}
	return raw
}

func (s *Server) withRateLimit(tier rateLimitTier, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.limiter == nil || s.auth.IsOwnerRequest(r) {
			next(w, r)
			return
		}
		ip := extractClientIP(r)
		allowed, retryAfter := s.limiter.Allow(tier, ip, s.clk.Now())
		if !allowed {
			w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
			if strings.HasPrefix(r.URL.Path, "/api/") || strings.Contains(r.Header.Get("Accept"), "application/json") {
				writeJSON(w, http.StatusTooManyRequests, map[string]string{
					"error": "请求过于频繁，请稍后再试",
				})
				return
			}
			http.Error(w, "请求过于频繁，请稍后再试", http.StatusTooManyRequests)
			return
		}
		next(w, r)
	}
}
