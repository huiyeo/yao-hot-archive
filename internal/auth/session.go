package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/huiyeo/yao-hot/internal/clock"
)

const (
	// SessionCookieName is the HttpOnly signed session cookie for 站主.
	SessionCookieName = "yao_hot_session"
	defaultSessionTTL = 7 * 24 * time.Hour
)

// Manager handles 站主 password verification and signed HttpOnly session cookies.
type Manager struct {
	passwordHash [32]byte
	secret       []byte
	cookieSecure bool
	sessionTTL   time.Duration
	clk          clock.Clock
}

// NewManager creates an auth Manager. If secret is empty, a random 32-byte secret is generated.
func NewManager(adminPassword, secret string, cookieSecure bool, clk clock.Clock) (*Manager, error) {
	if adminPassword == "" {
		return nil, errors.New("admin password is required")
	}
	if clk == nil {
		clk = clock.RealClock{}
	}
	var secretBytes []byte
	if secret != "" {
		secretBytes = []byte(secret)
	} else {
		secretBytes = make([]byte, 32)
		if _, err := rand.Read(secretBytes); err != nil {
			return nil, fmt.Errorf("generate session secret: %w", err)
		}
	}

	return &Manager{
		passwordHash: sha256.Sum256([]byte(adminPassword)),
		secret:       secretBytes,
		cookieSecure: cookieSecure,
		sessionTTL:   defaultSessionTTL,
		clk:          clk,
	}, nil
}

// VerifyPassword checks candidate against the configured 站主 password in constant time.
func (m *Manager) VerifyPassword(candidate string) bool {
	sum := sha256.Sum256([]byte(candidate))
	return subtle.ConstantTimeCompare(m.passwordHash[:], sum[:]) == 1
}

// IssueCookie creates a signed HttpOnly session cookie valid from clk.Now().
func (m *Manager) IssueCookie() *http.Cookie {
	exp := m.clk.Now().Add(m.sessionTTL)
	expStr := strconv.FormatInt(exp.Unix(), 10)
	sig := m.sign(expStr)
	return &http.Cookie{
		Name:     SessionCookieName,
		Value:    expStr + "." + sig,
		Path:     "/",
		Expires:  exp,
		MaxAge:   int(m.sessionTTL.Seconds()),
		HttpOnly: true,
		Secure:   m.cookieSecure,
		SameSite: http.SameSiteLaxMode,
	}
}

// ClearCookie returns an expired cookie that clears the 站主 session.
func (m *Manager) ClearCookie() *http.Cookie {
	return &http.Cookie{
		Name:     SessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   m.cookieSecure,
		SameSite: http.SameSiteLaxMode,
	}
}

// IsOwnerRequest reports whether r carries a valid, non-expired signed 站主 session cookie.
func (m *Manager) IsOwnerRequest(r *http.Request) bool {
	c, err := r.Cookie(SessionCookieName)
	if err != nil || c.Value == "" {
		return false
	}
	return m.ValidateToken(c.Value)
}

// ValidateToken verifies the signature and expiration of a session token.
func (m *Manager) ValidateToken(token string) bool {
	expStr, sig, ok := strings.Cut(token, ".")
	if !ok || expStr == "" || sig == "" {
		return false
	}
	expected := m.sign(expStr)
	if subtle.ConstantTimeCompare([]byte(sig), []byte(expected)) != 1 {
		return false
	}
	expUnix, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil {
		return false
	}
	return m.clk.Now().Unix() < expUnix
}

func (m *Manager) sign(expStr string) string {
	mac := hmac.New(sha256.New, m.secret)
	mac.Write([]byte("yao-hot:owner:"))
	mac.Write([]byte(expStr))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}
