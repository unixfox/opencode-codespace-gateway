# opencode-codespace-gateway

Run [opencode](https://opencode.ai) v2 in a GitHub Codespace that only runs when you use it.

`ocgw gateway` sits at a public URL (e.g. `https://opencode-codespace.unixfox.eu`) and looks like an
opencode server to the opencode CLI and web UI. When a request comes in with valid opencode credentials,
it starts the codespace through the GitHub Codespaces API and proxies the request to opencode inside it.
It stops the codespace once nothing is happening. Requests without valid credentials never wake anything.

```
opencode CLI / web UI ──https──▶ ingress ──▶ ocgw gateway ◀══ websocket tunnel ══ ocgw agent ──▶ opencode serve
                                              │ (k8s)            (dialed from the codespace)     (127.0.0.1:4096)
                                              └── GitHub API: start / stop codespace
```

The codespace has no inbound port. `ocgw agent` makes an outbound websocket connection to the gateway
and carries the proxied connections over it with yamux.

## How it works

- **Auth is opencode's own.** opencode v2 session tokens are stateless HMACs of the server password.
  The gateway and the codespace share `OPENCODE_SERVER_PASSWORD`, so the gateway can check tokens and
  issue new ones while the codespace is asleep. A request is "valid" if it carries
  `Basic opencode:<password|token>` or an `opencode_session` cookie.
- **Pairing works while asleep.** `POST /api/pair` and `GET /auth/connect/:code` are handled by the
  gateway, so pairing links never wake the codespace.
- **Wake.** The first valid request starts the codespace (or creates it in `CODESPACE_GEO`, Europe by
  default) and waits up to `WAKE_TIMEOUT` for the agent. Browsers get an auto-refreshing "Starting…" page.
- **Idle stop.** Every 30s the gateway asks opencode `GET /api/session/active`. The codespace is stopped
  after `IDLE_TIMEOUT` (15m) with no busy session, no in-flight request, and no open terminal.
  Idle traffic from an open tab or TUI (`/api/info` polling, the `/api/event` stream) doesn't count, and
  while asleep the gateway answers it itself.
- GitHub's own idle timeout ignores tunnel traffic, so created codespaces get the max (240 min). Note that
  if you use the codespace by hand (VS Code), the gateway will still stop it after `IDLE_TIMEOUT` without
  opencode activity.

## Use

```sh
export OPENCODE_PASSWORD=<password>   # or a session token
U=https://opencode-codespace.unixfox.eu

# TUI on a project that lives in the codespace
opencode --server $U /workspaces/<repo>
opencode --server $U -s <session-id>

# one-shot (the CLI sends its *local* cwd as the location: it must exist in the codespace)
cd /tmp && opencode run --server $U "fix the tests"

# one-time pairing link for a browser/app (doesn't wake the codespace)
echo "$U/auth/connect/$(curl -s -XPOST -u opencode:$OPENCODE_PASSWORD $U/api/pair | jq -r .code)"
```

Web: open the URL and enter the password (or use a pairing link).

`OPENCODE_PASSWORD` can also be a session token (from `/auth/connect/<code>` → `{"token": ...}`), which
expires after 30 days.

Debug: `curl -u opencode:<pw> https://…/_ocgw/status`; force a wake: `curl -XPOST -u opencode:<pw> https://…/_ocgw/wake`.

## Gateway configuration

| env | default | |
|---|---|---|
| `OPENCODE_SERVER_PASSWORD` | required | shared with the codespace (Codespaces secret) |
| `GITHUB_TOKEN` | required | fine-grained PAT on the codespace repo: Codespaces (R/W), Codespaces lifecycle admin (R/W), Metadata (R); or classic with `codespace` scope |
| `CODESPACE_REPO` | required | `owner/repo` with the devcontainer |
| `PUBLIC_URL` | required | e.g. `https://opencode-codespace.unixfox.eu` |
| `CODESPACE_GEO` | `EuropeWest` | used when creating the codespace |
| `CODESPACE_MACHINE` | `basicLinux32gb` | 2 cores / 8 GB |
| `CODESPACE_DISPLAY_NAME` | `opencode` | identifies the managed codespace |
| `CODESPACE_REF` | repo default | |
| `IDLE_TIMEOUT` | `15m` | |
| `WAKE_TIMEOUT` | `5m` | how long an API request waits for a cold start |
| `OPENCODE_VERSION` | `unknown` | version reported by `/api/info` before the real one is known |
| `LISTEN` | `:8080` | |

The ingress needs long proxy timeouts (SSE, websockets, the tunnel itself).

## Codespace side

See [unixfox/opencode-codespace](https://github.com/unixfox/opencode-codespace): `postStartCommand`
downloads the agent from `$OCGW_URL/_ocgw/agent/linux-<arch>` and runs
`ocgw agent -- opencode serve --hostname 127.0.0.1 --port 4096`.
