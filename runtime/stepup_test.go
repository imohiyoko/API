package runtime_test

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/imohiyoko/API/adapters/memory"
	"github.com/imohiyoko/API/define"
	"github.com/imohiyoko/API/port"
	"github.com/imohiyoko/API/runtime"
)

// stepUpAuthz は、old には認証のやり直しを求め、none は権限が無いとする。
type stepUpAuthz struct{}

func (stepUpAuthz) Check(_ context.Context, r port.CheckRequest) (port.Decision, error) {
	switch {
	case r.Principal.ID == "none":
		return port.Decision{Reasons: []string{"no_grant"}}, nil
	case r.Principal.ID == "old" && r.Action != "pay:list":
		return port.Decision{Reasons: []string{"condition.auth_age"}, StepUp: &port.StepUp{ACRValues: "urn:iam:aal2\"\r\nX: y", MaxAge: 300 * time.Second}}, nil
	}
	return port.Decision{Allowed: true}, nil
}

// issue #20：権限が無い拒否と、認証が足りない拒否が、public の口でも区別できる。
func TestStepUp(t *testing.T) {
	expose := define.Expose(define.Public, define.REST, define.GRPC)
	ok := func(context.Context, none) (none, error) { return none{}, nil }
	reg := define.NewRegistry(define.WithName("hr")).Add(
		define.Query[none, none]("pay.get", define.Authz("pay:read"), expose).Handle(ok),
		define.Query[none, none]("pay.history", define.Authz("pay:list"), define.Checks("pay:read"), expose).
			Handle(func(ctx context.Context, _ none) (none, error) { return none{}, define.Require(ctx, "pay:read") }))
	authn := memory.NewAuthenticator()
	for _, id := range []string{"old", "none", "new"} {
		authn.Add(id, port.Principal{Type: port.PrincipalUser, ID: id})
	}
	srv, err := runtime.Build(reg, runtime.Config{Authenticator: authn, Authorizer: stepUpAuthz{}, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	get := func(path, token string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		srv.Handler("public").ServeHTTP(w, r)
		return w
	}
	if w := get("/pay", "new"); w.Code != 200 {
		t.Fatalf("allowed: %d %s", w.Code, w.Body)
	}
	if w := get("/pay", "none"); w.Code != 403 || w.Header().Get("WWW-Authenticate") != "" || strings.TrimSpace(w.Body.String()) != `{"error":"permission_denied"}` {
		t.Errorf("no permission: %d %v %s", w.Code, w.Header(), w.Body)
	}
	// 値の引用符と改行はヘッダーに出さない。理由は public では見せない。
	want := `Bearer error="insufficient_user_authentication", error_description="a stronger or more recent authentication is required", acr_values="urn:iam:aal2X: y", max_age="300"`
	w := get("/pay", "old")
	if w.Code != 401 || w.Header().Get("WWW-Authenticate") != want {
		t.Errorf("step-up: %d %v", w.Code, w.Header())
	}
	if b := w.Body.String(); !strings.Contains(b, `"error":"insufficient_user_authentication"`) || !strings.Contains(b, `"max_age":300`) || strings.Contains(b, "condition.") {
		t.Errorf("body: %s", b)
	}
	if w := get("/pay", "bad"); w.Code != 401 || w.Header().Get("WWW-Authenticate") != "Bearer" {
		t.Errorf("a bad token must not look like a step-up: %d %v", w.Code, w.Header())
	}

	// ハンドラーの中の Require と、Invoke でも同じ。
	_, ierr := srv.Invoke(context.Background(), "public", "pay.history", "old", nil)
	var e *define.Error
	if !errors.As(ierr, &e) || e.Code != define.CodeInsufficientAuthentication || e.StepUp == nil || e.StepUp.MaxAge != 300*time.Second {
		t.Errorf("invoke: %+v", ierr)
	}

	g := dialGRPC(t, srv, "public")
	md := g.file.Services().ByName("Pay").Methods().ByName("Get")
	ctx := metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer old")
	st := status.Convert(g.conn.Invoke(ctx, "/hr.public.Pay/Get", dynamicpb.NewMessage(md.Input()), dynamicpb.NewMessage(md.Output())))
	if st.Code() != codes.Unauthenticated || len(st.Details()) != 1 {
		t.Fatalf("grpc: %v", st)
	}
	info := st.Details()[0].(*errdetails.ErrorInfo)
	if info.Reason != "insufficient_user_authentication" || info.Metadata["max_age"] != "300" || info.Metadata["reasons"] != "" {
		t.Errorf("grpc: %+v", info)
	}
}
