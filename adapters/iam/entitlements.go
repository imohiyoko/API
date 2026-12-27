package iam

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"time"

	"github.com/imohiyoko/API/port"
)

type entitlementKey struct{ org, user, feature string }

// entitlementCopy は、iam が応えないときに使う前の結果。
type entitlementCopy struct {
	e       port.Entitlement
	expires time.Time
}

type entitlementRequest struct {
	OrgID   string `json:"org_id"`
	UserID  string `json:"user_id"`
	Feature string `json:"feature"`
}

type entitlementResult struct {
	Allowed      bool             `json:"allowed"`
	Reason       string           `json:"reason"`
	Limits       map[string]int64 `json:"limits"`
	StaleIfError int64            `json:"stale_if_error"`
}

// CheckEntitlement は port.Entitlements の実装。iam の entitlements:check（iam の ADR 0131）に、主体の Org と
// `<PermissionCatalog>.<機能>` を渡す。判定は毎回問い合わせ、iam が応えないとき（接続の失敗・429・5xx）だけ、iam が返した
// stale_if_error の秒数まで前の結果を使う。前の結果が無ければエラー。
//
// 前の結果はプロセスの中にだけ持つ。設定の誤り（403・404 など）では使わない。
func (c *Client) CheckEntitlement(ctx context.Context, r port.EntitlementRequest) (port.Entitlement, error) {
	p := r.Principal
	feature := Permission(c.cfg.PermissionCatalog, r.Feature)
	body, err := json.Marshal(entitlementRequest{OrgID: p.OrgID, UserID: p.ID, Feature: feature})
	if err != nil {
		return port.Entitlement{}, err
	}
	key := entitlementKey{p.OrgID, p.ID, feature}
	var res entitlementResult
	if err := c.admin(ctx, "/v1/admin/entitlements:check", body, &res); err != nil {
		// 呼び出し元が切断しただけなら、iam の障害ではない。
		if ctx.Err() == nil && unreachable(err) {
			if e, ok := c.staleEntitlement(key); ok {
				return e, nil
			}
		}
		return port.Entitlement{}, fmt.Errorf("iam: entitlements:check: %w", err)
	}
	e := port.Entitlement{Allowed: res.Allowed, Reason: res.Reason, Limits: map[string]int64{}}
	// 上限の名前も `<接頭辞>.<名前>`。ハンドラーには接頭辞を外して渡す。
	for name, v := range res.Limits {
		if n, ok := strings.CutPrefix(name, c.cfg.PermissionCatalog+"."); ok {
			e.Limits[n] = v
		}
	}
	c.keepEntitlement(key, e, time.Duration(res.StaleIfError)*time.Second)
	e.Limits = maps.Clone(e.Limits)
	return e, nil
}

// unreachable は、iam が応えなかった失敗か（iam が答えて断ったものではない）。
func unreachable(err error) bool {
	var se *statusError
	if errors.As(err, &se) {
		return se.status == http.StatusTooManyRequests || se.status >= 500
	}
	return true
}

func (c *Client) staleEntitlement(k entitlementKey) (port.Entitlement, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s, ok := c.entitlements[k]
	if !ok || !c.cfg.Now().Before(s.expires) {
		return port.Entitlement{}, false
	}
	e := s.e
	e.Limits = maps.Clone(e.Limits)
	return e, true
}

func (c *Client) keepEntitlement(k entitlementKey, e port.Entitlement, ttl time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ttl <= 0 {
		delete(c.entitlements, k)
		return
	}
	if _, ok := c.entitlements[k]; !ok && len(c.entitlements) >= maxCache {
		// 期限が長い（既定24時間）ので、いっぱいなら1件を捨てて新しいものを残す。
		for old := range c.entitlements {
			delete(c.entitlements, old)
			break
		}
	}
	c.entitlements[k] = entitlementCopy{e: e, expires: c.cfg.Now().Add(ttl)}
}
