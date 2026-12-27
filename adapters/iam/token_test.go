package iam_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/imohiyoko/API/adapters/iam"
	"github.com/imohiyoko/API/port"
	"github.com/imohiyoko/auditlog"
)

// tokenServer は client credentials の口を真似る。発行した順に t1, t2, … を返す。handle が偽を返せば、それが応答を書いた。
func tokenServer(t *testing.T, n *atomic.Int32, handle func(w http.ResponseWriter, r *http.Request) bool) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := n.Add(1)
		if handle != nil && !handle(w, r) {
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": fmt.Sprintf("t%d", i), "token_type": "Bearer", "expires_in": 600})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func source(t *testing.T, url string, now func() time.Time) *iam.TokenSource {
	t.Helper()
	s, err := iam.NewTokenSource(iam.TokenSourceConfig{AdminURL: url, ClientID: "sva_1", ClientSecret: "s3cret", Resource: "https://crm.internal",
		Scopes: []string{"a:read", "b:read"}, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func mustToken(t *testing.T, s *iam.TokenSource, want string) {
	t.Helper()
	if got, err := s.Token(context.Background()); err != nil || got != want {
		t.Fatalf("Token = %q, %v, want %q", got, err, want)
	}
}

func TestTokenSource(t *testing.T) {
	var n atomic.Int32
	var fail atomic.Bool
	srv := tokenServer(t, &n, func(w http.ResponseWriter, r *http.Request) bool {
		id, secret, _ := r.BasicAuth()
		if r.URL.Path != "/v1/admin/token" || id != "sva_1" || secret != "s3cret" || r.PostFormValue("grant_type") != "client_credentials" ||
			r.PostFormValue("resource") != "https://crm.internal" || r.PostFormValue("scope") != "a:read b:read" {
			t.Errorf("token request: %s %s %v", r.URL, id, r.PostForm)
		}
		if fail.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return false
		}
		return true
	})
	now := time.Now()
	s := source(t, srv.URL, func() time.Time { return now })

	mustToken(t, s, "t1")
	now = now.Add(8 * time.Minute)
	mustToken(t, s, "t1") // 使い回す
	now = now.Add(70 * time.Second)
	mustToken(t, s, "t2") // 期限の1分前から取り直す

	// 取り直しに失敗しても、期限の内なら今のトークンを使う。過ぎたら誤りにする。
	fail.Store(true)
	now = now.Add(9*time.Minute + 30*time.Second)
	mustToken(t, s, "t2")
	now = now.Add(time.Minute)
	if _, err := s.Token(context.Background()); err == nil || strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("expired: %v", err)
	}
	fail.Store(false)
	last := n.Load()
	mustToken(t, s, fmt.Sprintf("t%d", last+1)) // 失敗は持たない

	// 拒まれたトークンは捨てる。古いトークンの知らせでは、今のトークンを捨てない。
	s.Invalidate("t1")
	mustToken(t, s, fmt.Sprintf("t%d", last+1))
	s.Invalidate(fmt.Sprintf("t%d", last+1))
	mustToken(t, s, fmt.Sprintf("t%d", last+2))
}

// 同時の要求でも取得は1回で、待つのをやめた呼び出し元がほかの人の取得を止めない。
func TestTokenSourceSingleFlight(t *testing.T) {
	var n atomic.Int32
	release := make(chan struct{})
	started := make(chan struct{}, 100)
	srv := tokenServer(t, &n, func(http.ResponseWriter, *http.Request) bool { started <- struct{}{}; <-release; return true })
	s := source(t, srv.URL, nil)

	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() { _, err := s.Token(ctx); first <- err }()
	<-started
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if got, err := s.Token(context.Background()); err != nil || got != "t1" {
				t.Errorf("Token = %q, %v", got, err)
			}
		})
	}
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled caller: %v", err)
	}
	close(release)
	wg.Wait()
	if n.Load() != 1 {
		t.Fatalf("fetched %d times", n.Load())
	}
}

