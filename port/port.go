// Package port は外部依存（認証・認可）のポートを置く（ADR 0004）。実装は adapters/ に置き、コアは adapters を import しない。
package port

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"
)

// 主体の種類。iam の principal_type と同じ。
const (
	PrincipalUser           = "user"
	PrincipalServiceAccount = "service_account"
)

// Principal は認証済みの呼び出し元。
type Principal struct {
	Type string
	// ID は主体の公開 ID（iam の sub）。
	ID string
	// OrgID は主体の Org（iam の org_id）。無ければ空。
	OrgID string
	// SID はログインの系列（iam の sid）。無ければ空。
	SID string
	// ClientID はトークンを受け取った連携先（イントロスペクションの client_id）。呼び出しのまとめに使う。無ければ空。
	ClientID string
	// AAL は、ログインの強さ（NIST SP 800-63B の AAL。1〜3。イントロスペクションの aal）。分からなければ 0。
	AAL int
	// Audiences はトークンの対象（イントロスペクションの aud）。公開範囲の Resource と照らす（design.md 6.1）。
	Audiences []string
	// Scopes はトークンのスコープ。
	Scopes []string
	// Actor は、主体の代わりに呼んだ行為者（イントロスペクションの act。RFC 8693）。主体が自分で呼んだなら nil。
	Actor *Actor
	// Impersonation は、運営者が主体になりすました呼び出し（代理ログイン）か。運営者は Actor。主体の委任ではないので、
	// 危ない操作や項目を止める判断に使う。
	Impersonation bool
	// ImpersonationRequest は、なりすましを許した依頼の ID（iam の impersonation_request）。
	ImpersonationRequest string
	// Token は認証に使ったトークン。認可で iam に認証の文脈を組み立てさせるために渡す（design.md 6章）。ログに出さない。
	Token string `json:"-"`
}

// Actor は主体の代わりに呼んだ行為者。
type Actor struct {
	// ID は行為者の公開 ID。サービスなら連携先の client_id（cli_…）、人ならユーザーの公開 ID。
	ID string
	// ClientID は、行為者が人のときに使った連携先。無ければ空。
	ClientID string
	// Actor は、その前の行為者（サービスを順に経由したとき）。無ければ nil。
	Actor *Actor
}

// String は行為者を、今のものから順に > でつないで返す。
func (a *Actor) String() string {
	if a == nil {
		return ""
	}
	if a.Actor == nil {
		return a.ID
	}
	return a.ID + ">" + a.Actor.String()
}

// String は Token を伏せた表現を返す（%v や %+v でトークンを出さない）。
func (p Principal) String() string {
	return fmt.Sprintf("{Type:%s ID:%s OrgID:%s SID:%s Actor:%s Impersonation:%t}", p.Type, p.ID, p.OrgID, p.SID, p.Actor, p.Impersonation)
}

// LogValue は slog に Token を出さない。
func (p Principal) LogValue() slog.Value {
	attrs := []slog.Attr{
		slog.String("type", p.Type), slog.String("id", p.ID),
		slog.String("org_id", p.OrgID), slog.String("sid", p.SID),
	}
	if p.Actor != nil {
		attrs = append(attrs, slog.String("actor", p.Actor.String()))
	}
	if p.Impersonation {
		attrs = append(attrs, slog.Bool("impersonation", true), slog.String("impersonation_request", p.ImpersonationRequest))
	}
	return slog.GroupValue(attrs...)
}

// ErrUnauthenticated は、認証情報が無い・使えないことを表す。
var ErrUnauthenticated = errors.New("unauthenticated")

// Authenticator はトークン（Bearer）を確かめる。使えなければ ErrUnauthenticated。
type Authenticator interface {
	Authenticate(ctx context.Context, token string) (Principal, error)
}

// CheckRequest は認可の判定の要求（iam の check(principal, action, resource, context)）。
type CheckRequest struct {
	Principal    Principal
	Action       string
	ResourceType string
	ResourceID   string
}

// Decision は判定の結果。
type Decision struct {
	Allowed bool
	// Reasons は拒否の理由のコード。
	Reasons []string
	// StepUp は、権限はあるが認証が足りずに拒んだときの、必要な認証。やり直しても通らない拒否では nil。
	StepUp *StepUp
}

// StepUp は、操作を通すのに必要な認証（RFC 9470）。求めないものは空か 0。
type StepUp struct {
	// ACRValues は求める acr の値（空白区切り）。
	ACRValues string
	// MaxAge は求める認証からの経過の上限。
	MaxAge time.Duration
}

// Authorizer は認可を判定する。
type Authorizer interface {
	Check(ctx context.Context, req CheckRequest) (Decision, error)
}

// CheckItem は、まとめて判定するときの1件。主体は全件で共通。
type CheckItem struct {
	Action       string
	ResourceType string
	ResourceID   string
}

// BatchAuthorizer は、同じ主体の複数の判定をまとめて行える Authorizer。
type BatchAuthorizer interface {
	Authorizer
	// BatchCheck は items と同じ順・同じ件数の結果を返す。1件でも判定できなければエラーにする。
	BatchCheck(ctx context.Context, p Principal, items []CheckItem) ([]Decision, error)
}

// BatchCheck は、a が BatchAuthorizer ならまとめて、そうでなければ1件ずつ判定する。結果の件数が合わなければエラー。
func BatchCheck(ctx context.Context, a Authorizer, p Principal, items []CheckItem) ([]Decision, error) {
	if len(items) == 0 {
		return nil, nil
	}
	if b, ok := a.(BatchAuthorizer); ok {
		ds, err := b.BatchCheck(ctx, p, items)
		if err != nil {
			return nil, err
		}
		if len(ds) != len(items) {
			return nil, fmt.Errorf("batch check: %d results for %d checks", len(ds), len(items))
		}
		return ds, nil
	}
	ds := make([]Decision, len(items))
	for i, it := range items {
		d, err := a.Check(ctx, CheckRequest{Principal: p, Action: it.Action, ResourceType: it.ResourceType, ResourceID: it.ResourceID})
		if err != nil {
			return nil, err
		}
		ds[i] = d
	}
	return ds, nil
}

// EntitlementRequest は、主体の Org の契約で機能を使えるかの問い合わせ。
type EntitlementRequest struct {
	// Principal は OrgID のある主体。
	Principal Principal
	// Feature は define.Feature の機能の名前（接頭辞なし）。
	Feature string
}

// Entitlement は、契約（プランとシート）の判定の結果。
type Entitlement struct {
	Allowed bool
	// Reason は拒否の理由のコード（not_in_plan・payment_required・no_seat など）。どの公開範囲でも見せるので、本人が直せるものだけにする。
	Reason string
	// Limits は、いまの主体が使える数の上限（名前 → 値）。
	Limits map[string]int64
}

// Entitlements は、Org がその機能を契約しているか・その人にシートがあるかを判定する。権限（Authorizer）とは別に、両方が許すときだけ通す。
type Entitlements interface {
	CheckEntitlement(ctx context.Context, req EntitlementRequest) (Entitlement, error)
}

// RateLimiter はレートリミットを数える。既定は runtime のプロセス内の実装。複数のプロセスで数えるなら、共有の保存先の実装を渡す。
type RateLimiter interface {
	// Allow は key の呼び出しを1回数え、許すか、許さないならもう一度呼べるまでの時間を返す。
	Allow(ctx context.Context, key string, limit Rate) (allowed bool, retryAfter time.Duration, err error)
}

// Rate は期間あたりの回数。
type Rate struct {
	Requests int
	Per      time.Duration
}
