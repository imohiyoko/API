package runtime

import (
	"context"
	"errors"

	"github.com/imohiyoko/API/define"
	"github.com/imohiyoko/API/manifest"
	"github.com/imohiyoko/API/port"
	"github.com/imohiyoko/imohiyoko-go/audit"
	"github.com/imohiyoko/imohiyoko-go/trace"
)

// maxResourceID は操作ログに載せる対象の ID の上限（バイト）。入力から来るので、長さを信じない。
const maxResourceID = 256

// auditTrail は、1回の呼び出しの操作ログ（ADR 0011）に載せるもの。run が分かった順に埋める。
type auditTrail struct {
	principal *port.Principal // 確かめたトークンの主体。この口で受けない主体でも、だれが試したかを残す
	in        any             // 検証済みの入力
	decoded   bool
}

// routine は、いつもの読み取り（成功した Query で、define.Audit を付けていないもの）か。操作ログには残し、SIEM に送る所で
// 減らせるように印を付ける（ADR 0019）。
func (c *opCall) routine(err error) bool {
	return err == nil && c.spec.Kind == manifest.KindQuery && c.spec.Audit == nil
}

// record は呼び出しの結果を、成功した読み取りも含めて、操作ログに1件出す。出せなかったときは、Config.AuditRequired なら結果の代わりに internal を返す。
func (c *opCall) record(ctx context.Context, t *auditTrail, err error) error {
	if c.cfg.Audit == nil {
		return err
	}
	e := audit.Event{Type: c.spec.Name, Result: audit.Success, Subject: subjectOf(t.principal), Details: map[string]any{"audience": c.aud}}
	if err != nil {
		e.Result = audit.Failure
		code := define.CodeInternal
		var de *define.Error
		if errors.As(err, &de) {
			code, e.Reasons = de.Code, de.Reasons
		}
		e.Details["code"] = string(code)
	}
	if c.routine(err) {
		e.Details["routine"] = true
	}
	if id := edgeID(ctx); id != "" {
		e.Details["edge_request_id"] = id
	}
	if t.decoded {
		c.addInput(&e, t.in)
	}
	// 呼び出し元が切断しても残す。
	if werr := c.cfg.Audit.Record(context.WithoutCancel(ctx), e); werr != nil {
		c.cfg.Logger.Error("api audit log failed", "operation", c.spec.Name, "error", werr)
		if c.cfg.AuditRequired {
			return &define.Error{Code: define.CodeInternal, Message: "the audit log is not available", Reasons: []string{"audit_failed"}}
		}
	}
	return err
}

// addInput は、認可の対象の ID と、define.Audit で選んだフィールドだけを載せる。ほかの入力と、出力は載せない。
func (c *opCall) addInput(e *audit.Event, in any) {
	if a := c.spec.Authz; a != nil && a.ResourceType != "" {
		e.Resource = &audit.Resource{Type: a.ResourceType}
		if a.ResourceField != "" {
			id := c.op.ResourceID(in, a.ResourceField)
			if len(id) > maxResourceID {
				id = id[:maxResourceID]
			}
			e.Resource.ID = id
		}
	}
	if c.spec.Audit == nil || len(c.spec.Audit.Fields) == 0 {
		return
	}
	enc, err := define.Encode(in, func(min string) bool { return c.m.Visible(min, c.aud) })
	all, ok := enc.(map[string]any)
	if err != nil || !ok {
		c.cfg.Logger.Error("api audit input", "operation", c.spec.Name, "error", err)
		return
	}
	picked := map[string]any{}
	for _, f := range c.spec.Audit.Fields {
		if v, ok := all[f]; ok && v != nil {
			picked[f] = v
		}
	}
	e.Details["input"] = picked
}

// subjectOf は主体を操作ログの形にする。nil なら匿名。
func subjectOf(p *port.Principal) audit.Subject {
	if p == nil {
		return audit.Subject{Actor: audit.Actor{Type: audit.ActorAnonymous}}
	}
	return audit.Subject{Actor: audit.Actor{Type: p.Type, ID: p.ID}, OrgID: p.OrgID, SID: p.SID, Act: actOf(p.Actor),
		Impersonation: p.Impersonation, ImpersonationRequest: p.ImpersonationRequest}
}

func actOf(a *port.Actor) *audit.Act {
	if a == nil {
		return nil
	}
	return &audit.Act{Sub: a.ID, ClientID: a.ClientID, Act: actOf(a.Actor)}
}

// WithTraceparent は、要求の traceparent（W3C Trace Context）の trace-id を ctx に入れる。プロトコルの口が呼ぶ。
// 無いか形が合わなければ何もせず、run が新しく作る。
func WithTraceparent(ctx context.Context, traceparent string) context.Context {
	if id, ok := trace.Parse(traceparent); ok {
		return trace.WithID(ctx, id)
	}
	return ctx
}