func TestTransport(t *testing.T) {
	var n atomic.Int32
	src := source(t, tokenServer(t, &n, nil).URL, nil)
	var seen string // 最後に届いた traceparent
	echo := func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Get("Traceparent")
		_, _ = fmt.Fprint(w, r.Header.Get("Authorization"))
	}
	other := httptest.NewServer(http.HandlerFunc(echo))
	defer other.Close()
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/away":
			http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
		case r.URL.Path == "/reject" && r.Header.Get("Authorization") == "Bearer t1":
			w.WriteHeader(http.StatusUnauthorized)
		default:
			echo(w, r)
		}
	}))
	defer target.Close()
	tr, err := iam.NewTransport(src, target.URL+"/base", nil)
	if err != nil {
		t.Fatal(err)
	}
	c := &http.Client{Transport: tr}
	get := func(url, auth string) string {
		t.Helper()
		req, _ := http.NewRequest("GET", url, nil)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if auth == "" && req.Header.Get("Authorization") != "" {
			t.Fatal("the caller's request was changed")
		}
		b := make([]byte, 100)
		k, _ := resp.Body.Read(b)
		return string(b[:k])
	}
	if got := get(target.URL+"/x", ""); got != "Bearer t1" {
		t.Fatalf("target: %q", got)
	}
	// trace-id のある ctx なら traceparent も付ける。自分で付けた Authorization と一緒でもよいが、ほかの宛先には付けない。
	const id = "0af7651916cd43dd8448eb211c80319c"
	for url, want := range map[string]string{target.URL: id, other.URL: ""} {
		seen = ""
		req, _ := http.NewRequestWithContext(auditlog.WithTraceID(context.Background(), id), "GET", url, nil)
		req.Header.Set("Authorization", "Bearer mine")
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if got, _ := auditlog.ParseTraceparent(seen); got != want || req.Header.Get("Traceparent") != "" {
			t.Fatalf("%s: traceparent %q, want %q", url, seen, want)
		}
	}
	// 決めた宛先のほかには付けない。
	if got := get(other.URL, ""); got != "" {
		t.Fatalf("another host got %q", got)
	}
	if got := get(target.URL+"/away", ""); got != "" {
		t.Fatalf("a redirect to another host got %q", got)
	}
	// 替えたトークンを付けた要求は、そのまま送る。
	if got := get(target.URL+"/x", "Bearer exchanged"); got != "Bearer exchanged" {
		t.Fatalf("own Authorization: %q", got)
	}
	// 401 の次の要求では取り直す。
	get(target.URL+"/reject", "")
	if got := get(target.URL+"/x", ""); got != "Bearer t2" {
		t.Fatalf("after 401: %q", got)
	}
	for _, bad := range []string{"", "crm.internal", "ftp://crm.internal"} {
		if _, err := iam.NewTransport(src, bad, nil); err == nil {
			t.Errorf("%q: want an error", bad)
		}
	}
}

