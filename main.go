// ocgw: wake-on-demand gateway that exposes an opencode server running in a
// GitHub Codespace.
//
//	ocgw gateway   runs in the cluster, behind https://opencode-codespace.example
//	ocgw agent     runs in the codespace, dials the gateway and serves opencode
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func mustEnv(k string) string {
	v := os.Getenv(k)
	if v == "" {
		fmt.Fprintf(os.Stderr, "missing required env %s\n", k)
		os.Exit(2)
	}
	return v
}

func envDuration(k string, def time.Duration) time.Duration {
	if v := os.Getenv(k); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			fmt.Fprintf(os.Stderr, "bad %s: %v\n", k, err)
			os.Exit(2)
		}
		return d
	}
	return def
}

const usage = `usage:
  ocgw gateway        (env: OPENCODE_SERVER_PASSWORD, GITHUB_TOKEN, CODESPACE_REPO, PUBLIC_URL,
                       [LISTEN=:8080] [CODESPACE_MACHINE=basicLinux32gb] [CODESPACE_DISPLAY_NAME=opencode]
                       [CODESPACE_REF] [CODESPACE_GEO=EuropeWest] [IDLE_TIMEOUT=15m] [OPENCODE_VERSION] [WAKE_TIMEOUT=5m] [AGENT_DIR=/opt/ocgw/agents])
  ocgw agent [-- cmd args...]
                      (env: OPENCODE_SERVER_PASSWORD, OCGW_URL, [OCGW_TARGET=127.0.0.1:4096])
  ocgw version
`

var version = "dev"

func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	switch os.Args[1] {
	case "gateway":
		runGateway()
	case "agent":
		var execArgs []string
		for i, a := range os.Args[2:] {
			if a == "--" {
				execArgs = os.Args[2+i+1:]
				break
			}
		}
		u := strings.TrimRight(mustEnv("OCGW_URL"), "/")
		u = strings.Replace(strings.Replace(u, "https://", "wss://", 1), "http://", "ws://", 1)
		if !strings.HasSuffix(u, tunnelPath) {
			u += tunnelPath
		}
		runAgent(agentConfig{
			GatewayURL: u,
			Target:     env("OCGW_TARGET", "127.0.0.1:4096"),
			Password:   mustEnv("OPENCODE_SERVER_PASSWORD"),
			Exec:       execArgs,
		})
	case "version":
		fmt.Println(version)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
}

func runGateway() {
	password := mustEnv("OPENCODE_SERVER_PASSWORD")
	pub, err := url.Parse(mustEnv("PUBLIC_URL"))
	if err != nil || pub.Host == "" {
		fmt.Fprintln(os.Stderr, "bad PUBLIC_URL")
		os.Exit(2)
	}
	gh := &ghClient{token: mustEnv("GITHUB_TOKEN"), base: env("GITHUB_API_URL", "https://api.github.com"),
		http: &http.Client{Timeout: 30 * time.Second}}
	cfg := codespaceConfig{
		Repo:        mustEnv("CODESPACE_REPO"),
		Ref:         os.Getenv("CODESPACE_REF"),
		Machine:     env("CODESPACE_MACHINE", "basicLinux32gb"),
		DisplayName: env("CODESPACE_DISPLAY_NAME", "opencode"),
		Geo:         env("CODESPACE_GEO", "EuropeWest"),
	}
	h := newHub(tunnelKey(password))
	m := newManager(gh, cfg, h, password, envDuration("IDLE_TIMEOUT", 15*time.Minute))
	g := newGateway(password, pub, env("AGENT_DIR", "/opt/ocgw/agents"), h, m, envDuration("WAKE_TIMEOUT", 5*time.Minute))
	g.version = env("OPENCODE_VERSION", "unknown")

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	go m.idleLoop(ctx)

	srv := &http.Server{Addr: env("LISTEN", ":8080"), Handler: logRequests(g), ReadHeaderTimeout: 15 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, c := context.WithTimeout(context.Background(), 10*time.Second)
		defer c()
		srv.Shutdown(sctx)
	}()
	slog.Info("gateway listening", "addr", srv.Addr, "public_url", pub.String(), "repo", cfg.Repo, "version", version)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		slog.Error("listen", "err", err)
		os.Exit(1)
	}
}

type statusWriter struct {
	http.ResponseWriter
	code int
}

func (s *statusWriter) WriteHeader(c int) { s.code = c; s.ResponseWriter.WriteHeader(c) }
func (s *statusWriter) Unwrap() http.ResponseWriter { return s.ResponseWriter }
func (s *statusWriter) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func logRequests(next http.Handler) http.Handler {
	debug := os.Getenv("LOG_REQUESTS") != ""
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}
		sw := &statusWriter{ResponseWriter: w, code: 200}
		start := time.Now()
		next.ServeHTTP(sw, r)
		if debug || sw.code >= 400 && sw.code != 401 {
			slog.Info("request", "method", r.Method, "path", r.URL.Path, "status", sw.code, "dur", time.Since(start).Round(time.Millisecond), "remote", clientIP(r))
		}
	})
}
