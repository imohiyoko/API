package runtime_test

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/imohiyoko/API/adapters/memory"
	"github.com/imohiyoko/API/define"
	"github.com/imohiyoko/API/manifest"
	"github.com/imohiyoko/API/port"
	"github.com/imohiyoko/API/runtime"
)

func TestMinAAL(t *testing.T) {
	expose := define.Expose(define.Public, define.REST)
	calls := 0
	ok := func(context.Context, none) (none, error) { calls++; return none{}, nil }
	reg := define.NewRegistry().Add(
		define.Query[none, none]("low.get", define.Authz("x:read"), expose).Handle(ok),
		define.Query[none, none]("high.get", define.Authz("x:read"), define.MinAAL(2), expose).Handle(ok),
		define.Query[none, none]("open.get", define.Anonymous(), expose).Handle(ok))
	authn, authz := memory.NewAuthenticator(), memory.NewAuthorizer()
	for id, p := range map[string]port.Principal{
		"unknown": {Type: port.PrincipalUser}, "one": {Type: port.PrincipalUser, AAL: 1}, "two": {Type: port.PrincipalUser, AAL: 2},
		"service": {Type: port.PrincipalServiceAccount}, "nogrant": {Type: port.PrincipalUser, AAL: 1},
	} {
		p.ID = id
		authn.Add(id, p)
		if id != "nogrant" {
			authz.Allow(memory.Grant{PrincipalID: id, Action: "x:read"})
		}
	}
	server := func(min int) http.Handler {
		srv, err := runtime.Build(reg, runtime.Config{Authenticator: authn, Authorizer: authz, Logger: slog.New(slog.DiscardHandler),
			Audiences: map[string]runtime.AudienceConfig{"public": {MinAAL: min}}})
		if err != nil {
			t.Fatal(err)
		}
		return srv.Handler("public")
	}
	for _, tc := range []struct {
		min         int
		path, token string
		want        int
		acr         string
	}{
		{0, "/low", "unknown", 200, ""},
		{0, "/high", "unknown", 401, "urn:iam:aal2"}, // 強さが分からなければ通さない
		{0, "/high", "one", 401, "urn:iam:aal2"},
		{0, "/high", "two", 200, ""},
		{0, "/high", "service", 200, ""},
		{0, "/high", "nogrant", 403, ""}, // 権限の無い人には、やり直しを求めない
		{1, "/low", "unknown", 401, "urn:iam:aal1"},
		{1, "/high", "one", 401, "urn:iam:aal2"}, // 高い方を使う
		{3, "/high", "two", 401, "urn:iam:aal3"},
		{3, "/open", "", 200, ""},
	} {
		r := httptest.NewRequest(http.MethodGet, tc.path, nil)
		if tc.token != "" {
			r.Header.Set("Authorization", "Bearer "+tc.token)
		}
		w := httptest.NewRecorder()
		before := calls
		server(tc.min).ServeHTTP(w, r)
		h := w.Header().Get("WWW-Authenticate")
		if w.Code != tc.want || (tc.acr != "" && !strings.Contains(h, `error="insufficient_user_authentication"`)) ||
			(tc.acr != "" && !strings.Contains(h, `acr_values="`+tc.acr+`"`)) || (calls > before) != (tc.want == 200) {
			t.Errorf("%+v: %d %q %s", tc, w.Code, h, w.Body)
		}
	}
}

func TestMinAALDefinition(t *testing.T) {
	expose := define.Expose(define.Public, define.REST)
	ok := func(context.Context, none) (none, error) { return none{}, nil }
	for _, opts := range [][]define.Option{
		{define.Authz("x:read"), define.MinAAL(0)}, {define.Authz("x:read"), define.MinAAL(4)}, {define.Anonymous(), define.MinAAL(2)},
	} {
		m, err := define.NewRegistry().Add(define.Query[none, none]("x.get", append(opts, expose)...).Handle(ok)).Manifest()
		if err != nil {
			t.Fatal(err)
		}
		if ds := manifest.Check(m); !manifest.HasErrors(ds) {
			t.Errorf("accepted: %v", ds)
		}
	}
}
