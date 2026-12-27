package runtime

import (
	"context"
	"errors"
	"net/netip"

	"github.com/imohiyoko/API/define"
	"github.com/imohiyoko/imohiyoko-go/usage"
)

// UsageOperation は、Config.Usage に数える操作の名前（"<API の名前>/<操作の名前>"。例：crm/deals.list）。
// 1 つの Counter を、同じプロセスの複数の API で使えるように、API の名前を付ける。重要度の表（usage/baseline.Tiers）の鍵にもこれを使う。
func UsageOperation(api, operation string) string { return api + "/" + operation }

type noUsageKey struct{}

// WithoutUsage は、この ctx の呼び出しを Config.Usage に数えないようにする。サービスから別のサービスへ、利用者のトークンのまま
// 渡す呼び出し（その利用者が呼んだのではない）に使う。ctx なので、外からの要求では付けられない。
func WithoutUsage(ctx context.Context) context.Context {
	return context.WithValue(ctx, noUsageKey{}, true)
}

// countUsage は呼び出しを Config.Usage に数える（ADR 0015）。トークンを確かめられた呼び出しだけを数え、プロセス内の呼び出し（Invoke）と
// WithoutUsage を付けた呼び出しは数えない。利用者の側の誤り（4xx に当たるもの）は失敗、サービスの側の失敗（internal・unavailable）は数えない。
func (c *opCall) countUsage(ctx context.Context, t *auditTrail, err error, client, userAgent string) {
	if c.cfg.Usage == nil || t.principal == nil || client == InvokeClient {
		return
	}
	if v, _ := ctx.Value(noUsageKey{}).(bool); v {
		return
	}
	failure := false
	if err != nil {
		var e *define.Error
		if !errors.As(err, &e) || e.Code == define.CodeInternal || e.Code == define.CodeUnavailable {
			return
		}
		failure = true
	}
	addr, _ := netip.ParseAddr(client)
	c.cfg.Usage.Add(ctx, usage.Call{
		Subject:   subjectOf(t.principal),
		ClientID:  t.principal.ClientID,
		Operation: UsageOperation(c.m.APIName(), c.spec.Name),
		UserAgent: userAgent,
		Addr:      addr.Unmap(),
		Failure:   failure,
	})
}
