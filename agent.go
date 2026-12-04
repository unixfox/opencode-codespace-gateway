package main

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

	"github.com/coder/websocket"
	"github.com/hashicorp/yamux"
)

type agentConfig struct {
	GatewayURL string   // wss://host/_ocgw/tunnel
	Target     string   // local opencode server, e.g. 127.0.0.1:4096
	Password   string   // OPENCODE_SERVER_PASSWORD
	Exec       []string // optional command to supervise (opencode serve ...)
}

func runAgent(cfg agentConfig) error {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if len(cfg.Exec) > 0 {
		go supervise(ctx, cfg.Exec)
	}
	backoff := time.Second
	for ctx.Err() == nil {
		start := time.Now()
		err := agentSession(ctx, cfg)
		if ctx.Err() != nil {
			break
		}
		if time.Since(start) > time.Minute {
			backoff = time.Second
		}
		slog.Warn("tunnel down, reconnecting", "err", err, "in", backoff)
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
		}
		backoff = min(backoff*2, 30*time.Second)
	}
	return nil
}

func agentSession(ctx context.Context, cfg agentConfig) error {
	h := http.Header{}
	h.Set("Authorization", "Bearer "+tunnelKey(cfg.Password))
	h.Set("X-Ocgw-Codespace", os.Getenv("CODESPACE_NAME"))
	dctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	c, _, err := websocket.Dial(dctx, cfg.GatewayURL, &websocket.DialOptions{HTTPHeader: h, CompressionMode: websocket.CompressionDisabled})
	cancel()
	if err != nil {
		return err
	}
	c.SetReadLimit(-1)
	conn := websocket.NetConn(context.Background(), c, websocket.MessageBinary)
	sess, err := yamux.Server(conn, yamuxConfig())
	if err != nil {
		conn.Close()
		return err
	}
	defer sess.Close()
	slog.Info("tunnel connected", "gateway", cfg.GatewayURL)
	go func() { <-ctx.Done(); sess.Close() }()
	for {
		st, err := sess.Accept()
		if err != nil {
			return err
		}
		go pipeTo(st, cfg.Target)
	}
}

func pipeTo(st net.Conn, target string) {
	defer st.Close()
	up, err := net.DialTimeout("tcp", target, 10*time.Second)
	if err != nil {
		slog.Warn("dial opencode", "err", err)
		return
	}
	defer up.Close()
	// Tear down both sides as soon as either ends: opencode closes idle
	// keep-alive connections, and the gateway must see that (as a closed
	// stream) or it would reuse a dead connection.
	done := make(chan struct{}, 2)
	go func() { io.Copy(up, st); done <- struct{}{} }()
	go func() { io.Copy(st, up); done <- struct{}{} }()
	<-done
	st.Close()
	up.Close()
	<-done
}

// supervise keeps a child process (opencode serve) running.
func supervise(ctx context.Context, argv []string) {
	for ctx.Err() == nil {
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
		cmd.WaitDelay = 10 * time.Second
		start := time.Now()
		err := cmd.Run()
		if ctx.Err() != nil {
			return
		}
		slog.Warn("child exited, restarting", "cmd", argv[0], "err", err)
		if time.Since(start) < 10*time.Second {
			select {
			case <-time.After(5 * time.Second):
			case <-ctx.Done():
			}
		}
	}
}
