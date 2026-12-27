package runtime_test

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/imohiyoko/API/adapters/memory"
	"github.com/imohiyoko/API/define"
	"github.com/imohiyoko/API/port"
	"github.com/imohiyoko/API/runtime"
)

type quota struct {
	Projects int64 `api:"projects"`
	Known    bool  `api:"known"`
}

type downEntitlements struct{}

func (downEntitlements) CheckEntitlement(context.Context, port.EntitlementRequest) (port.Entitlement, error) {
	return port.Entitlement{Allowed: true}, errors.New("down")
}

func entitlementServer(t *testing.T, ent port.Entitlements) (*runtime.Server, error) {
	t.Helper()
	reg := define.NewRegistry(define.WithName("sales")).Add(
		define.Query[none, quota]("deals.export", define.Authz("deals:read"), define.Feature("export"), define.Expose(define.Public, define.REST, define.GRPC)).
			Handle(func(ctx context.Context, _ none) (quota, error) {
				n, ok := define.LimitFrom(ctx, "projects")
				return quota{Projects: n, Known: ok}, nil
			}))
	authn := memory.NewAuthenticator()
	authz := memory.NewAuthorizer()
	// 同じ人が org_a と org_b に所属する（トークンは Org ごと）。
	for token, p := range map[string]port.Principal{
		"ann-a": {ID: "ann", OrgID: "org_a"}, "ann-b": {ID: "ann", OrgID: "org_b"}, "ann-none": {ID: "ann"},
		"bob-a": {ID: "bob", OrgID: "org_a"}, "eve-a": {ID: "eve", OrgID: "org_a"}, "ann-c": {ID: "ann", OrgID: "org_c"},
	} {
		p.Type = port.PrincipalUser
		authn.Add(token, p)
	}
	authz.Allow(memory.Grant{PrincipalID: "ann", Action: "deals:read"}).Allow(memory.Grant{PrincipalID: "bob", Action: "deals:read"})
	return runtime.Build(reg, runtime.Config{Authenticator: authn, Authorizer: authz, Entitlements: ent, Logger: slog.New(slog.DiscardHandler)})
}

// issue #19：契約・シート・権限・支払いで理由が分かれ、契約で直せる理由は public の口でも見える。契約は Org ごと。
func TestEntitlements(t *testing.T) {
	ent := memory.NewEntitlements().
		Set("org_a", memory.Plan{Features: []string{"export"}, Limits: map[string]int64{"projects": 10}, Seats: []string{"ann", "eve"}}).
		Set("org_c", memory.Plan{Features: []string{"export"}, Unpaid: true})
	srv, err := entitlementServer(t, ent)
	if err != nil {
		t.Fatal(err)
	}
	g := dialGRPC(t, srv, "public")
	for _, c := range []struct {
		token, reason string
		status        int
	}{
		{"ann-a", "", 200},
		{"ann-b", "not_in_plan", 403},
		{"ann-c", "payment_required", 403},
		{"ann-none", "org_required", 403},
		{"bob-a", "no_seat", 403},
		{"eve-a", "-", 403}, // 権限が無い。public では理由を見せない
	} {
		res := call(t, srv.Handler("public"), "GET", "/deals/export", c.token, "")
		got := g.call(t, "Deals", "Export", c.token, `{}`)
		if res.status != c.status {
			t.Errorf("%s: %d %s", c.token, res.status, res.raw)
		}
		switch c.reason {
		case "":
			if !strings.Contains(res.raw, `"projects":10`) || !strings.Contains(res.raw, `"known":true`) {
				t.Errorf("%s: limits: %s", c.token, res.raw)
			}
		case "-":
			if strings.Contains(res.raw, "reasons") || len(got.Reasons) != 0 {
				t.Errorf("%s: %s %+v", c.token, res.raw, got)
			}
		default:
			if !strings.Contains(res.raw, `"reasons":["`+c.reason+`"]`) || len(got.Reasons) != 1 || got.Reasons[0] != c.reason {
				t.Errorf("%s: want %s: %s %+v", c.token, c.reason, res.raw, got)
			}
		}
	}
}

func TestEntitlementsDownAndMissing(t *testing.T) {
	srv, err := entitlementServer(t, downEntitlements{})
	if err != nil {
		t.Fatal(err)
	}
	if res := call(t, srv.Handler("public"), "GET", "/deals/export", "ann-a", ""); res.status != 503 {
		t.Errorf("down: %d %s", res.status, res.raw)
	}
	if _, err := entitlementServer(t, nil); err == nil || !strings.Contains(err.Error(), "deals.export") {
		t.Errorf("Feature without Entitlements must not start: %v", err)
	}
}
