package define

import (
	"context"
	"maps"

	"github.com/imohiyoko/API/port"
)

type principalKey struct{}

// WithPrincipal は ctx に認証済みの主体を入れる。runtime が使う。
func WithPrincipal(ctx context.Context, p port.Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

// PrincipalFrom はハンドラーの中で、認証済みの主体を返す。Anonymous の操作で認証が無ければ false。
func PrincipalFrom(ctx context.Context) (port.Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(port.Principal)
	return p, ok
}

// WithoutPrincipal は ctx から主体を外す。トークンの無い呼び出しで、呼び出し元（Invoke を呼んだ操作など）の主体を引き継がないよう runtime が使う。
func WithoutPrincipal(ctx context.Context) context.Context {
	return context.WithValue(ctx, principalKey{}, nil)
}

type limitsKey struct{}

// WithLimits は ctx に、契約の数の上限を入れる。runtime が使う。
func WithLimits(ctx context.Context, limits map[string]int64) context.Context {
	return context.WithValue(ctx, limitsKey{}, limits)
}

// LimitFrom は、Feature を付けた操作のハンドラーの中で、主体の Org の契約の数の上限を返す。その名前の上限が契約に無ければ false。
// 今の数と比べるのはハンドラーで行う。false を「上限なし」と見なすかは、サービスごとに決める。
func LimitFrom(ctx context.Context, name string) (int64, bool) {
	m, _ := ctx.Value(limitsKey{}).(map[string]int64)
	v, ok := m[name]
	return v, ok
}

// LimitsFrom は、LimitFrom で読める上限のすべて。無ければ空。
func LimitsFrom(ctx context.Context) map[string]int64 {
	m, _ := ctx.Value(limitsKey{}).(map[string]int64)
	return maps.Clone(m)
}

type audienceKey struct{}

// WithAudience は ctx に要求を受けた公開範囲を入れる。runtime が使う。
func WithAudience(ctx context.Context, audience string) context.Context {
	return context.WithValue(ctx, audienceKey{}, audience)
}

// AudienceFrom はハンドラーの中で、要求を受けた公開範囲を返す。
func AudienceFrom(ctx context.Context) string {
	a, _ := ctx.Value(audienceKey{}).(string)
	return a
}
