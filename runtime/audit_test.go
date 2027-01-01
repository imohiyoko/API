package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/imohiyoko/API/adapters/memory"
	"github.com/imohiyoko/API/define"
	"github.com/imohiyoko/API/port"
	"github.com/imohiyoko/API/runtime"
	"github.com/imohiyoko/imohiyoko-go/audit"
)

type dealIn struct {
	ID    string `api:"id,path"`
	Stage string `api:"stage"`
	Memo  string `api:"memo"`
}

type dealGet struct {
	ID string `api:"id,path"`
}

type deal struct {
	ID string `api:"id"`
}

type brokenSink struct{}

func (brokenSink) Write(context.Context, audit.Event) error { return errors.New("sink is down") }

func auditServer(t *testing.T, sink audit.Sink, required bool) *runtime.Server {
	t.Helper()
	rec, err := audit.New("sales", sink)
	if err != nil {
		t.Fatal(err)
	}
	both := define.Expose(define.Internal, define.REST, define.GRPC)
	get := func(name string, opts ...define.Option) *define.Op[dealGet, deal] {
		return define.Query[dealGet, deal](name, append(opts, define.Authz("deals:read", define.Resource("deal", "id")), both)...).
			Handle(func(_ context.Context, in dealGet) (deal, error) {
				switch in.ID {
				case "missing":
					return deal{}, define.Errorf(define.CodeNotFound, "secret detail")
				case "panic":
					panic("boom")
				}
				return deal(in), nil
			})
	}
	update := define.Command[dealIn, deal]("deals.update", define.Audit("stage"), define.Authz("deals:update", define.Resource("deal", "id")), both).
		Handle(func(ctx context.Context, in dealIn) (deal, error) {
			// ハンドラーが自分で出すイベントにも、主体と trace_id が付く。
			if in.Stage == "won" {
				if err := rec.Record(ctx, audit.Event{Type: "deals.won", Result: audit.Success}); err != nil {
					return deal{}, err
				}
			}
			return deal{ID: in.ID}, nil
		})
	reg := define.NewRegistry(define.WithName("sales")).Add(get("deals.get"), get("salaries.get", define.Audit()), update)
	alice := port.Principal{Type: port.PrincipalUser, ID: "usr_1", OrgID: "org_1", SID: "ses_1", Actor: &port.Actor{ID: "cli_web"}}
	authn := memory.NewAuthenticator().Add("alice-token", alice).
		Add("bob-token", port.Principal{Type: port.PrincipalUser, ID: "usr_2", OrgID: "org_2", SID: "ses_2"}).
		Add("other-token", port.Principal{Type: "robot", ID: "rob_1"})
	authz := memory.NewAuthorizer().Allow(memory.Grant{PrincipalID: "usr_1", Action: "deals:read"})
	authz.Allow(memory.Grant{PrincipalID: "usr_1", Action: "deals:update"})
	srv, err := runtime.Build(reg, runtime.Config{Authenticator: authn, Authorizer: authz, Audit: rec, AuditRequired: required, Logger: slog.New(slog.DiscardHandler),
		Audiences: map[string]runtime.AudienceConfig{"internal": {Principals: []string{port.PrincipalUser}, GRPCReflection: true}}})
	if err != nil {
		t.Fatal(err)
	}
	return srv
}

// last は、最後のイベントから毎回変わる項目（ID・時刻・trace_id）を落として返す。
func last(t *testing.T, m *audit.Memory) audit.Event {
	t.Helper()
	es := m.Events()
	if len(es) == 0 {
		t.Fatal("no events")
	}
	e := es[len(es)-1]
	if e.ID == "" || e.TraceID == "" || e.Time.IsZero() {
		t.Fatalf("incomplete: %+v", e)
	}
	e.ID, e.TraceID, e.Time = "", "", time.Time{}
	return e
}

// issue #16：REST・gRPC・Invoke で同じイベントになり、選んでいない入力・トークンは出ない。
func TestAuditIsTheSameOnEveryProtocol(t *testing.T) {
	var m audit.Memory
	srv := auditServer(t, &m, false)
	const body = `{"stage":"lost","memo":"private-memo"}`
	subject := audit.Subject{Actor: audit.Actor{Type: "user", ID: "usr_1"}, OrgID: "org_1", SID: "ses_1", Act: &audit.Act{Sub: "cli_web"}}
	want := audit.Event{Version: 1, Service: "sales", Type: "deals.update", Result: audit.Success, Subject: subject,
		Resource: &audit.Resource{Type: "deal", ID: "d1"},
		Details:  map[string]any{"audience": "internal", "input": map[string]any{"stage": "lost"}}}

	call(t, srv.Handler("internal"), "PATCH", "/deals/d1", "alice-token", body)
	rest := last(t, &m)
	dialGRPC(t, srv, "internal").call(t, "Deals", "Update", "alice-token", `{"id":"d1","stage":"lost","memo":"private-memo"}`)
	grpc := last(t, &m)
	if _, err := srv.Invoke(context.Background(), "internal", "deals.update", "alice-token", dealIn{ID: "d1", Stage: "lost", Memo: "private-memo"}); err != nil {
		t.Fatal(err)
	}
	invoke := last(t, &m)
	if len(m.Events()) != 3 {
		t.Fatalf("want 3 events, got %+v", m.Events())
	}
	for name, got := range map[string]audit.Event{"rest": rest, "grpc": grpc, "invoke": invoke} {
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s:\n got %+v\nwant %+v", name, got, want)
		}
	}
	b, _ := json.Marshal(m.Events())
	for _, leak := range []string{"private-memo", "alice-token"} {
		if strings.Contains(string(b), leak) {
			t.Errorf("%s leaked: %s", leak, b)
		}
	}
}