func TestExchange(t *testing.T) {
	var leaked atomic.Bool
	away := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { leaked.Store(true) }))
	defer away.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, _, _ := r.BasicAuth()
		if r.URL.Path != "/oauth2/token" || id != "cli_api" || r.PostFormValue("grant_type") != "urn:ietf:params:oauth:grant-type:token-exchange" ||
			r.PostFormValue("resource") != "https://crm.internal" {
			t.Errorf("exchange request: %s %s %v", r.URL, id, r.PostForm)
		}
		switch r.PostFormValue("subject_token") {
		case "good":
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "x-" + r.PostFormValue("scope"), "token_type": "Bearer", "expires_in": 60})
		case "redirect":
			http.Redirect(w, r, away.URL, http.StatusTemporaryRedirect)
		case "gone":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_target"}`))
		}
	}))
	defer srv.Close()
	e, err := iam.NewExchanger(iam.ExchangerConfig{PublicURL: srv.URL, ClientID: "cli_api", ClientSecret: "s3cret"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if got, err := e.Exchange(ctx, "good", "https://crm.internal", "openid"); err != nil || got != "x-openid" {
		t.Fatalf("got %q %v", got, err)
	}
	if _, err := e.Exchange(ctx, "gone", "https://crm.internal"); !errors.Is(err, port.ErrUnauthenticated) {
		t.Fatalf("invalid_grant: %v", err)
	}
	// 設定の誤りは、利用者の認証の失敗と取り違えない。
	if _, err := e.Exchange(ctx, "other", "https://crm.internal"); err == nil || errors.Is(err, port.ErrUnauthenticated) {
		t.Fatalf("invalid_target: %v", err)
	}
	if _, err := e.Exchange(ctx, "redirect", "https://crm.internal"); err == nil || leaked.Load() {
		t.Fatalf("the user's token followed a redirect: %v", err)
	}
	if _, err := e.Exchange(ctx, "", "https://crm.internal"); err == nil {
		t.Fatal("no token: want an error")
	}
}

// authz:check を client credentials のトークンで呼び、拒まれたら取り直して1度だけ呼び直す。
func TestAdminTokenSource(t *testing.T) {
	var tokens, checks atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/admin/token", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": fmt.Sprintf("t%d", tokens.Add(1)), "token_type": "Bearer", "expires_in": 600})
	})
	mux.HandleFunc("POST /v1/admin/authz:check", func(w http.ResponseWriter, r *http.Request) {
		checks.Add(1)
		if r.Header.Get("Authorization") != "Bearer t2" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"allowed": true})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	for k, v := range map[string]string{"IAM_PUBLIC_URL": srv.URL, "IAM_ADMIN_URL": srv.URL, "IAM_CLIENT_ID": "rs", "IAM_CLIENT_SECRET": "x",
		"IAM_PERMISSION_CATALOG": "users-api", "IAM_ADMIN_CLIENT_ID": "sva_1", "IAM_ADMIN_CLIENT_SECRET": "s3cret", "IAM_ADMIN_TOKEN": ""} {
		t.Setenv(k, v)
	}
	cfg, _ := iam.ConfigFromEnv()
	c, err := iam.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	req := port.CheckRequest{Principal: port.Principal{Type: port.PrincipalUser, ID: "usr_1"}, Action: "users:read"}
	for range 2 {
		if d, err := c.Check(context.Background(), req); err != nil || !d.Allowed {
			t.Fatalf("Check = %+v, %v", d, err)
		}
	}
	if tokens.Load() != 2 || checks.Load() != 3 {
		t.Fatalf("tokens %d, checks %d", tokens.Load(), checks.Load())
	}
	// 固定のトークンと両方は渡せない。片方だけの認証情報も誤り。
	t.Setenv("IAM_ADMIN_TOKEN", "fixed")
	cfg, _ = iam.ConfigFromEnv()
	if _, err := iam.New(cfg); err == nil {
		t.Fatal("both: want an error")
	}
	t.Setenv("IAM_ADMIN_TOKEN", "")
	t.Setenv("IAM_ADMIN_CLIENT_SECRET", "")
	cfg, _ = iam.ConfigFromEnv()
	if _, err := iam.New(cfg); err == nil {
		t.Fatal("half: want an error")
	}
}

// サービスを経由したトークンは、主体が元の利用者のままで、行為者が分かる。行為者の無いなりすましは受けない。
func TestActor(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		out := map[string]any{"active": true, "sub": "usr_1", "principal_type": "user", "token_type": "access_token"}
		switch r.PostFormValue("token") {
		case "delegated":
			out["org_id"], out["sid"] = "org_1", "ses_1"
			out["act"] = map[string]any{"sub": "cli_b", "act": map[string]any{"sub": "cli_a"}}
		case "impersonated":
			out["impersonation"], out["impersonation_request"] = true, "imr_1"
			out["act"] = map[string]any{"sub": "usr_op", "client_id": "cli_desk"}
		case "impersonated-no-actor":
			out["impersonation"] = true
		case "empty-actor":
			out["act"] = map[string]any{}
		case "bad-actor":
			out["act"] = "cli_b"
		case "empty-previous-actor":
			out["act"] = map[string]any{"sub": "cli_b", "act": map[string]any{}}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer srv.Close()
	c := newClient(t, srv.URL, nil)
	ctx := context.Background()
	p, err := c.Authenticate(ctx, "delegated")
	if err != nil || p.ID != "usr_1" || p.OrgID != "org_1" || p.SID != "ses_1" || p.Impersonation || p.Actor.String() != "cli_b>cli_a" {
		t.Fatalf("delegated: %+v %v", p, err)
	}
	p, err = c.Authenticate(ctx, "impersonated")
	if err != nil || !p.Impersonation || p.ImpersonationRequest != "imr_1" || p.Actor.ID != "usr_op" || p.Actor.ClientID != "cli_desk" {
		t.Fatalf("impersonated: %+v %v", p, err)
	}
	if p, err := c.Authenticate(ctx, "direct"); err != nil || p.Actor != nil {
		t.Fatalf("direct: %+v %v", p, err)
	}
	for _, tok := range []string{"impersonated-no-actor", "empty-actor", "bad-actor", "empty-previous-actor"} {
		if _, err := c.Authenticate(ctx, tok); !errors.Is(err, port.ErrUnauthenticated) {
			t.Errorf("%s: %v", tok, err)
		}
	}
}
