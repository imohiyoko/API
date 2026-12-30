package iam_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/imohiyoko/API/adapters/iam"
	"github.com/imohiyoko/API/port"
)

// fakeIAM は iam のイントロスペクションと authz:check を真似る。
func fakeIAM(t *testing.T, introspections *atomic.Int32) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /oauth2/introspect", func(w http.ResponseWriter, r *http.Request) {
		introspections.Add(1)
		id, secret, ok := r.BasicAuth()
		if !ok || id != "rs" || secret != "s3cret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.PostFormValue("token") {
		case "good":
			_ = json.NewEncoder(w).Encode(map[string]any{"active": true, "sub": "usr_1", "org_id": "org_1", "sid": "ses_1", "aal": 2, "token_type": "access_token", "exp": time.Now().Add(time.Hour).Unix()})
		case "sat":
			_ = json.NewEncoder(w).Encode(map[string]any{"active": true, "sub": "sva_1", "client_id": "sva_1", "token_type": "access_token",
				"principal_type": "service_account", "org_id": "org_2",
				"aud": []string{"https://users.example"}, "scope": "users:read users:list", "exp": time.Now().Add(time.Hour).Unix()})
		case "sat-no-scope":
			_ = json.NewEncoder(w).Encode(map[string]any{"active": true, "sub": "sva_1", "client_id": "sva_1", "principal_type": "service_account"})
		case "sat-as-user":
			_ = json.NewEncoder(w).Encode(map[string]any{"active": true, "sub": "sva_1", "client_id": "sva_1", "principal_type": "user"})
		case "user-as-sat":
			_ = json.NewEncoder(w).Encode(map[string]any{"active": true, "sub": "usr_1", "principal_type": "service_account"})
		case "apikey":
			_ = json.NewEncoder(w).Encode(map[string]any{"active": true, "sub": "sva_1", "token_type": "api_key", "principal_type": "service_account"})
		case "odd-type":
			_ = json.NewEncoder(w).Encode(map[string]any{"active": true, "sub": "usr_1", "principal_type": "robot"})
		case "sat-one-aud":
			_ = json.NewEncoder(w).Encode(map[string]any{"active": true, "sub": "sva_1", "client_id": "sva_1", "aud": "https://users.example"})
		case "sat-other-client":
			_ = json.NewEncoder(w).Encode(map[string]any{"active": true, "sub": "sva_1", "client_id": "cli_1"})
		case "dpop":
			_ = json.NewEncoder(w).Encode(map[string]any{"active": true, "sub": "sva_1", "client_id": "sva_1", "cnf": map[string]string{"jkt": "x"}})
		case "pat":
			_ = json.NewEncoder(w).Encode(map[string]any{"active": true, "sub": "usr_1", "token_type": "personal_access_token"})
		case "refresh":
			_ = json.NewEncoder(w).Encode(map[string]any{"active": true, "sub": "usr_1", "token_type": "refresh_token"})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"active": false})
		}
	})
	mux.HandleFunc("POST /v1/admin/authz:check", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer admin-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var req map[string]string
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch {
		case req["principal_id"] == "usr_missing":
			w.WriteHeader(http.StatusNotFound)
		case req["principal_type"] == "user" && req["action"] == "users-api.users:read" && req["resource_id"] == "usr_1" &&
			req["org_id"] == "org_1" && req["access_token"] == "good":
			_ = json.NewEncoder(w).Encode(map[string]any{"allowed": true})
		case req["principal_type"] == "service_account" && req["principal_id"] == "sva_1" && req["action"] == "users-api.users:read" &&
			req["org_id"] == "org_2" && req["access_token"] == "sat":
			_ = json.NewEncoder(w).Encode(map[string]any{"allowed": true})
		case req["principal_type"] == "service_account" && req["action"] == "users-api.users:delete":
			_ = json.NewEncoder(w).Encode(map[string]any{"allowed": false, "reasons": []string{"inactive"}})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"allowed": false, "unmet": []string{"condition.amr"}})
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func newClient(t *testing.T, url string, now func() time.Time) *iam.Client {
	t.Helper()
	c, err := iam.New(iam.Config{PublicURL: url, AdminURL: url, ClientID: "rs", ClientSecret: "s3cret", AdminToken: "admin-key", PermissionCatalog: "users-api", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestAuthenticate(t *testing.T) {
	var n atomic.Int32
	srv := fakeIAM(t, &n)
	now := time.Now()
	c := newClient(t, srv.URL, func() time.Time { return now })
	ctx := context.Background()

	p, err := c.Authenticate(ctx, "good")
	if err != nil || p.ID != "usr_1" || p.OrgID != "org_1" || p.SID != "ses_1" || p.AAL != 2 || p.Type != port.PrincipalUser || p.Token != "good" {
		t.Fatalf("got %+v %v", p, err)
	}
	for _, tok := range []string{"bad", "refresh"} {
		if _, err := c.Authenticate(ctx, tok); !errors.Is(err, port.ErrUnauthenticated) {
			t.Errorf("%s: want ErrUnauthenticated, got %v", tok, err)
		}
	}

	// 結果は CacheTTL（既定30秒）の間だけ持つ。
	before := n.Load()
	_, _ = c.Authenticate(ctx, "good")
	if n.Load() != before {
		t.Error("a cached token was introspected again")
	}
	now = now.Add(31 * time.Second)
	_, _ = c.Authenticate(ctx, "good")
	if n.Load() != before+1 {
		t.Error("an expired cache entry was not introspected again")
	}
}

func TestCheck(t *testing.T) {
	var n atomic.Int32
	srv := fakeIAM(t, &n)
	c := newClient(t, srv.URL, nil)
	ctx := context.Background()
	user := port.Principal{Type: port.PrincipalUser, ID: "usr_1", OrgID: "org_1", Token: "good"}

	d, err := c.Check(ctx, port.CheckRequest{Principal: user, Action: "users:read", ResourceType: "user", ResourceID: "usr_1"})
	if err != nil || !d.Allowed {
		t.Fatalf("got %+v %v", d, err)
	}
	d, err = c.Check(ctx, port.CheckRequest{Principal: user, Action: "users:delete"})
	if err != nil || d.Allowed || len(d.Reasons) != 1 || d.Reasons[0] != "condition.amr" {
		t.Fatalf("got %+v %v", d, err)
	}
	d, err = c.Check(ctx, port.CheckRequest{Principal: port.Principal{Type: port.PrincipalUser, ID: "usr_missing"}, Action: "x:y"})
	if err != nil || d.Allowed {
		t.Fatalf("missing principal: got %+v %v", d, err)
	}

	bad, _ := iam.New(iam.Config{PublicURL: srv.URL, AdminURL: srv.URL, ClientID: "rs", ClientSecret: "s3cret", AdminToken: "wrong", PermissionCatalog: "users-api"})
	if _, err := bad.Check(ctx, port.CheckRequest{Principal: user, Action: "users:read"}); err == nil {
		t.Fatal("want an error when iam rejects the admin token")
	}
}

func TestServiceAccountToken(t *testing.T) {
	var n atomic.Int32
	srv := fakeIAM(t, &n)
	c := newClient(t, srv.URL, nil)
	ctx := context.Background()

	p, err := c.Authenticate(ctx, "sat")
	if err != nil || p.Type != port.PrincipalServiceAccount || p.ID != "sva_1" || p.OrgID != "org_2" || p.SID != "" ||
		len(p.Audiences) != 1 || p.Audiences[0] != "https://users.example" || len(p.Scopes) != 2 {
		t.Fatalf("got %+v %v", p, err)
	}
	if p, err := c.Authenticate(ctx, "sat-one-aud"); err != nil || len(p.Audiences) != 1 || p.Audiences[0] != "https://users.example" {
		t.Fatalf("aud as a string: %+v %v", p, err)
	}
	// client_id の食い違うもの、DPoP に結び付けたもの、Personal Access Token、API キー、主体の種類が ID と食い違うか知らないものは受けない。
	for _, tok := range []string{"sat-other-client", "dpop", "pat", "sat-as-user", "user-as-sat", "odd-type", "apikey"} {
		if _, err := c.Authenticate(ctx, tok); !errors.Is(err, port.ErrUnauthenticated) {
			t.Fatalf("%s: %v", tok, err)
		}
	}

	// サービスアカウントも iam の check で判定する（主体の種類・Org・トークンを渡す。imohiyoko/iam#152）。
	d, err := c.Check(ctx, port.CheckRequest{Principal: p, Action: "users:read"})
	if err != nil || !d.Allowed {
		t.Fatalf("users:read: %+v %v", d, err)
	}
	// トークンのスコープに無い操作は、iam を呼ばずに拒む。
	d, err = c.Check(ctx, port.CheckRequest{Principal: p, Action: "users:delete"})
	if err != nil || d.Allowed || len(d.Reasons) != 1 || d.Reasons[0] != "scope_missing" {
		t.Fatalf("users:delete: %+v %v", d, err)
	}
	// スコープの無いトークンは iam の判定だけで決まる。
	q, err := c.Authenticate(ctx, "sat-no-scope")
	if err != nil {
		t.Fatal(err)
	}
	d, err = c.Check(ctx, port.CheckRequest{Principal: q, Action: "users:delete"})
	if err != nil || d.Allowed || len(d.Reasons) != 1 || d.Reasons[0] != "inactive" {
		t.Fatalf("no scope: %+v %v", d, err)
	}
}

func TestPermissionCatalog(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]string
		_ = json.NewDecoder(r.Body).Decode(&req)
		got = req["action"]
		_ = json.NewEncoder(w).Encode(map[string]any{"allowed": true})
	}))
	t.Cleanup(srv.Close)
	cfg := iam.Config{PublicURL: srv.URL, AdminURL: srv.URL, ClientID: "rs", ClientSecret: "s", AdminToken: "a", PermissionCatalog: "users-api"}
	c, err := iam.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	// スコープは接頭辞を付けずに比べ、iam の check にはカタログの権限の名前で渡す。
	sa := port.Principal{Type: port.PrincipalServiceAccount, ID: "sva_1", Scopes: []string{"users:read"}}
	if d, err := c.Check(context.Background(), port.CheckRequest{Principal: sa, Action: "users:read"}); err != nil || !d.Allowed || got != "users-api.users:read" {
		t.Fatalf("got %+v %v, action %q", d, err, got)
	}
	// カタログは必須（無ければ連携先の権限の名前にできない）で、iam の接頭辞の形に限る。
	for _, bad := range []string{"", "Users", "1x", "users.api", "users_api", "a b", strings.Repeat("a", 33)} {
		cfg.PermissionCatalog = bad
		if _, err := iam.New(cfg); err == nil {
			t.Errorf("%q: want an error", bad)
		}
	}
}