func TestAuditOutcomes(t *testing.T) {
	var m audit.Memory
	srv := auditServer(t, &m, false)
	h := srv.Handler("internal")
	for _, c := range []struct {
		name, method, path, token, body string
		events                          int
		actor, resource, code, reason   string
	}{
		{"query success is kept", "GET", "/deals/d1", "alice-token", "", 1, "usr_1", "d1", "", ""},
		{"define.Audit keeps reads", "GET", "/salaries/d1", "alice-token", "", 1, "usr_1", "d1", "", ""},
		{"query failure", "GET", "/deals/missing", "alice-token", "", 1, "usr_1", "missing", "not_found", ""},
		{"panic", "GET", "/deals/panic", "alice-token", "", 1, "usr_1", "panic", "internal", "panic"},
		{"no token", "GET", "/deals/d1", "", "", 1, "", "", "unauthenticated", ""},
		{"bad token", "GET", "/deals/d1", "nope-token", "", 1, "", "", "unauthenticated", ""},
		{"principal not accepted here", "GET", "/deals/d1", "other-token", "", 1, "rob_1", "", "permission_denied", "principal_not_allowed"},
		{"denied", "PATCH", "/deals/d1", "bob-token", `{"stage":"won","memo":"x"}`, 1, "usr_2", "d1", "permission_denied", "*"},
		{"bad input", "PATCH", "/deals/d1", "alice-token", `{"stage":1}`, 1, "usr_1", "", "invalid_argument", ""},
	} {
		before := len(m.Events())
		call(t, h, c.method, c.path, c.token, c.body)
		if got := len(m.Events()) - before; got != c.events {
			t.Errorf("%s: %d events, want %d", c.name, got, c.events)
			continue
		}
		e := last(t, &m)
		// 印が付くのは、成功した、define.Audit の無い読み取りだけ
		if routine := e.Details["routine"] == true; routine != (c.name == "query success is kept") {
			t.Errorf("%s: routine %v", c.name, routine)
		}
		resource := ""
		if e.Resource != nil {
			resource = e.Resource.ID
		}
		code, _ := e.Details["code"].(string)
		if want := map[string]string{"usr_1": "org_1", "usr_2": "org_2"}[c.actor]; e.OrgID != want {
			t.Errorf("%s: org %q, want %q", c.name, e.OrgID, want)
		}
		if e.Actor.ID != c.actor || resource != c.resource || code != c.code || (e.Result == audit.Success) != (c.code == "") {
			t.Errorf("%s: %+v", c.name, e)
		}
		if c.actor == "" && e.Actor.Type != audit.ActorAnonymous {
			t.Errorf("%s: actor %+v", c.name, e.Actor)
		}
		if c.reason != "*" && strings.Join(e.Reasons, ",") != c.reason {
			t.Errorf("%s: reasons %v", c.name, e.Reasons)
		}
		if b, _ := json.Marshal(e); strings.Contains(string(b), "secret detail") || strings.Contains(string(b), "-token") {
			t.Errorf("%s: leaked %s", c.name, b)
		}
	}
}

// ハンドラーが出したイベントと共通の層のイベントは、呼び出し元が渡した trace_id と同じ sid で並ぶ。
func TestAuditTrace(t *testing.T) {
	var m audit.Memory
	srv := auditServer(t, &m, false)
	const id = "0af7651916cd43dd8448eb211c80319c"
	req := httptest.NewRequest("PATCH", "/deals/d1", strings.NewReader(`{"stage":"won","memo":"x"}`))
	req.Header.Set("Authorization", "Bearer alice-token")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Traceparent", "00-"+id+"-b7ad6b7169203331-01")
	w := httptest.NewRecorder()
	srv.Handler("internal").ServeHTTP(w, req)
	es := m.Events()
	if w.Code != http.StatusOK || len(es) != 2 || es[0].Type != "deals.won" || es[1].Type != "deals.update" {
		t.Fatalf("%d %+v", w.Code, es)
	}
	for _, e := range es {
		if e.TraceID != id || e.SID != "ses_1" || e.Actor.ID != "usr_1" {
			t.Errorf("got %+v", e)
		}
	}
}

func TestAuditRequired(t *testing.T) {
	body := `{"stage":"lost","memo":"x"}`
	if r := call(t, auditServer(t, brokenSink{}, false).Handler("internal"), "PATCH", "/deals/d1", "alice-token", body); r.status != 200 {
		t.Errorf("optional: %+v", r)
	}
	srv := auditServer(t, brokenSink{}, true)
	if r := call(t, srv.Handler("internal"), "PATCH", "/deals/d1", "alice-token", body); r.status != 500 {
		t.Errorf("required: %+v", r)
	}
	if r := call(t, srv.Handler("internal"), "GET", "/deals/d1", "alice-token", ""); r.status != 500 {
		t.Errorf("required, for a query: %+v", r)
	}
}

func TestBuildChecksAudit(t *testing.T) {
	authn, authz := memory.DevTokens()
	ok := runtime.Config{Authenticator: authn, Authorizer: authz}
	required := ok
	required.AuditRequired = true
	if _, err := runtime.Build(define.NewRegistry(), required); err == nil {
		t.Error("AuditRequired without Audit: want an error")
	}
	op := define.Query[dealGet, deal]("deals.get", define.Audit("nope"), define.Anonymous(), define.Expose(define.Public, define.REST)).
		Handle(func(context.Context, dealGet) (deal, error) { return deal{}, nil })
	if _, err := runtime.Build(define.NewRegistry().Add(op), ok); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Errorf("unknown audit field: %v", err)
	}
}
