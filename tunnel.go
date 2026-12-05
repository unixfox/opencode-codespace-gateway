package main

import (
	"context"
	"crypto/subtle"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/hashicorp/yamux"
)

const tunnelPath = "/_ocgw/tunnel"

func yamuxConfig() *yamux.Config {
	c := yamux.DefaultConfig()
	c.EnableKeepAlive = true
	c.KeepAliveInterval = 20 * time.Second
	c.ConnectionWriteTimeout = 30 * time.Second
	c.MaxStreamWindowSize = 1 << 20
	c.LogOutput = io.Discard
	return c
}

// hub holds the (single) live tunnel session from the codespace agent.
type hub struct {
	key string

	mu      sync.Mutex
	sess    *yamux.Session
	changed chan struct{} // closed and replaced whenever sess changes
	onSwap  func()
	lostAt  time.Time // when the last session ended
}

func (h *hub) lastDisconnect() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.lostAt
}

func newHub(key string) *hub { return &hub{key: key, changed: make(chan struct{})} }

func (h *hub) swap(s *yamux.Session) {
	h.mu.Lock()
	old := h.sess
	h.sess = s
	close(h.changed)
	h.changed = make(chan struct{})
	h.mu.Unlock()
	if old != nil && old != s {
		old.Close()
	}
	if h.onSwap != nil {
		h.onSwap()
	}
}

// current returns the live session (nil if none) and a channel closed on the
// next change.
func (h *hub) current() (*yamux.Session, <-chan struct{}) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sess != nil && h.sess.IsClosed() {
		h.sess = nil
	}
	return h.sess, h.changed
}

func (h *hub) connected() bool { s, _ := h.current(); return s != nil }

func (h *hub) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	s, _ := h.current()
	if s == nil {
		return nil, errors.New("codespace not connected")
	}
	return s.Open()
}

// ServeHTTP accepts the agent's websocket and turns it into a yamux client
// session (the gateway opens streams, the agent serves them).
func (h *hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	got := r.Header.Get("Authorization")
	if subtle.ConstantTimeCompare([]byte(got), []byte("Bearer "+h.key)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return
	}
	c.SetReadLimit(-1)
	conn := websocket.NetConn(context.Background(), c, websocket.MessageBinary)
	sess, err := yamux.Client(conn, yamuxConfig())
	if err != nil {
		conn.Close()
		return
	}
	slog.Info("codespace agent connected", "codespace", r.Header.Get("X-Ocgw-Codespace"), "remote", r.RemoteAddr)
	h.swap(sess)
	<-sess.CloseChan()
	slog.Info("codespace agent disconnected", "codespace", r.Header.Get("X-Ocgw-Codespace"))
	h.mu.Lock()
	h.lostAt = time.Now()
	if h.sess == sess {
		h.sess = nil
		close(h.changed)
		h.changed = make(chan struct{})
	}
	h.mu.Unlock()
}
