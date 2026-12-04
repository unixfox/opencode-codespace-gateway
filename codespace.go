package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

const githubAPIVersion = "2026-03-10"

type ghClient struct {
	token string
	base  string
	http  *http.Client
}

type codespace struct {
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
	State       string `json:"state"`
	Repository  struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
}

type ghError struct {
	Status int
	Body   string
}

func (e *ghError) Error() string { return fmt.Sprintf("github api: %d: %s", e.Status, e.Body) }

func (g *ghClient) do(ctx context.Context, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, g.base+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+g.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", githubAPIVersion)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := g.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return &ghError{Status: resp.StatusCode, Body: string(b)}
	}
	if out != nil && len(b) > 0 {
		return json.Unmarshal(b, out)
	}
	return nil
}

func (g *ghClient) repoID(ctx context.Context, repo string) (int64, error) {
	var r struct {
		ID int64 `json:"id"`
	}
	err := g.do(ctx, "GET", "/repos/"+repo, nil, &r)
	return r.ID, err
}

func (g *ghClient) listCodespaces(ctx context.Context, repoID int64) ([]codespace, error) {
	var r struct {
		Codespaces []codespace `json:"codespaces"`
	}
	q := url.Values{"repository_id": {fmt.Sprint(repoID)}, "per_page": {"100"}}
	err := g.do(ctx, "GET", "/user/codespaces?"+q.Encode(), nil, &r)
	return r.Codespaces, err
}

func (g *ghClient) get(ctx context.Context, name string) (codespace, error) {
	var c codespace
	err := g.do(ctx, "GET", "/user/codespaces/"+url.PathEscape(name), nil, &c)
	return c, err
}

type createOpts struct {
	Ref                    string `json:"ref,omitempty"`
	Machine                string `json:"machine,omitempty"`
	DisplayName            string `json:"display_name,omitempty"`
	Geo                    string `json:"geo,omitempty"`
	IdleTimeoutMinutes     int    `json:"idle_timeout_minutes,omitempty"`
	RetentionPeriodMinutes int    `json:"retention_period_minutes,omitempty"`
}

func (g *ghClient) create(ctx context.Context, repo string, o createOpts) (codespace, error) {
	var c codespace
	err := g.do(ctx, "POST", "/repos/"+repo+"/codespaces", o, &c)
	return c, err
}

func (g *ghClient) start(ctx context.Context, name string) error {
	return g.do(ctx, "POST", "/user/codespaces/"+url.PathEscape(name)+"/start", nil, nil)
}

func (g *ghClient) stop(ctx context.Context, name string) error {
	return g.do(ctx, "POST", "/user/codespaces/"+url.PathEscape(name)+"/stop", nil, nil)
}

// codespaceConfig describes which codespace the gateway manages.
type codespaceConfig struct {
	Repo        string // owner/name
	Ref         string
	Machine     string
	DisplayName string
	Geo         string // EuropeWest, UsEast, UsWest, SoutheastAsia
}

// find returns the managed codespace (matched by display name), if any.
func (g *ghClient) find(ctx context.Context, cfg codespaceConfig) (codespace, bool, error) {
	id, err := g.repoID(ctx, cfg.Repo)
	if err != nil {
		return codespace{}, false, err
	}
	list, err := g.listCodespaces(ctx, id)
	if err != nil {
		return codespace{}, false, err
	}
	for _, c := range list {
		if c.DisplayName == cfg.DisplayName {
			return c, true, nil
		}
	}
	return codespace{}, false, nil
}

// findOrCreate returns the managed codespace, creating it if none exists.
func (g *ghClient) findOrCreate(ctx context.Context, cfg codespaceConfig) (codespace, error) {
	if c, ok, err := g.find(ctx, cfg); err != nil || ok {
		return c, err
	}
	return g.create(ctx, cfg.Repo, createOpts{
		Ref:         cfg.Ref,
		Machine:     cfg.Machine,
		DisplayName: cfg.DisplayName,
		Geo:         cfg.Geo,
		// The gateway does the idle stopping (GitHub's idle detector ignores
		// opencode work done through the tunnel), so make GitHub's as lax as
		// possible and keep stopped codespaces for the max retention.
		IdleTimeoutMinutes:     240,
		RetentionPeriodMinutes: 43200,
	})
}
