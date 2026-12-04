package main

import (
	"html/template"
	"net/http"
)

const pageCSS = `
:root{color-scheme:light dark;--bg:#fafafa;--fg:#111;--muted:#666;--card:#fff;--border:#ddd;--accent:#111}
@media (prefers-color-scheme:dark){:root{--bg:#0b0b0b;--fg:#eee;--muted:#999;--card:#161616;--border:#2a2a2a;--accent:#eee}}
*{box-sizing:border-box}body{margin:0;min-height:100vh;display:grid;place-items:center;background:var(--bg);color:var(--fg);
font:15px/1.5 ui-monospace,SFMono-Regular,Menlo,Consolas,monospace;padding:16px}
.card{width:100%;max-width:380px;background:var(--card);border:1px solid var(--border);border-radius:10px;padding:28px}
h1{font-size:16px;margin:0 0 4px}p{color:var(--muted);margin:0 0 20px;font-size:13px}
input{width:100%;padding:10px 12px;border:1px solid var(--border);border-radius:6px;background:transparent;color:var(--fg);font:inherit}
button{margin-top:12px;width:100%;padding:10px;border:0;border-radius:6px;background:var(--accent);color:var(--bg);font:inherit;cursor:pointer}
.err{color:#d33;font-size:13px;margin-top:10px}.dot{display:inline-block;width:8px;height:8px;border-radius:50%;background:#e9a23b;margin-right:8px;animation:p 1s infinite alternate}
@keyframes p{to{opacity:.3}}code{font-size:12px}`

var loginTmpl = template.Must(template.New("login").Parse(`<!doctype html><html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1"><title>opencode codespace</title><style>` + pageCSS + `</style></head>
<body><form class="card" method="post" action="/_ocgw/login">
<h1>opencode codespace</h1><p>Enter the server password. The codespace starts on demand.</p>
<input type="hidden" name="next" value="{{.Next}}">
<input type="password" name="password" placeholder="password" autofocus autocomplete="current-password">
<button type="submit">Connect</button>{{if .Err}}<div class="err">{{.Err}}</div>{{end}}
</form></body></html>`))

var startingTmpl = template.Must(template.New("starting").Parse(`<!doctype html><html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1"><meta http-equiv="refresh" content="3">
<title>Starting codespace…</title><style>` + pageCSS + `</style></head>
<body><div class="card"><h1><span class="dot"></span>Starting codespace…</h1>
<p>This page reloads by itself; it usually takes under a minute.</p>
<p>state: <code>{{if .State}}{{.State}}{{else}}looking up{{end}}</code>{{if .Connected}} · agent connected{{end}}</p>
{{if .WakeError}}<div class="err">{{.WakeError}}</div>{{end}}</div></body></html>`))

func renderLogin(w http.ResponseWriter, next, errMsg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	loginTmpl.Execute(w, map[string]string{"Next": next, "Err": errMsg})
}

func renderStarting(w http.ResponseWriter, s status) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Retry-After", "3")
	w.WriteHeader(http.StatusServiceUnavailable)
	startingTmpl.Execute(w, s)
}
