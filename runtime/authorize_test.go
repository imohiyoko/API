package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/imohiyoko/API/adapters/memory"
	"github.com/imohiyoko/API/define"
	"github.com/imohiyoko/API/port"
	"github.com/imohiyoko/API/runtime"
)

// batchAuthz は、問い合わせの回数を数え、fail のときは届かない Authorizer。
type batchAuthz struct {
	*memory.Authorizer
	checks, batches int
	items           []port.CheckItem
	fail            bool
}

func (b *batchAuthz) Check(ctx context.Context, r port.CheckRequest) (port.Decision, error) {
	b.checks++
	if b.fail {
		return port.Decision{Allowed: true}, errors.New("iam is down: secret-host")
	}
	return b.Authorizer.Check(ctx, r)
}

func (b *batchAuthz) BatchCheck(ctx context.Context, p port.Principal, items []port.CheckItem) ([]port.Decision, error) {
	b.batches++
	b.items = items
	if b.fail {
		return nil, errors.New("iam is down: secret-host")
	}
	return port.BatchCheck(ctx, b.Authorizer, p, items)
}

type pay struct {
	Amount int    `api:"amount"`
	Memo   string `api:"memo,authz=pay.memos:read"`
}

type staff struct {
	ID     string `api:"id"`
	Salary int    `api:"salary,authz=salaries:read"`
	Pay    []pay  `api:"pay"`
	Edit   bool   `api:"can_edit"`
}

type staffIn struct {
	ID string `api:"id,path"`
}

type none struct{}

func staffServer(t *testing.T) (*runtime.Server, *batchAuthz, *int) {
	t.Helper()
	both := []string{define.REST, define.GRPC}
	row := func(id string) staff { return staff{ID: id, Salary: 500, Pay: []pay{{Amount: 1, Memo: "m"}}} }
	updates := 0
	reg := define.NewRegistry(define.WithName("hr")).Add(
		define.Query[staffIn, staff]("staff.get", define.Authz("staff:read", define.Resource("staff", "id")), define.Expose(define.Internal, both...)).
			Handle(func(_ context.Context, in staffIn) (staff, error) { return row(in.ID), nil }),
		define.Query[none, []staff]("staff.list", define.Authz("staff:list"), define.Checks("staff:read", "staff:edit"), define.Expose(define.Internal, both...)).
			Handle(func(ctx context.Context, _ none) ([]staff, error) {
				var rows []staff
				for i := range 30 {
					rows = append(rows, row(fmt.Sprintf("s%d", i)))
				}
				on := func(s staff) port.CheckItem { return define.On("staff", s.ID) }
				rows, err := define.Filter(ctx, "staff:read", rows, on)
				if err != nil {
					return nil, err
				}
				var items []port.CheckItem
				for _, r := range rows {
					items = append(items, on(r))
				}
				edit, err := define.CanAll(ctx, "staff:edit", items)
				if err != nil {
					return nil, err
				}
				for i := range rows {
					rows[i].Edit = edit[i]
				}
				return rows, nil
			}),
		define.Command[staffIn, staff]("staff.update", define.Authz("staff:edit"), define.Checks("staff:approve"), define.Expose(define.Internal, both...)).
			Handle(func(ctx context.Context, in staffIn) (staff, error) {
				if in.ID == "approve" {
					if err := define.Require(ctx, "staff:approve"); err != nil {
						return staff{}, err
					}
				}
				updates++
				return row(in.ID), nil
			}),
		define.Query[staffIn, staff]("staff.card", define.Anonymous(), define.Checks("staff:read"), define.Expose(define.Internal, both...)).
			Handle(func(ctx context.Context, in staffIn) (staff, error) {
				switch in.ID {
				case "undeclared":
					_, err := define.Can(ctx, "staff:delete")
					return staff{}, err
				case "require":
					return staff{}, define.Require(ctx, "staff:read")
				}
				ok, err := define.Can(ctx, "staff:read", define.On("staff", in.ID))
				s := row(in.ID)
				s.Edit = ok
				return s, err
			}),
	)
	authn := memory.NewAuthenticator()
	mem := memory.NewAuthorizer()
	for _, id := range []string{"boss", "peer"} {
		authn.Add(id, port.Principal{Type: port.PrincipalUser, ID: id, OrgID: "org_1"})
		mem.Allow(memory.Grant{PrincipalID: id, Action: "staff:list"}).Allow(memory.Grant{PrincipalID: id, Action: "staff:edit"})
		for i := range 10 {
			mem.Allow(memory.Grant{PrincipalID: id, Action: "staff:read", ResourceType: "staff", ResourceID: fmt.Sprintf("s%d", i)})
		}
	}
	mem.Allow(memory.Grant{PrincipalID: "boss", Action: "salaries:read"}).Allow(memory.Grant{PrincipalID: "boss", Action: "pay.memos:read"})
	authz := &batchAuthz{Authorizer: mem}
	srv, err := runtime.Build(reg, runtime.Config{Authenticator: authn, Authorizer: authz, Logger: slog.New(slog.DiscardHandler),
		Audiences: map[string]runtime.AudienceConfig{"internal": {Principals: []string{port.PrincipalUser}, Disclosure: runtime.DiscloseDetail}}})
	if err != nil {
		t.Fatal(err)
	}
	return srv, authz, &updates
}

