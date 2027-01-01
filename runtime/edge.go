package runtime

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

// maxEdgeID は操作ログに載せる入口の ID の上限（バイト）。ヘッダーから来るので、長さを信じない。
const maxEdgeID = 256

type edgeIDKey struct{}

// withEdgeID は、口の前段（WAF・CDN・ロードバランサー）が付けた要求の ID を ctx に入れる（ADR 0018）。
// 無い、複数ある、長すぎる、印字できる ASCII でないものは入れない（どれが前段の値か決められない、または記録を壊す）。
func withEdgeID(ctx context.Context, values []string) context.Context {
	if len(values) != 1 {
		return ctx
	}
	id := strings.TrimSpace(values[0])
	if id == "" || len(id) > maxEdgeID || strings.ContainsFunc(id, func(r rune) bool { return r < ' ' || r > '~' }) {
		return ctx
	}
	return context.WithValue(ctx, edgeIDKey{}, id)
}

func edgeID(ctx context.Context) string {
	id, _ := ctx.Value(edgeIDKey{}).(string)
	return id
}

// checkEdgeIDHeader は、ヘッダーの名前として使えないものと、秘密の入るヘッダーを拒む（値をそのまま操作ログに載せるため）。
func checkEdgeIDHeader(name string) error {
	if name == "" {
		return nil
	}
	const symbols = "!#$%&'*+-.^_`|~"
	if strings.ContainsFunc(name, func(r rune) bool {
		return (r < '0' || r > '9') && (r < 'A' || r > 'Z') && (r < 'a' || r > 'z') && !strings.ContainsRune(symbols, r)
	}) {
		return fmt.Errorf("EdgeIDHeader %q is not a header name", name)
	}
	if slices.Contains([]string{"Authorization", "Proxy-Authorization", "Cookie"}, http.CanonicalHeaderKey(name)) {
		return fmt.Errorf("EdgeIDHeader cannot be %s: its value would be written to the audit log", name)
	}
	return nil
}