// batchIAM は authz:batch-check を真似る。上限を超えた件数は iam と同じく 400。r1 で始まるリソースだけを許す。
func batchIAM(t *testing.T, calls *atomic.Int32, limit int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var req struct {
			PrincipalType string              `json:"principal_type"`
			PrincipalID   string              `json:"principal_id"`
			OrgID         string              `json:"org_id"`
			AccessToken   string              `json:"access_token"`
			Checks        []map[string]string `json:"checks"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch {
		case r.URL.Path != "/v1/admin/authz:batch-check" || req.OrgID != "org_1" || req.AccessToken != "tok" || len(req.Checks) == 0 || len(req.Checks) > limit:
			w.WriteHeader(http.StatusBadRequest)
			return
		case req.PrincipalID == "usr_missing":
			w.WriteHeader(http.StatusNotFound)
			return
		case req.PrincipalID == "usr_short":
			_, _ = w.Write([]byte(`{"results":[]}`))
			return
		}
		results := []map[string]any{}
		for _, c := range req.Checks {
			ok := c["action"] == "users-api.deals:read" && c["resource_type"] == "deal" && strings.HasPrefix(c["resource_id"], "r1")
			results = append(results, map[string]any{"allowed": ok, "unmet": []string{"x"}})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestBatchCheck(t *testing.T) {
	var calls atomic.Int32
	srv := batchIAM(t, &calls, 100)
	c := newClient(t, srv.URL, nil)
	ctx := context.Background()
	p := port.Principal{Type: port.PrincipalUser, ID: "usr_1", OrgID: "org_1", Token: "tok"}
	items := make([]port.CheckItem, 250)
	for i := range items {
		items[i] = port.CheckItem{Action: "deals:read", ResourceType: "deal", ResourceID: fmt.Sprintf("r%d", i)}
	}
	ds, err := port.BatchCheck(ctx, c, p, items)
	if err != nil || len(ds) != 250 {
		t.Fatalf("%d %v", len(ds), err)
	}
	for i, d := range ds {
		if d.Allowed != strings.HasPrefix(items[i].ResourceID, "r1") {
			t.Fatalf("%s: %+v", items[i].ResourceID, d)
		}
	}
	if calls.Load() != 3 {
		t.Errorf("want one request per 100 checks, got %d", calls.Load())
	}

	// スコープに無い操作は iam に聞かずに拒む。ほかの項目の結果とずれない。
	calls.Store(0)
	sa := port.Principal{Type: port.PrincipalServiceAccount, ID: "sva_1", OrgID: "org_1", Token: "tok", Scopes: []string{"deals:read"}}
	mixed := []port.CheckItem{{Action: "deals:edit"}, items[1], {Action: "deals:edit"}, items[2]}
	ds, err = c.BatchCheck(ctx, sa, mixed)
	if err != nil || ds[0].Allowed || ds[0].Reasons[0] != "scope_missing" || !ds[1].Allowed || ds[2].Allowed || ds[3].Allowed || ds[3].Reasons[0] != "x" || calls.Load() != 1 {
		t.Errorf("mixed: %+v %v (%d calls)", ds, err, calls.Load())
	}

	p.ID = "usr_missing"
	if ds, err = c.BatchCheck(ctx, p, items[:2]); err != nil || ds[1].Allowed || ds[1].Reasons[0] != "not_found" {
		t.Errorf("missing principal: %+v %v", ds, err)
	}
	p.ID = "usr_short"
	if _, err = c.BatchCheck(ctx, p, items[:2]); err == nil {
		t.Error("a wrong number of results must be an error")
	}
	// iam の上限の方が小さければ、許可にせずエラーにする。
	small := batchIAM(t, &calls, 10)
	p.ID = "usr_1"
	if _, err = newClient(t, small.URL, nil).BatchCheck(ctx, p, items[:20]); err == nil {
		t.Error("over the limit of iam: want an error")
	}
}

// iam の step_up（ADR 0093）は、ユーザーにだけ載せる。
func TestStepUp(t *testing.T) {
	const denied = `{"allowed":false,"unmet":["condition.auth_age"],"step_up":{"acr_values":"urn:iam:aal2","max_age":300}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ":batch-check") {
			_, _ = w.Write([]byte(`{"results":[` + denied + `]}`))
			return
		}
		_, _ = w.Write([]byte(denied))
	}))
	defer srv.Close()
	c := newClient(t, srv.URL, nil)
	for typ, want := range map[string]bool{port.PrincipalUser: true, port.PrincipalServiceAccount: false} {
		p := port.Principal{Type: typ, ID: "x"}
		d, err := c.Check(context.Background(), port.CheckRequest{Principal: p, Action: "pay:read"})
		if err != nil || d.Allowed || (d.StepUp != nil) != want {
			t.Fatalf("%s: %+v %v", typ, d, err)
		}
		ds, err := c.BatchCheck(context.Background(), p, []port.CheckItem{{Action: "pay:read"}})
		if err != nil || (ds[0].StepUp != nil) != want {
			t.Fatalf("%s: %+v %v", typ, ds, err)
		}
		if want && *d.StepUp != (port.StepUp{ACRValues: "urn:iam:aal2", MaxAge: 5 * time.Minute}) {
			t.Errorf("got %+v", d.StepUp)
		}
	}
}