// issue #18：権限の無い項目は、REST・gRPC・Invoke のどれでも出ない。操作の判定と合わせて問い合わせは1回。
func TestFieldAuthzOnEveryProtocol(t *testing.T) {
	srv, authz, _ := staffServer(t)
	g := dialGRPC(t, srv, "internal")
	for _, c := range []struct {
		token string
		want  bool
	}{{"boss", true}, {"peer", false}} {
		inv, ierr := srv.Invoke(context.Background(), "internal", "staff.get", c.token, staffIn{ID: "s1"})
		if ierr != nil {
			t.Fatal(ierr)
		}
		b, _ := json.Marshal(inv)
		gv, _ := json.Marshal(g.call(t, "Staff", "Get", c.token, `{"id":"s1"}`).Value)
		authz.checks, authz.batches = 0, 0
		rest := call(t, srv.Handler("internal"), "GET", "/staff/s1", c.token, "").raw
		if authz.checks != 0 || authz.batches != 1 {
			t.Errorf("%s: %d checks and %d batches, want 1 batch", c.token, authz.checks, authz.batches)
		}
		for name, body := range map[string]string{"rest": rest, "invoke": string(b), "grpc": string(gv)} {
			if !strings.Contains(body, `"amount"`) {
				t.Errorf("%s %s: %s", c.token, name, body)
			}
			for _, f := range []string{`"salary"`, `"memo"`} {
				if strings.Contains(body, f) != c.want {
					t.Errorf("%s %s: %s present must be %t: %s", c.token, name, f, c.want, body)
				}
			}
		}
	}
	// トークンの無い呼び出し（Anonymous）でも、権限の要る項目は出ない。
	res := call(t, srv.Handler("internal"), "GET", "/staff/card/s1", "", "")
	if res.status != 200 || strings.Contains(res.raw, "salary") || strings.Contains(res.raw, "memo") || strings.Contains(res.raw, `"can_edit":true`) {
		t.Errorf("anonymous: %d %s", res.status, res.raw)
	}
}

// issue #18：N 件の一覧の判定が、操作と項目で1回、行の絞り込みで1回、編集できるかで1回になる。
func TestListChecksAreBatched(t *testing.T) {
	srv, authz, _ := staffServer(t)
	out, err := srv.Invoke(context.Background(), "internal", "staff.list", "peer", nil)
	if err != nil {
		t.Fatal(err)
	}
	rows := out.([]any)
	if len(rows) != 10 {
		t.Fatalf("want the 10 readable rows, got %d", len(rows))
	}
	r := rows[9].(map[string]any)
	if r["id"] != "s9" || r["can_edit"] != true || r["salary"] != nil {
		t.Errorf("got %v", r)
	}
	if authz.checks != 0 || authz.batches != 3 {
		t.Errorf("%d checks and %d batches, want 3 batches", authz.checks, authz.batches)
	}
}

// issue #18：判定できなければ許可にせず unavailable にする。Command は、項目の判定ができないなら変更の前に止まる。
func TestAuthorizerDown(t *testing.T) {
	srv, authz, updates := staffServer(t)
	authz.fail = true
	h := srv.Handler("internal")
	for _, c := range []struct{ op, id string }{{"staff.get", "s1"}, {"staff.update", "s1"}, {"staff.card", "s1"}} {
		_, err := srv.Invoke(context.Background(), "internal", c.op, "boss", staffIn{ID: c.id})
		var e *define.Error
		if !errors.As(err, &e) || e.Code != define.CodeUnavailable || strings.Contains(e.Message, "secret-host") {
			t.Errorf("%s: %v", c.op, err)
		}
	}
	if *updates != 0 {
		t.Error("the command ran before the check failed")
	}
	if res := call(t, h, "GET", "/staff/s1", "boss", ""); res.status != 503 {
		t.Errorf("rest: %d %s", res.status, res.raw)
	}
}

func TestChecksInHandler(t *testing.T) {
	srv, authz, updates := staffServer(t)
	ctx := context.Background()
	code := func(op, token, id string) define.Code {
		_, err := srv.Invoke(ctx, "internal", op, token, staffIn{ID: id})
		var e *define.Error
		if !errors.As(err, &e) {
			return ""
		}
		return e.Code
	}
	if c := code("staff.update", "boss", "approve"); c != define.CodePermissionDenied || *updates != 0 {
		t.Errorf("Require: %q, %d updates", c, *updates)
	}
	authz.Allow(memory.Grant{PrincipalID: "boss", Action: "staff:approve"})
	if c := code("staff.update", "boss", "approve"); c != "" || *updates != 1 {
		t.Errorf("Require after the grant: %q", c)
	}
	if c := code("staff.card", "", "require"); c != define.CodeUnauthenticated {
		t.Errorf("Require without a principal: %q", c)
	}
	// 宣言していない権限は、iam のカタログに載らず拒まれ続けるので、internal にして気付けるようにする。
	if c := code("staff.card", "boss", "undeclared"); c != define.CodeInternal {
		t.Errorf("undeclared: %q", c)
	}
	if _, err := define.Can(ctx, "staff:read"); err == nil {
		t.Error("outside a handler: want an error")
	}
}
