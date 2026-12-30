package runtime

import (
	"context"
	"strconv"

	"github.com/imohiyoko/API/define"
	"github.com/imohiyoko/API/manifest"
	"github.com/imohiyoko/API/port"
)

// authorize は操作の認可（Authz）を判定し、主体に見せない出力のフィールドの権限を返す。
//
// フィールドの権限は、操作の認可と一緒にハンドラーの前で判定する。後で判定すると、変更を済ませた Command が、判定の失敗で
// unavailable になってしまう。iam への問い合わせも1回で済む。
func (c *opCall) authorize(ctx context.Context, principal *port.Principal, in any) (withheld map[string]bool, err error) {
	if principal == nil {
		// Anonymous の操作のトークンの無い呼び出し。権限の要るフィールドはどれも見せない。
		return c.withheld(nil), nil
	}
	var items []port.CheckItem
	a := c.spec.Authz
	if a != nil {
		item := port.CheckItem{Action: a.Action, ResourceType: a.ResourceType}
		if a.ResourceField != "" {
			item.ResourceID = c.op.ResourceID(in, a.ResourceField)
		}
		if len(c.fieldActions) == 0 {
			d, err := c.cfg.Authorizer.Check(ctx, port.CheckRequest{Principal: *principal, Action: item.Action, ResourceType: item.ResourceType, ResourceID: item.ResourceID})
			if err != nil {
				return nil, c.unavailable("authorize", err)
			}
			return nil, denied(d)
		}
		items = append(items, item)
	}
	for _, f := range c.fieldActions {
		items = append(items, port.CheckItem{Action: f})
	}
	ds, err := port.BatchCheck(ctx, c.cfg.Authorizer, *principal, items)
	if err != nil {
		return nil, c.unavailable("authorize", err)
	}
	if a != nil {
		if err := denied(ds[0]); err != nil {
			return nil, err
		}
		ds = ds[1:]
	}
	return c.withheld(ds), nil
}

// denied は、拒否ならそのエラー（define.Denied）。
func denied(d port.Decision) error {
	if d.Allowed {
		return nil
	}
	return define.Denied(d)
}

// withheld は、許されなかったフィールドの権限。ds は fieldActions と同じ順。nil ならすべて許されなかったものとする。
func (c *opCall) withheld(ds []port.Decision) map[string]bool {
	out := map[string]bool{}
	for i, a := range c.fieldActions {
		if ds == nil || !ds[i].Allowed {
			out[a] = true
		}
	}
	return out
}

// entitled は、主体の Org の契約で操作の機能を使えるかを確かめ、数の上限を返す。
func (c *opCall) entitled(ctx context.Context, p port.Principal) (map[string]int64, error) {
	deny := func(reason string) error {
		return &define.Error{Code: define.CodePermissionDenied, Reasons: []string{reason}, ShowReasons: true}
	}
	if p.OrgID == "" {
		return nil, deny("org_required")
	}
	e, err := c.cfg.Entitlements.CheckEntitlement(ctx, port.EntitlementRequest{Principal: p, Feature: c.spec.Feature})
	if err != nil {
		return nil, c.unavailable("entitlement", err)
	}
	if !e.Allowed {
		if e.Reason == "" {
			e.Reason = "not_entitled"
		}
		return nil, deny(e.Reason)
	}
	return e.Limits, nil
}

// strongEnough は、ユーザーのログインの強さが、操作（define.MinAAL）と口（AudienceConfig.MinAAL）の高い方に足りるかを確かめる。
// 認可と契約の後に見るのは、強くログインし直しても使えない人に、やり直しを求めないため。強さが分からなければ足りないとする。
func (c *opCall) strongEnough(p *port.Principal) error {
	need := c.ac.MinAAL
	if c.spec.MinAAL != nil {
		need = max(need, *c.spec.MinAAL)
	}
	if p == nil || p.Type != port.PrincipalUser || p.AAL >= need {
		return nil
	}
	return &define.Error{Code: define.CodeInsufficientAuthentication, Reasons: []string{"aal"},
		StepUp: &port.StepUp{ACRValues: "urn:iam:aal" + strconv.Itoa(need)}}
}

// withhold は、define.Encode の結果から、denied の権限が要るフィールドを落とす。型はマニフェストの出力から取るので、
// Go の定義にもサイドカーの本体の出力にも同じに効く。
func withhold(v any, s manifest.Schema, denied map[string]bool) {
	switch v := v.(type) {
	case map[string]any:
		for _, f := range s.Fields {
			if denied[f.Authz] {
				delete(v, f.Name)
				continue
			}
			withhold(v[f.Name], f.Schema, denied)
		}
	case []any:
		if s.Items == nil {
			return
		}
		for _, e := range v {
			withhold(e, *s.Items, denied)
		}
	}
}

// handlerAuthorizer は、ハンドラーの中の判定（define.Can など）に渡す Authorizer。失敗を Logger に残し、unavailable にする。
type handlerAuthorizer struct{ c *opCall }

func (h handlerAuthorizer) Check(ctx context.Context, r port.CheckRequest) (port.Decision, error) {
	d, err := h.c.cfg.Authorizer.Check(ctx, r)
	if err != nil {
		return port.Decision{}, h.c.unavailable("authorize", err)
	}
	return d, nil
}

func (h handlerAuthorizer) BatchCheck(ctx context.Context, p port.Principal, items []port.CheckItem) ([]port.Decision, error) {
	ds, err := port.BatchCheck(ctx, h.c.cfg.Authorizer, p, items)
	if err != nil {
		return nil, h.c.unavailable("authorize", err)
	}
	return ds, nil
}
