package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

type gateway struct {
	password    string
	version     string // advertised opencode version until the real one is seen
	publicURL   *url.URL
	agentDir    string
	wakeTimeout time.Duration

	hub   *hub
	mgr   *manager
	pairs *pairCodes
	proxy *httputil.ReverseProxy

	infoMu sync.Mutex
	info   map[string]any // last /api/info seen from opencode
}

func newGateway(password string, publicURL *url.URL, agentDir string, h *hub, m *manager, wakeTimeout time.Duration) *gateway {
	g := &gateway{password: password, publicURL: publicURL, agentDir: agentDir, hub: h, mgr: m,
		pairs: newPairCodes(), wakeTimeout: wakeTimeout}
	tr := &http.Transport{
		DialContext:         h.dial,
		MaxIdleConnsPerHost: 32,
		IdleConnTimeout:     60 * time.Second,
		ForceAttemptHTTP2:   false,
	}
	prev := h.onSwap
	h.onSwap = func() {
		if prev != nil {
			prev()
		}
		tr.CloseIdleConnections()
	}
	g.proxy = &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = "codespace"
			// Keep the public Host: opencode derives its cookie name and its
			// same-origin CORS check from it.
			pr.Out.Host = pr.In.Host
			pr.SetXForwarded()
			if pr.In.URL.Path == "/api/info" {
				pr.Out.Header.Del("Accept-Encoding")
			}
		},
		Transport:      tr,
		FlushInterval:  -1,
		ModifyResponse: g.modifyResponse,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			slog.Warn("proxy error", "path", r.URL.Path, "err", err)
			writeJSON(w, http.StatusBadGateway, map[string]string{"_tag": "GatewayError", "message": "codespace unreachable: " + err.Error()})
		},
	}
	return g
}

