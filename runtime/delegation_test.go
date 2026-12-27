package runtime_test

import (
	"context"
	"strings"
	"testing"

	"github.com/imohiyoko/API/adapters/memory"
	"github.com/imohiyoko/API/define"
	"github.com/imohiyoko/API/port"
	"github.com/imohiyoko/API/runtime"
)

// internal の口でユーザーを受けるとき、サービスが代わりに呼んだものだけを通す（ADR 0010）。
func TestDelegatedUsers(t *testing.T) {
	const res = "https://things.internal"
	get := define.Query[struct{}, string]("things.get", define.Authz("things:read"), define.Expose(define.Internal, define.REST)).
		Handle(func(ctx context.Context, _ struct{}) (string, error) {
			p, _ := define.PrincipalFrom(ctx)
			return p.ID + " via " + p.Actor.String(), nil
		})
	user := port.Principal{Type: port.PrincipalUser, ID: "usr_1", Audiences: []string{res}}
	with := func(edit func(*port.Principal)) port.Principal { p := user; edit(&p); return p }
	authn := memory.NewAuthenticator().
		Add("service", port.Principal{Type: port.PrincipalServiceAccount, ID: "sva_1", Audiences: []string{res}}).
		Add("direct", user).
		Add("delegated", with(func(p *port.Principal) { p.Actor = &port.Actor{ID: "cli_web"} })).
		Add("other-api", with(func(p *port.Principal) {
			p.Actor, p.Audiences = &port.Actor{ID: "cli_web"}, []string{"https://other.internal"}
		})).
		Add("impersonated", with(func(p *port.Principal) { p.Actor, p.Impersonation = &port.Actor{ID: "usr_op"}, true }))
	authz := memory.NewAuthorizer().
		Allow(memory.Grant{PrincipalID: "sva_1", Action: "things:read"}).
		Allow(memory.Grant{PrincipalID: "usr_1", Action: "things:read"})
	build := func(ac runtime.AudienceConfig) (*runtime.Server, error) {
		return runtime.Build(define.NewRegistry().Add(get), runtime.Config{Authenticator: authn, Authorizer: authz,
			Audiences: map[string]runtime.AudienceConfig{define.Internal: ac}})
	}
	// Principals を書かなくても、既定の主体（サービスアカウント）は受けたままにする。
	srv, err := build(runtime.AudienceConfig{Resource: res, DelegatedUsers: true, Disclosure: runtime.DiscloseDetail})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		token  string
		status int
		body   string
	}{
		{"service", 200, "sva_1 via "},
		{"delegated", 200, "usr_1 via cli_web"},
		{"direct", 403, "delegation_required"},
		{"impersonated", 403, "delegation_required"},
		{"other-api", 401, "wrong_audience"},
	} {
		r := call(t, srv.Handler(define.Internal), "GET", "/things", c.token, "")
		if r.status != c.status || !strings.Contains(r.raw, c.body) {
			t.Errorf("%s: %d %s, want %d %s", c.token, r.status, r.raw, c.status, c.body)
		}
	}
	// 既定の internal の口は、サービスが代わりに呼んだユーザーも受けない。
	srv, err = build(withResource(define.Internal, res))
	if err != nil {
		t.Fatal(err)
	}
	if r := call(t, srv.Handler(define.Internal), "GET", "/things", "delegated", ""); r.status != 403 {
		t.Errorf("default: %d %s", r.status, r.raw)
	}
	// Resource が無ければ、ほかの API に向けて替えたトークンと見分けられないので組み立てない。
	if _, err := build(runtime.AudienceConfig{DelegatedUsers: true}); err == nil {
		t.Error("without Resource: want an error")
	}
}
