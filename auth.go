package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// opencode v2 session tokens are stateless: "<unix-expiry>.<sig>" where
//   key = HMAC-SHA256(password, "opencode-session-v1")
//   sig = base64url(HMAC-SHA256(key, "<unix-expiry>"))
// Sharing the server password with the codespace lets the gateway validate
// (and mint) tokens without waking the codespace.
const (
	tokenTTL     = 30 * 24 * time.Hour
	pairCodeTTL  = 5 * time.Minute
	opencodeUser = "opencode"
	cookieName   = "opencode_session"
)

func signExpiry(password, expiry string) string {
	k := hmac.New(sha256.New, []byte(password))
	k.Write([]byte("opencode-session-v1"))
	m := hmac.New(sha256.New, k.Sum(nil))
	m.Write([]byte(expiry))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func mintToken(password string, now time.Time) string {
	exp := strconv.FormatInt(now.Add(tokenTTL).Unix(), 10)
	return exp + "." + signExpiry(password, exp)
}

func validToken(password, token string, now time.Time) bool {
	exp, sig, ok := strings.Cut(token, ".")
	if !ok || strings.Contains(sig, ".") {
		return false
	}
	n, err := strconv.ParseInt(exp, 10, 64)
	if err != nil || n <= now.Unix() {
		return false
	}
	return hmac.Equal([]byte(sig), []byte(signExpiry(password, exp)))
}

// validCredential accepts the raw server password or a session token, like
// opencode's Basic-auth check does.
func validCredential(password, cred string) bool {
	if cred == "" {
		return false
	}
	if subtle.ConstantTimeCompare([]byte(cred), []byte(password)) == 1 {
		return true
	}
	return validToken(password, cred, time.Now())
}

// authorized reports whether r carries credentials opencode would accept:
// Basic opencode:<password|token>, or an opencode_session[_<port>] cookie.
func authorized(r *http.Request, password string) bool {
	if u, p, ok := r.BasicAuth(); ok {
		return u == opencodeUser && validCredential(password, p)
	}
	for _, c := range r.Cookies() {
		if c.Name == cookieName || strings.HasPrefix(c.Name, cookieName+"_") {
			if validToken(password, c.Value, time.Now()) {
				return true
			}
		}
	}
	return false
}

// tunnelKey is what the in-codespace agent presents to the gateway.
func tunnelKey(password string) string {
	m := hmac.New(sha256.New, []byte(password))
	m.Write([]byte("ocgw-tunnel-v1"))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func randomString(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// pairCodes are single-use codes for /auth/connect/:code links, issued by the
// gateway itself so pairing works while the codespace is asleep.
type pairCodes struct {
	mu    sync.Mutex
	codes map[string]time.Time
}

func newPairCodes() *pairCodes { return &pairCodes{codes: map[string]time.Time{}} }

func (p *pairCodes) issue() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	for c, exp := range p.codes {
		if now.After(exp) {
			delete(p.codes, c)
		}
	}
	code := randomString(16)
	p.codes[code] = now.Add(pairCodeTTL)
	return code
}

func (p *pairCodes) redeem(code string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	exp, ok := p.codes[code]
	delete(p.codes, code)
	return ok && time.Now().Before(exp)
}
