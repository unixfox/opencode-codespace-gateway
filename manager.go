package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

// manager decides when the codespace runs: wake on demand, stop when idle.
type manager struct {
	gh       *ghClient
	cfg      codespaceConfig
	hub      *hub
	password string
	idle     time.Duration
	client   *http.Client // talks to opencode through the tunnel

	mu           sync.Mutex
	name         string
	state        string
	waking       bool
	wakeErr      error
	stopIssued   bool
	lastActivity time.Time
	active       int
	lastGHCheck  time.Time
	busyFails    int
}

func newManager(gh *ghClient, cfg codespaceConfig, h *hub, password string, idle time.Duration) *manager {
	m := &manager{gh: gh, cfg: cfg, hub: h, password: password, idle: idle, lastActivity: time.Now()}
	m.client = &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DialContext: h.dial}}
	h.onSwap = func() {
		m.mu.Lock()
		m.stopIssued = false
		m.lastActivity = time.Now()
		m.mu.Unlock()
		m.client.CloseIdleConnections()
	}
	return m
}

// ready means requests can be proxied right now.
func (m *manager) ready() bool {
	m.mu.Lock()
	stopping := m.stopIssued
	m.mu.Unlock()
	return !stopping && m.hub.connected()
}

// begin marks an in-flight user request; the codespace is never stopped while
// one is open (this includes open terminal websockets).
func (m *manager) begin() func() {
	m.mu.Lock()
	m.active++
	m.lastActivity = time.Now()
	m.mu.Unlock()
	return func() {
		m.mu.Lock()
		m.active--
		m.lastActivity = time.Now()
		m.mu.Unlock()
	}
}

type status struct {
	Codespace    string    `json:"codespace"`
	State        string    `json:"state"`
	Connected    bool      `json:"connected"`
	Ready        bool      `json:"ready"`
	Waking       bool      `json:"waking"`
	WakeError    string    `json:"wake_error,omitempty"`
	Active       int       `json:"active_requests"`
	LastActivity time.Time `json:"last_activity"`
	IdleStopAt   time.Time `json:"idle_stop_at"`
}

func (m *manager) status() status {
	ready := m.ready()
	m.mu.Lock()
	defer m.mu.Unlock()
	s := status{Codespace: m.name, State: m.state, Connected: m.hub.connected(), Ready: ready, Waking: m.waking,
		Active: m.active, LastActivity: m.lastActivity, IdleStopAt: m.lastActivity.Add(m.idle)}
	if m.wakeErr != nil {
		s.WakeError = m.wakeErr.Error()
	}
	return s
}

// wake starts the codespace in the background if needed.
func (m *manager) wake() {
	if m.ready() {
		return
	}
	m.mu.Lock()
	if m.waking {
		m.mu.Unlock()
		return
	}
	m.waking = true
	m.wakeErr = nil
	m.mu.Unlock()
	go func() {
		err := m.doWake()
		m.mu.Lock()
		m.waking = false
		m.wakeErr = err
		m.mu.Unlock()
		if err != nil {
			slog.Error("wake failed", "err", err)
		}
	}()
}

func (m *manager) setState(name, state string) {
	m.mu.Lock()
	if name != "" {
		m.name = name
	}
	if state != m.state {
		slog.Info("codespace state", "name", m.name, "state", state)
	}
	m.state = state
	m.lastGHCheck = time.Now()
	m.mu.Unlock()
}

func (m *manager) doWake() error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	slog.Info("waking codespace")
	c, err := m.gh.findOrCreate(ctx, m.cfg)
	if err != nil {
		return err
	}
	m.setState(c.Name, c.State)
	startSent := time.Time{}
	for {
		if m.ready() {
			slog.Info("codespace ready", "name", c.Name)
			return nil
		}
		switch c.State {
		case "Shutdown", "Failed":
			if time.Since(startSent) > time.Minute {
				slog.Info("starting codespace", "name", c.Name)
				var ge *ghError
				if err := m.gh.start(ctx, c.Name); err != nil && !(errors.As(err, &ge) && ge.Status == http.StatusConflict) {
					return err
				}
				startSent = time.Now()
			}
		}
		select {
		case <-ctx.Done():
			return errors.New("timed out waiting for the codespace agent to connect")
		case <-time.After(3 * time.Second):
		}
		if !m.ready() {
			nc, err := m.gh.get(ctx, c.Name)
			if err != nil {
				var ge *ghError
				if errors.As(err, &ge) && ge.Status == http.StatusNotFound {
					return errors.New("codespace disappeared")
				}
				slog.Warn("get codespace", "err", err)
				continue
			}
			c = nc
			m.setState(c.Name, c.State)
		}
	}
}

func (m *manager) waitReady(ctx context.Context) error {
	for !m.ready() {
		m.mu.Lock()
		waking, werr := m.waking, m.wakeErr
		m.mu.Unlock()
		if !waking && werr != nil {
			return werr
		}
		if !waking {
			m.wake()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return nil
}

// busy asks opencode whether any session is currently running.
func (m *manager) busy() (bool, error) {
	req, _ := http.NewRequest("GET", "http://codespace/api/session/active", nil)
	req.SetBasicAuth(opencodeUser, m.password)
	resp, err := m.client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	var r struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return false, err
	}
	return len(r.Data) > 0, nil
}

func (m *manager) idleLoop(ctx context.Context) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		m.idleTick(ctx)
	}
}

func (m *manager) idleTick(ctx context.Context) {
	connected := m.hub.connected()
	if connected {
		b, err := m.busy()
		m.mu.Lock()
		if err != nil {
			// Don't stop on a failed check (it may be busy and slow); give up
			// on it after a few consecutive failures so a wedged opencode
			// can't keep the codespace up forever.
			m.busyFails++
			slog.Warn("busy check failed", "err", err, "consecutive", m.busyFails)
			if m.busyFails < 3 {
				m.mu.Unlock()
				return
			}
		} else {
			m.busyFails = 0
			if b {
				m.lastActivity = time.Now()
			}
		}
		m.mu.Unlock()
	}
	m.mu.Lock()
	if m.active > 0 {
		m.lastActivity = time.Now()
	}
	idleFor := time.Since(m.lastActivity)
	name, waking, stopIssued, lastCheck := m.name, m.waking, m.stopIssued, m.lastGHCheck
	m.mu.Unlock()
	if waking || stopIssued || idleFor < m.idle {
		return
	}
	if !connected {
		// Agent not connected: the codespace may still be running (agent broken,
		// gateway restarted, ...). Check GitHub now and then so it can't leak.
		if time.Since(lastCheck) < 5*time.Minute {
			return
		}
		if name == "" {
			c, ok, err := m.gh.find(ctx, m.cfg)
			if err != nil || !ok {
				m.setState("", "")
				return
			}
			name = c.Name
		}
		c, err := m.gh.get(ctx, name)
		if err != nil {
			slog.Warn("get codespace", "err", err)
			return
		}
		m.setState(c.Name, c.State)
		if c.State != "Available" && c.State != "Starting" {
			return
		}
	}
	slog.Info("stopping idle codespace", "name", name, "idle_for", idleFor.Round(time.Second))
	if err := m.gh.stop(ctx, name); err != nil {
		slog.Error("stop codespace", "err", err)
		return
	}
	m.mu.Lock()
	m.stopIssued = connected
	m.mu.Unlock()
	m.setState(name, "ShuttingDown")
}