// /api/info advertises the server's own (loopback) URLs; clients build
// pairing links from them, so point them at the public URL instead.
func (g *gateway) modifyResponse(resp *http.Response) error {
	if resp.Request.URL.Path != "/api/info" || resp.StatusCode != 200 {
		return nil
	}
	b, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return err
	}
	var info map[string]any
	if json.Unmarshal(b, &info) == nil {
		info["urls"] = []string{g.publicURL.String()}
		g.infoMu.Lock()
		g.info = info
		g.infoMu.Unlock()
		b, _ = json.Marshal(info)
	}
	resp.Body = io.NopCloser(bytes.NewReader(b))
	resp.ContentLength = int64(len(b))
	resp.Header.Set("Content-Length", strconv.Itoa(len(b)))
	return nil
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func unauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Basic realm="Secure Area"`)
	writeJSON(w, http.StatusUnauthorized, map[string]string{"_tag": "UnauthorizedError", "message": "Authentication required"})
}

func wantsHTML(r *http.Request) bool {
	return r.Method == http.MethodGet && strings.Contains(r.Header.Get("Accept"), "text/html")
}

// passive requests are made by idle clients (an open tab, a TUI sitting there):
// they never wake the codespace nor keep it awake.
func passive(r *http.Request) bool {
	if r.Method == http.MethodHead && r.URL.Path == "/api/info" {
		return true
	}
	if r.Method != http.MethodGet {
		return false
	}
	switch r.URL.Path {
	case "/api/info", "/api/event", "/api/session/active", "/api/health":
		return true
	}
	return false
}

func (g *gateway) secureCookies() bool { return g.publicURL.Scheme == "https" }

// setSessionCookie mirrors opencode: the cookie is named opencode_session, or
// opencode_session_<port> when the Host carries a port.
func (g *gateway) setSessionCookie(w http.ResponseWriter, r *http.Request) {
	name := cookieName
	if u, err := url.Parse("http://" + r.Host); err == nil && u.Port() != "" {
		name += "_" + u.Port()
	}
	http.SetCookie(w, &http.Cookie{
		Name: name, Value: mintToken(g.password, time.Now()), Path: "/",
		MaxAge: int(tokenTTL.Seconds()), HttpOnly: true, Secure: g.secureCookies(), SameSite: http.SameSiteLaxMode,
	})
}

func (g *gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	switch {
	case p == "/healthz":
		w.Write([]byte("ok"))
		return
	case p == tunnelPath:
		g.hub.ServeHTTP(w, r)
		return
	case strings.HasPrefix(p, "/_ocgw/agent/"):
		g.serveAgent(w, r)
		return
	case p == "/_ocgw/login":
		g.login(w, r)
		return
	}

	auth := authorized(r, g.password)

	switch {
	case p == "/_ocgw/status":
		if !auth {
			unauthorized(w)
			return
		}
		writeJSON(w, 200, g.mgr.status())
		return
	case p == "/_ocgw/wake" && r.Method == http.MethodPost:
		if !auth {
			unauthorized(w)
			return
		}
		g.mgr.wake()
		writeJSON(w, http.StatusAccepted, g.mgr.status())
		return
	case p == "/api/pair" && r.Method == http.MethodPost:
		// Pairing never needs the codespace: codes and tokens are ours.
		if !auth {
			unauthorized(w)
			return
		}
		writeJSON(w, 200, map[string]any{"code": g.pairs.issue(), "expires_in": int(pairCodeTTL.Seconds())})
		return
	case strings.HasPrefix(p, "/auth/connect/") && r.Method == http.MethodGet:
		code := strings.TrimPrefix(p, "/auth/connect/")
		if strings.Contains(code, "/") || !g.pairs.redeem(code) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"_tag": "UnauthorizedError", "message": "Invalid or expired pairing code"})
			return
		}
		slog.Info("pairing code redeemed", "remote", clientIP(r))
		if strings.Contains(r.Header.Get("Accept"), "text/html") {
			g.setSessionCookie(w, r)
			http.Redirect(w, r, "/", http.StatusFound)
			return
		}
		writeJSON(w, 200, map[string]string{"token": mintToken(g.password, time.Now())})
		return
	}

	if !auth {
		// Not an authenticated opencode client: never wake anything for it.
		// Page loads always go to our login page (opencode's UI has none for
		// a remote server); other requests (assets, ticket-authenticated
		// terminal websockets) reach opencode only if it is already up.
		if wantsHTML(r) {
			http.Redirect(w, r, "/_ocgw/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusFound)
			return
		}
		if g.mgr.ready() {
			g.proxy.ServeHTTP(w, r)
			return
		}
		unauthorized(w)
		return
	}

	if passive(r) {
		if !g.mgr.ready() {
			g.servePassiveAsleep(w, r)
			return
		}
		g.proxy.ServeHTTP(w, r)
		return
	}

	if !g.mgr.ready() && !g.mgr.status().Waking && !g.mayWake(r) {
		w.Header().Set("Retry-After", "30")
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"_tag": "CodespaceAsleep",
			"message": "codespace is asleep; reload the page or send a message to wake it"})
		return
	}

	end := g.mgr.begin()
	defer end()
	if !g.mgr.ready() {
		g.mgr.wake()
		if wantsHTML(r) && !strings.HasPrefix(p, "/api/") {
			g.startingPage(w, r)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), g.wakeTimeout)
		err := g.mgr.waitReady(ctx)
		cancel()
		if err != nil {
			w.Header().Set("Retry-After", "5")
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"_tag": "CodespaceStarting", "message": "codespace is not ready: " + err.Error()})
			return
		}
	}
	g.proxy.ServeHTTP(w, r)
}

// reconnectGrace: after the codespace goes away, clients reconnect and
// refetch their state in a burst; that must not undo the stop.
const reconnectGrace = 2 * time.Minute

// mayWake decides whether a request shows real intent to use opencode:
//   - page loads and any mutation (send a prompt, create a session...) do;
//   - background GETs from the web UI (cookie auth) never do: an open tab
//     refetches state whenever its event stream reconnects;
//   - CLI GETs (Basic auth: session list, TUI start) do, except right after a
//     disconnect, when an idle TUI is just reconnecting.
func (g *gateway) mayWake(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return true
	}
	if wantsHTML(r) {
		return true
	}
	if _, _, ok := r.BasicAuth(); !ok {
		return false
	}
	return time.Since(g.hub.lastDisconnect()) > reconnectGrace
}

// servePassiveAsleep answers idle-client traffic while the codespace sleeps.
func (g *gateway) servePassiveAsleep(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/api/info":
		g.infoMu.Lock()
		info := g.info
		g.infoMu.Unlock()
		if info == nil {
			// Clients probe /api/info with a 5s timeout before anything else,
			// far less than a cold start, so answer it ourselves.
			info = map[string]any{"version": g.version, "pid": 0, "urls": []string{g.publicURL.String()},
				"paths": map[string]string{"tmp": "/tmp/opencode"}, "capabilities": map[string]any{"persistentPty": true}}
		}
		writeJSON(w, 200, info)
	case "/api/session/active":
		writeJSON(w, 200, map[string]any{"data": map[string]any{}})
	case "/api/event":
		// Keep the event stream open without waking anything; close it once
		// the codespace is back so the client reconnects to the real one.
		fl, _ := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache, no-transform")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(200)
		if fl != nil {
			fl.Flush()
		}
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		n := 0
		for {
			select {
			case <-r.Context().Done():
				return
			case <-tick.C:
			}
			if g.mgr.ready() {
				return
			}
			if n++; n%15 == 0 {
				io.WriteString(w, ": codespace asleep\n\n")
				if fl != nil {
					fl.Flush()
				}
			}
		}
	default:
		w.Header().Set("Retry-After", "5")
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"_tag": "CodespaceAsleep", "message": "codespace is asleep"})
	}
}

func (g *gateway) serveAgent(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/_ocgw/agent/")
	if name != "linux-amd64" && name != "linux-arm64" {
		http.NotFound(w, r)
		return
	}
	f := filepath.Join(g.agentDir, "ocgw-"+name)
	if _, err := os.Stat(f); err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeFile(w, r, f)
}

func (g *gateway) login(w http.ResponseWriter, r *http.Request) {
	next := r.FormValue("next")
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") {
		next = "/"
	}
	if r.Method == http.MethodPost {
		pw := r.PostFormValue("password")
		if subtle.ConstantTimeCompare([]byte(pw), []byte(g.password)) == 1 {
			slog.Info("web login", "remote", clientIP(r))
			g.setSessionCookie(w, r)
			http.Redirect(w, r, next, http.StatusSeeOther)
			return
		}
		slog.Warn("failed web login", "remote", clientIP(r))
		time.Sleep(time.Second)
		renderLogin(w, next, "Wrong password.")
		return
	}
	renderLogin(w, next, "")
}

func (g *gateway) startingPage(w http.ResponseWriter, r *http.Request) {
	renderStarting(w, g.mgr.status())
}

func clientIP(r *http.Request) string {
	if v := r.Header.Get("X-Forwarded-For"); v != "" {
		ip, _, _ := strings.Cut(v, ",")
		return strings.TrimSpace(ip)
	}
	return r.RemoteAddr
}
