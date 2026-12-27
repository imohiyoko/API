package define

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/imohiyoko/API/port"
)

type authorizerKey struct{}

type boundAuthorizer struct {
	port.Authorizer
	actions []string
}

// WithAuthorizer は、ハンドラーの中の判定（Can・CanAll・Require）が使う Authorizer を ctx に入れる。runtime が使う。
// actions は、判定してよい権限（操作の Authz・Checks・出力のフィールドの authz）。ハンドラーだけを呼ぶテストでも使える。
func WithAuthorizer(ctx context.Context, a port.Authorizer, actions ...string) context.Context {
	return context.WithValue(ctx, authorizerKey{}, boundAuthorizer{a, actions})
}

// On は、判定の対象のリソース（種類と ID）。
func On(typ, id string) port.CheckItem { return port.CheckItem{ResourceType: typ, ResourceID: id} }

// Can は、いまの主体が action を行えるか。対象があれば On で1つだけ渡す（例：Can(ctx, "deals:edit", On("deal", d.ID))）。
//
// 主体と Org は要求のものを使い、引数では渡せない。主体が無ければ（Anonymous の操作のトークンの無い呼び出し）false。
// 判定できなければ false とエラー（unavailable）を返すので、そのエラーをハンドラーからそのまま返す。
// action は操作の Checks で宣言しておく。複数を判定するときは、問い合わせが1回になる CanAll を使う。
func Can(ctx context.Context, action string, on ...port.CheckItem) (bool, error) {
	d, _, err := decide(ctx, action, on)
	return d.Allowed, err
}

// Require は Can と同じ判定をし、許されなければ permission_denied（主体が無ければ unauthenticated、認証をやり直せば
// 通るなら insufficient_user_authentication）のエラーを返す。
func Require(ctx context.Context, action string, on ...port.CheckItem) error {
	d, anonymous, err := decide(ctx, action, on)
	switch {
	case err != nil:
		return err
	case d.Allowed:
		return nil
	case anonymous:
		return &Error{Code: CodeUnauthenticated}
	}
	return Denied(d)
}

// CanAll は、いまの主体が action を行えるかを、対象ごとに返す（on と同じ順）。一覧の行の絞り込みや、行ごとの「編集できるか」に使う。
// iam への問い合わせは、上限の件数（既定100）ごとに1回になる。1件でも判定できなければ、全体を nil とエラー（unavailable）にする。
func CanAll(ctx context.Context, action string, on []port.CheckItem) ([]bool, error) {
	items := make([]port.CheckItem, len(on))
	for i, o := range on {
		items[i] = port.CheckItem{Action: action, ResourceType: o.ResourceType, ResourceID: o.ResourceID}
	}
	ds, _, err := decideAll(ctx, action, items)
	if err != nil {
		return nil, err
	}
	out := make([]bool, len(ds))
	for i, d := range ds {
		out[i] = d.Allowed
	}
	return out, nil
}

// Filter は、いまの主体が action を行える行だけを、順を保って返す。on は行の対象（例：func(d Deal) port.CheckItem { return On("deal", d.ID) }）。
func Filter[T any](ctx context.Context, action string, rows []T, on func(T) port.CheckItem) ([]T, error) {
	items := make([]port.CheckItem, len(rows))
	for i, r := range rows {
		items[i] = on(r)
	}
	oks, err := CanAll(ctx, action, items)
	if err != nil {
		return nil, err
	}
	out := []T{}
	for i, r := range rows {
		if oks[i] {
			out = append(out, r)
		}
	}
	return out, nil
}

func decide(ctx context.Context, action string, on []port.CheckItem) (d port.Decision, anonymous bool, err error) {
	if len(on) > 1 {
		return d, false, errors.New("define: give at most one resource (use CanAll for many)")
	}
	item := port.CheckItem{Action: action}
	if len(on) == 1 {
		item.ResourceType, item.ResourceID = on[0].ResourceType, on[0].ResourceID
	}
	ds, anonymous, err := decideAll(ctx, action, []port.CheckItem{item})
	if err != nil {
		return d, false, err
	}
	return ds[0], anonymous, nil
}

// decideAll は判定の本体。同じ項目は1度だけ聞く。
func decideAll(ctx context.Context, action string, items []port.CheckItem) (ds []port.Decision, anonymous bool, err error) {
	a, ok := ctx.Value(authorizerKey{}).(boundAuthorizer)
	if !ok {
		return nil, false, errors.New("define: no authorizer in the context (use the handler's context)")
	}
	if !slices.Contains(a.actions, action) {
		return nil, false, fmt.Errorf("define: action %q is not declared (add define.Checks(%q) to the operation)", action, action)
	}
	p, ok := PrincipalFrom(ctx)
	if !ok {
		return make([]port.Decision, len(items)), true, nil
	}
	at := make(map[port.CheckItem]int, len(items))
	var ask []port.CheckItem
	for _, it := range items {
		if _, ok := at[it]; !ok {
			at[it] = len(ask)
			ask = append(ask, it)
		}
	}
	res, err := port.BatchCheck(ctx, a.Authorizer, p, ask)
	if err != nil {
		var e *Error
		if !errors.As(err, &e) {
			// エラーの中身は、公開範囲に見せるかもしれないので載せない。
			err = Errorf(CodeUnavailable, "authorize failed")
		}
		return nil, false, err
	}
	ds = make([]port.Decision, len(items))
	for i, it := range items {
		ds[i] = res[at[it]]
	}
	return ds, false, nil
}
