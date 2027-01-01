package runtime_test

import (
	"context"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"

	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/imohiyoko/API/adapters/memory"
	"github.com/imohiyoko/API/define"
	"github.com/imohiyoko/API/port"
	"github.com/imohiyoko/API/runtime"
	"github.com/imohiyoko/API/runtime/grpcx"
	"github.com/imohiyoko/imohiyoko-go/audit"
)

func edgeServer(t *testing.T, sink audit.Sink, header string) (*runtime.Server, error) {
	t.Helper()
	rec, err := audit.New("sales", sink)
	if err != nil {
		t.Fatal(err)
	}
	op := define.Query[struct{}, deal]("deals.peek", define.Audit(), define.Anonymous(),
		define.Expose(define.Public, define.REST, define.GRPC), define.Expose(define.Internal, define.REST, define.GRPC)).
		Handle(func(context.Context, struct{}) (deal, error) { return deal{ID: "d1"}, nil })
	authn, authz := memory.DevTokens()
	return runtime.Build(define.NewRegistry(define.WithName("sales")).Add(op), runtime.Config{Authenticator: authn, Authorizer: authz, Audit: rec,
		Logger: slog.New(slog.DiscardHandler), Audiences: map[string]runtime.AudienceConfig{
			"public": {Principals: []string{port.PrincipalUser}, EdgeIDHeader: header}}})
}

// 前段の ID は、指定した口の、指定したヘッダーからだけ載る（ADR 0018）。
func TestAuditEdgeID(t *testing.T) {
	var m audit.Memory
	srv, err := edgeServer(t, &m, "Cf-Ray")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, audience, header string
		values                 []string
		want                   any
	}{
		{"set by the edge", "public", "Cf-Ray", []string{"8f2b1c-NRT"}, "8f2b1c-NRT"},
		{"missing", "public", "Cf-Ray", nil, nil},
		{"another header", "public", "X-Request-Id", []string{"forged"}, nil},
		{"more than one value", "public", "Cf-Ray", []string{"forged", "8f2b1c-NRT"}, nil},
		{"too long", "public", "Cf-Ray", []string{strings.Repeat("a", 257)}, nil},
		{"not printable", "public", "Cf-Ray", []string{"a\x1b[2J"}, nil},
		{"audience without an edge", "internal", "Cf-Ray", []string{"forged"}, nil},
	} {
		r := httptest.NewRequest("GET", restPath(t, srv), nil)
		for _, v := range c.values {
			r.Header.Add(c.header, v)
		}
		w := httptest.NewRecorder()
		srv.Handler(c.audience).ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("%s: %d %s", c.name, w.Code, w.Body)
		}
		if got := last(t, &m).Details["edge_request_id"]; got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}

	for aud, want := range map[string]any{"public": "8f2b1c-NRT", "internal": nil} {
		g := dialGRPC(t, srv, aud)
		sd := g.file.Services().Get(0)
		md := sd.Methods().Get(0)
		ctx := metadata.AppendToOutgoingContext(context.Background(), "cf-ray", "8f2b1c-NRT")
		if err := g.conn.Invoke(ctx, "/"+string(sd.FullName())+"/"+string(md.Name()), dynamicpb.NewMessage(md.Input()), dynamicpb.NewMessage(md.Output())); err != nil {
			t.Fatal(err)
		}
		e := last(t, &m)
		if got := e.Details["edge_request_id"]; got != want {
			t.Errorf("grpc %s: got %v, want %v", aud, got, want)
		}
		if b, _ := audit.Marshal(e); want != nil && !strings.Contains(string(b), `"edge_request_id":"8f2b1c-NRT"`) {
			t.Errorf("grpc %s: written as %s", aud, b)
		}
	}
}

func restPath(t *testing.T, srv *runtime.Server) string {
	t.Helper()
	_, path, err := srv.Manifest().Operations[0].ResolveHTTP()
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func TestBuildChecksEdgeIDHeader(t *testing.T) {
	for _, h := range []string{"authorization", "Cookie", "Proxy-Authorization", "X Request", "X-Id:"} {
		if _, err := edgeServer(t, &audit.Memory{}, h); err == nil || !strings.Contains(err.Error(), "EdgeIDHeader") {
			t.Errorf("%q: %v", h, err)
		}
	}
}

// gRPC は -bin の metadata の値を変えるので、gRPC の口では使えない。
func TestEdgeIDHeaderCannotBeBinaryInGRPC(t *testing.T) {
	srv, err := edgeServer(t, &audit.Memory{}, "X-Edge-Id-Bin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := grpcx.Server(srv, "public"); err == nil || !strings.Contains(err.Error(), "EdgeIDHeader") {
		t.Errorf("got %v", err)
	}
}
