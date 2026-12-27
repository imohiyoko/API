package runtime_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/imohiyoko/API/adapters/memory"
	"github.com/imohiyoko/API/define"
	"github.com/imohiyoko/API/port"
	"github.com/imohiyoko/API/runtime"
	"github.com/imohiyoko/imohiyoko-go/audit"
	"github.com/imohiyoko/imohiyoko-go/usage"
)

type rollupSink struct {
	mu sync.Mutex
	rs []usage.Rollup
}

func (s *rollupSink) WriteRollups(_ context.Context, rs []usage.Rollup) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rs = append(s.rs, rs...)
	return nil
}

// トークンを確かめた呼び出しを、主体・操作・連携先・UA の種類・接続元の範囲ごとに数える。利用者の誤りは失敗、サービスの失敗・
// 匿名の呼び出し・プロセス内の呼び出し・WithoutUsage は数えない。
func TestUsage(t *testing.T) {
	sink := &rollupSink{}
	now := time.Date(2026, 12, 27, 10, 30, 0, 0, time.UTC) // 呼び出しが時間の枠をまたがないように
	c, err := usage.New("suite", sink, usage.Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	get := define.Query[dealGet, deal]("deals.get", define.Authz("deals:read", define.Resource("deal", "id")), define.Expose("internal", define.REST)).
		Handle(func(_ context.Context, in dealGet) (deal, error) {
			switch in.ID {
			case "missing":
				return deal{}, define.Errorf(define.CodeNotFound, "no such deal")
			case "down":
				return deal{}, define.Errorf(define.CodeUnavailable, "db down")
			}
			return deal(in), nil
		})
	ping := define.Query[struct{}, deal]("ping", define.Anonymous(), define.Expose("internal", define.REST)).
		Handle(func(context.Context, struct{}) (deal, error) { return deal{ID: "pong"}, nil })
	reg := define.NewRegistry(define.WithName("sales")).Add(get, ping)
	authn := memory.NewAuthenticator().
		Add("alice", port.Principal{Type: port.PrincipalUser, ID: "usr_1", OrgID: "org_1", ClientID: "cli_web"}).
		Add("bob", port.Principal{Type: port.PrincipalUser, ID: "usr_2", OrgID: "org_1"})
	authz := memory.NewAuthorizer().Allow(memory.Grant{PrincipalID: "usr_1", Action: "deals:read"})
	srv, err := runtime.Build(reg, runtime.Config{Authenticator: authn, Authorizer: authz, Usage: c, Logger: slog.New(slog.DiscardHandler),
		Audiences: map[string]runtime.AudienceConfig{"internal": {Principals: []string{port.PrincipalUser}}}})
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler("internal")
	call := func(ctx context.Context, path, token string) int {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
		req.RemoteAddr = "203.0.113.7:4000"
		req.Header.Set("User-Agent", "curl/8.0")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Code
	}
	ctx := context.Background()
	for _, c := range []struct {
		path, token string
		want        int
	}{
		{"/deals/d1", "alice", 200},
		{"/deals/d2", "alice", 200},
		{"/deals/missing", "alice", 404}, // 利用者の誤り
		{"/deals/down", "alice", 503},    // サービスの失敗は数えない
		{"/deals/d1", "bob", 403},        // 権限の無い操作を試した
		{"/deals/d1", "nope", 401},       // 確かめられないトークンは数えない
		{"/ping", "", 200},               // 匿名は数えない
	} {
		if got := call(ctx, c.path, c.token); got != c.want {
			t.Fatalf("%s %s = %d, want %d", c.token, c.path, got, c.want)
		}
	}
	call(runtime.WithoutUsage(ctx), "/deals/d1", "alice") // サービスからサービスへ渡した呼び出し
	if _, err := srv.Invoke(ctx, "internal", "deals.get", "alice", dealGet{ID: "d1"}); err != nil {
		t.Fatal(err)
	}
	if _, e := srv.Serve(ctx, "internal", "deals.get", runtime.Request{Token: "alice", HasToken: true, Client: "198.51.100.1",
		UserAgent: "Mozilla/5.0 (Windows NT 10.0) Chrome/130.0", Fields: map[string]json.RawMessage{}}); e == nil {
		// id が無いので誤り（失敗として数える）
		t.Fatal("want an error without id")
	}
	if err := c.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	type key struct {
		actor, client, op, ua string
		ok, fail              uint64
	}
	got := map[key]bool{}
	nets := map[string]string{} // UA の種類 → 接続元の範囲（usr_1）
	for _, r := range sink.rs {
		got[key{r.Actor.ID, r.ClientID, r.Operation, r.UAClass, r.Success, r.Failure}] = true
		if r.Actor.ID == "usr_1" {
			nets[r.UAClass] = r.Network.ID
		}
		if r.OrgID != "org_1" || r.Service != "suite" {
			t.Errorf("rollup %+v", r)
		}
	}
	op := runtime.UsageOperation("sales", "deals.get")
	curl, browser := usage.UAClass("curl/8.0"), usage.UAClass("Mozilla/5.0 (Windows NT 10.0) Chrome/130.0")
	if curl == browser {
		t.Fatalf("UA classes must differ: %q", curl)
	}
	for _, w := range []key{
		{"usr_1", "cli_web", op, curl, 2, 1},    // curl から
		{"usr_1", "cli_web", op, browser, 0, 1}, // ブラウザから（別の UA・接続元）
		{"usr_2", "", op, curl, 0, 1},
	} {
		if !got[w] {
			t.Errorf("missing %+v in %+v", w, got)
		}
	}
	if nets[curl] == "" || nets[browser] == "" || nets[curl] == nets[browser] {
		t.Errorf("networks must follow the client address: %+v", nets)
	}
	if len(sink.rs) != 3 {
		t.Errorf("rollups = %+v", sink.rs)
	}
}

func TestUsageOperation(t *testing.T) {
	if got := runtime.UsageOperation("crm", "deals.list"); got != "crm/deals.list" {
		t.Fatal(got)
	}
	// usage が切り詰める長さを超える名前は、Usage を渡すと Build が拒む
	long := define.Query[struct{}, deal]("deals."+strings.Repeat("x", 200), define.Anonymous(), define.Expose("internal", define.REST)).
		Handle(func(context.Context, struct{}) (deal, error) { return deal{}, nil })
	c, _ := usage.New("suite", &rollupSink{}, usage.Options{})
	cfg := runtime.Config{Authenticator: memory.NewAuthenticator(), Authorizer: memory.NewAuthorizer(), Usage: c}
	if _, err := runtime.Build(define.NewRegistry(define.WithName("sales")).Add(long), cfg); err == nil {
		t.Fatal("want an error for a long operation name")
	}
	cfg.Usage = nil
	if _, err := runtime.Build(define.NewRegistry(define.WithName("sales")).Add(long), cfg); err != nil {
		t.Fatalf("without Usage: %v", err)
	}
}

// 操作ログを出せずに internal にした呼び出し（AuditRequired）は数えない。
func TestUsageSkipsAuditFailure(t *testing.T) {
	sink := &rollupSink{}
	c, _ := usage.New("suite", sink, usage.Options{})
	rec, err := audit.New("sales", brokenSink{})
	if err != nil {
		t.Fatal(err)
	}
	get := define.Query[dealGet, deal]("deals.get", define.Audit(), define.Authz("deals:read", define.Resource("deal", "id")), define.Expose("internal", define.REST)).
		Handle(func(_ context.Context, in dealGet) (deal, error) { return deal(in), nil })
	srv, err := runtime.Build(define.NewRegistry(define.WithName("sales")).Add(get), runtime.Config{
		Authenticator: memory.NewAuthenticator().Add("alice", port.Principal{Type: port.PrincipalUser, ID: "usr_1", OrgID: "org_1"}),
		Authorizer:    memory.NewAuthorizer().Allow(memory.Grant{PrincipalID: "usr_1", Action: "deals:read"}),
		Audit:         rec, AuditRequired: true, Usage: c, Logger: slog.New(slog.DiscardHandler),
		Audiences: map[string]runtime.AudienceConfig{"internal": {Principals: []string{port.PrincipalUser}}}})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/deals/d1", nil)
	req.Header.Set("Authorization", "Bearer alice")
	w := httptest.NewRecorder()
	srv.Handler("internal").ServeHTTP(w, req)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status %d", w.Code)
	}
	if err := c.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(sink.rs) != 0 {
		t.Fatalf("counted: %+v", sink.rs)
	}
}
