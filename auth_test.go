package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// Token issued by a real `opencode serve` (v2.4.1) with password "testpw123".
const realToken = "1799018193.s6IhoUs4ClzRzwNFb2VXyr_EybaEKFxw36CI-4J7ncY"

func TestTokenCompatibleWithOpencode(t *testing.T) {
	if got := signExpiry("testpw123", "1799018193"); got != "s6IhoUs4ClzRzwNFb2VXyr_EybaEKFxw36CI-4J7ncY" {
		t.Fatalf("signature mismatch: %s", got)
	}
	at := time.Unix(1799018193-10, 0)
	if !validToken("testpw123", realToken, at) {
		t.Fatal("real token rejected")
	}
	if validToken("other", realToken, at) {
		t.Fatal("token accepted with wrong password")
	}
	if validToken("testpw123", realToken, time.Unix(1799018193, 0)) {
		t.Fatal("expired token accepted")
	}
	if !validToken("pw", mintToken("pw", time.Now()), time.Now()) {
		t.Fatal("minted token rejected")
	}
}

func TestAuthorized(t *testing.T) {
	tok := mintToken("pw", time.Now())
	cases := []struct {
		name string
		set  func(r *httptestReq)
		want bool
	}{
		{"none", func(r *httptestReq) {}, false},
		{"basic password", func(r *httptestReq) { r.SetBasicAuth("opencode", "pw") }, true},
		{"basic token", func(r *httptestReq) { r.SetBasicAuth("opencode", tok) }, true},
		{"basic wrong user", func(r *httptestReq) { r.SetBasicAuth("root", "pw") }, false},
		{"basic wrong", func(r *httptestReq) { r.SetBasicAuth("opencode", "nope") }, false},
		{"cookie", func(r *httptestReq) { r.Header.Set("Cookie", "opencode_session="+tok) }, true},
		{"cookie port", func(r *httptestReq) { r.Header.Set("Cookie", "opencode_session_4096="+tok) }, true},
		{"cookie bad", func(r *httptestReq) { r.Header.Set("Cookie", "opencode_session=123.abc") }, false},
		{"cookie password", func(r *httptestReq) { r.Header.Set("Cookie", "opencode_session=pw") }, false},
	}
	for _, c := range cases {
		r := httptest.NewRequest("GET", "/api/session", nil)
		c.set(&httptestReq{r})
		if got := authorized(r, "pw"); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

func TestPairCodesSingleUse(t *testing.T) {
	p := newPairCodes()
	c := p.issue()
	if !p.redeem(c) || p.redeem(c) || p.redeem("bogus") {
		t.Fatal("pair codes must be single use")
	}
}

type httptestReq struct{ *http.Request }
