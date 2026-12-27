package iam_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/imohiyoko/API/port"
)

func TestCheckEntitlement(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]string
		_ = json.NewDecoder(r.Body).Decode(&req)
		if r.URL.Path != "/v1/admin/entitlements:check" || req["feature"] != "users-api.export" {
			t.Errorf("request: %s %v", r.URL.Path, req)
		}
		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		if req["org_id"] != "org_1" || req["user_id"] != "usr_1" {
			_, _ = w.Write([]byte(`{"allowed":false,"reason":"no_seat","entitlement_ids":[],"limits":{},"stale_if_error":60}`))
			return
		}
		_, _ = w.Write([]byte(`{"allowed":true,"entitlement_ids":["ent_1"],"limits":{"users-api.rows":10,"other.rows":99},"stale_if_error":60}`))
	}))
	defer srv.Close()
	now := time.Now()
	c := newClient(t, srv.URL, func() time.Time { return now })
	ctx := context.Background()
	ask := func(id string) (port.Entitlement, error) {
		return c.CheckEntitlement(ctx, port.EntitlementRequest{Principal: port.Principal{Type: port.PrincipalUser, ID: id, OrgID: "org_1"}, Feature: "export"})
	}

	e, err := ask("usr_1")
	if err != nil || !e.Allowed || e.Limits["rows"] != 10 || len(e.Limits) != 1 {
		t.Fatalf("got %+v %v", e, err)
	}
	e.Limits["rows"] = 1 // 呼び出し元が変えても、控えは変わらない
	if e, err = ask("usr_2"); err != nil || e.Allowed || e.Reason != "no_seat" {
		t.Fatalf("got %+v %v", e, err)
	}

	for _, s := range []int{http.StatusServiceUnavailable, http.StatusTooManyRequests} {
		status = s
		if e, err = ask("usr_1"); err != nil || !e.Allowed || e.Limits["rows"] != 10 {
			t.Errorf("%d: want the previous result: %+v %v", s, e, err)
		}
		if e, err = ask("usr_2"); err != nil || e.Allowed {
			t.Errorf("%d: want the previous denial: %+v %v", s, e, err)
		}
		if _, err = ask("usr_3"); err == nil {
			t.Errorf("%d: no previous result: want an error", s)
		}
	}
	// 設定の誤り（権限が無い・フィーチャーが動いていない）を、前の結果で隠さない。
	for _, s := range []int{http.StatusForbidden, http.StatusNotFound} {
		status = s
		if _, err = ask("usr_1"); err == nil {
			t.Errorf("%d: want an error", s)
		}
	}
	status = http.StatusServiceUnavailable
	now = now.Add(61 * time.Second)
	if _, err = ask("usr_1"); err == nil {
		t.Error("after stale_if_error: want an error")
	}
	status = http.StatusOK
	if _, err = ask("usr_1"); err != nil {
		t.Fatal(err)
	}
	srv.Close() // 接続できない
	if e, err = ask("usr_1"); err != nil || !e.Allowed {
		t.Errorf("connection refused: %+v %v", e, err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err = c.CheckEntitlement(canceled, port.EntitlementRequest{Principal: port.Principal{ID: "usr_1", OrgID: "org_1"}, Feature: "export"}); err == nil {
		t.Error("canceled: want an error")
	}
}
