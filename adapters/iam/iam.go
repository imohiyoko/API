// Package iam は imohiyoko/iam を使う認証・認可の実装（design.md 6章、ADR 0004）。
//
// 認証はイントロスペクション（POST /oauth2/introspect、RFC 7662）。受けるのは次の2つ。
//   - iam が OIDC の連携先に発行したユーザーのアクセストークン（atk_…）
//   - サービスアカウントが client credentials（POST /v1/admin/token）で、iam に登録したリソースに向けて取ったトークン
//     （sat_…、iam の ADR 0112）。管理 API 向けのトークンは iam が active: false を返す。API キー（sac_…）は、iam の
//     フィーチャー api_key_introspection で確かめられても（token_type: api_key）、向け先を持たないので受けない
//
// DPoP・mTLS に結び付けたトークン（cnf のあるもの）は、結び付けを確かめられないので受けない。
//
// 認可は管理 API の POST /v1/admin/authz:check。ユーザーもサービスアカウントも、主体の種類（principal_type）とアクセストークンを
// 渡し、ロールの付与・Org の範囲・認証の文脈は iam が決める（サービスアカウントは imohiyoko/iam#152）。サービスアカウントの
// トークンにスコープがあれば、そのスコープに操作の Authz（例：users:read）が無い呼び出しは iam を呼ばずに拒む（scope_missing）。
package iam

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/imohiyoko/API/port"
)

// Config は iam への接続の設定。
type Config struct {
	// PublicURL は iam の公開 API の URL（イントロスペクションを呼ぶ）。例：https://iam.example.com
	PublicURL string
	// AdminURL は iam の管理 API の URL（authz:check を呼ぶ）。例：https://iam-admin.internal:8081
	AdminURL string
	// ClientID・ClientSecret は、イントロスペクションを呼ぶ機密の連携先の認証情報（client_secret_basic）。
	ClientID     string
	ClientSecret string
	// AdminToken は、権限 authz:check を持つサービスアカウントの API キーかアクセストークン。AdminTokenSource があれば要らない。
	AdminToken string
	// AdminTokenSource は、AdminToken の代わりに使うトークンの取得元（Resource は空にする）。期限の無い API キーを置かずに済む。
	AdminTokenSource *TokenSource
	// PermissionCatalog は、この API の操作を載せた iam の権限のカタログの接頭辞（例：users-api。iam の ADR 0121）。必須。
	// authz:check には `<接頭辞>.<操作の Authz>`（例：users-api.users:read）を渡す。iam 自身の権限（users:read など）とは
	// 字面で分かれ、iam のロールにもこの名前で入れる。カタログの中身は `api iam-catalog` でマニフェストから書き出せる。
	// AdminToken には、realm 全体ではなくこのカタログの authz:check だけを渡せばよい。
	// トークンのスコープ（リソースごとに iam に登録する OAuth のスコープ）は接頭辞を付けずに比べる。
	PermissionCatalog string
	// CacheTTL はイントロスペクションの結果を持つ時間。iam の session.validity_max_delay（既定30秒）以下にする。0 なら30秒。
	CacheTTL time.Duration
	// BatchMax は、authz:batch-check の1回の件数。iam の authz.batch_check_max（既定100）以下にする。0 なら100。
	BatchMax   int
	HTTPClient *http.Client
	// Now は時刻（テスト用）。nil なら time.Now。
	Now func() time.Time

	// adminClientID・adminClientSecret は ConfigFromEnv が入れる。New が AdminTokenSource にする。
	adminClientID, adminClientSecret string
}

// ConfigFromEnv は環境変数から設定を読む（例のサーバーと `api sidecar` が使う）。IAM_PUBLIC_URL が無ければ false。
//
//	IAM_PUBLIC_URL・IAM_ADMIN_URL・IAM_CLIENT_ID・IAM_CLIENT_SECRET・IAM_ADMIN_TOKEN・IAM_PERMISSION_CATALOG
//
// IAM_ADMIN_TOKEN の代わりに、IAM_ADMIN_CLIENT_ID・IAM_ADMIN_CLIENT_SECRET（サービスアカウントの ID と client_secret）を渡せば、
// トークンを取り直しながら使う。片方だけなら New がエラーにする。
func ConfigFromEnv() (Config, bool) {
	url := os.Getenv("IAM_PUBLIC_URL")
	if url == "" {
		return Config{}, false
	}
	c := Config{
		PublicURL:         url,
		AdminURL:          os.Getenv("IAM_ADMIN_URL"),
		ClientID:          os.Getenv("IAM_CLIENT_ID"),
		ClientSecret:      os.Getenv("IAM_CLIENT_SECRET"),
		AdminToken:        os.Getenv("IAM_ADMIN_TOKEN"),
		PermissionCatalog: os.Getenv("IAM_PERMISSION_CATALOG"),
	}
	c.adminClientID, c.adminClientSecret = os.Getenv("IAM_ADMIN_CLIENT_ID"), os.Getenv("IAM_ADMIN_CLIENT_SECRET")
	return c, true
}

// ResourceFromEnv は公開範囲の口が受けるトークンの対象（IAM_RESOURCE_<公開範囲の大文字>）。無ければ空。
func ResourceFromEnv(audience string) string {
	return os.Getenv("IAM_RESOURCE_" + strings.ToUpper(audience))
}

// DelegatedUsersFromEnv は、公開範囲の口で、サービスが代わりに呼んだユーザー（runtime.AudienceConfig.DelegatedUsers）も受けるか。
// IAM_DELEGATED_USERS に公開範囲をコンマ区切りで並べる（例：internal）。
func DelegatedUsersFromEnv(audience string) bool {
	for a := range strings.SplitSeq(os.Getenv("IAM_DELEGATED_USERS"), ",") {
		if strings.TrimSpace(a) == audience {
			return true
		}
	}
	return false
}

// maxCache はイントロスペクションの結果を持つ件数の上限。超えたら期限切れを捨て、それでも多ければ持たない。
const maxCache = 10000

// Client は port.Authenticator・port.BatchAuthorizer・port.Entitlements を実装する。
type Client struct {
	cfg   Config
	mu    sync.Mutex
	cache map[[32]byte]cached
	// entitlements は、契約の判定の前の結果（iam が応えないときに使う）。
	entitlements map[entitlementKey]entitlementCopy
}

type cached struct {
	p       port.Principal
	active  bool
	expires time.Time
}

// New は Client を作る。
func New(cfg Config) (*Client, error) {
	if cfg.AdminTokenSource == nil && (cfg.adminClientID != "" || cfg.adminClientSecret != "") {
		src, err := NewTokenSource(TokenSourceConfig{AdminURL: cfg.AdminURL, ClientID: cfg.adminClientID, ClientSecret: cfg.adminClientSecret,
			HTTPClient: cfg.HTTPClient, Now: cfg.Now})
		if err != nil {
			return nil, err
		}
		cfg.AdminTokenSource = src
	}
	if cfg.PublicURL == "" || cfg.AdminURL == "" || cfg.ClientID == "" || cfg.ClientSecret == "" || cfg.PermissionCatalog == "" {
		return nil, errors.New("iam: PublicURL, AdminURL, ClientID, ClientSecret and PermissionCatalog are required")
	}
	if (cfg.AdminToken == "") == (cfg.AdminTokenSource == nil) {
		return nil, errors.New("iam: give either AdminToken or AdminTokenSource")
	}
	if !ValidCatalogPrefix(cfg.PermissionCatalog) {
		return nil, fmt.Errorf("iam: PermissionCatalog %q: use 1-32 lowercase letters, digits and -, starting with a letter", cfg.PermissionCatalog)
	}
	if cfg.CacheTTL == 0 {
		cfg.CacheTTL = 30 * time.Second
	}
	if cfg.BatchMax < 0 {
		return nil, errors.New("iam: BatchMax must not be negative")
	}
	if cfg.BatchMax == 0 {
		cfg.BatchMax = 100
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 5 * time.Second}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Client{cfg: cfg, cache: map[[32]byte]cached{}, entitlements: map[entitlementKey]entitlementCopy{}}, nil
}

// serviceAccountPrefix は iam のサービスアカウントの ID の接頭辞。
const serviceAccountPrefix = "sva_"

// introspection は RFC 7662 の応答のうち使うもの。
type introspection struct {
	Active   bool   `json:"active"`
	Sub      string `json:"sub"`
	ClientID string `json:"client_id"`
	// PrincipalType は sub の主体の種類（user か service_account。iam の ADR 0120）。古い iam では無い。
	PrincipalType string          `json:"principal_type"`
	OrgID         string          `json:"org_id"`
	SID           string          `json:"sid"`
	AAL           int             `json:"aal"` // ログインの強さ（iam の ADR 0165）。フィーチャー acr がオフなら無い
	TokenType     string          `json:"token_type"`
	Exp           int64           `json:"exp"`
	Scope         string          `json:"scope"`
	Aud           audience        `json:"aud"`
	Cnf           json.RawMessage `json:"cnf"`
	// Act は行為者（RFC 8693 4.1）、Impersonation は運営者のなりすまし（iam の ADR 0099・0135）。
	Act                  json.RawMessage `json:"act"`
	Impersonation        bool            `json:"impersonation"`
	ImpersonationRequest string          `json:"impersonation_request"`
}

// actClaim は act の1段。
type actClaim struct {
	Sub      string    `json:"sub"`
	ClientID string    `json:"client_id"`
	Act      *actClaim `json:"act"`
}

// actor は act を行為者にする。どの段にも sub が要る。
func (a *actClaim) actor() (*port.Actor, bool) {
	if a == nil {
		return nil, true
	}
	prev, ok := a.Act.actor()
	if !ok || a.Sub == "" {
		return nil, false
	}
	return &port.Actor{ID: a.Sub, ClientID: a.ClientID, Actor: prev}, true
}

// audience は aud（RFC 7662 では文字列か文字列の配列）。
type audience []string

func (a *audience) UnmarshalJSON(b []byte) error {
	var one string
	if err := json.Unmarshal(b, &one); err == nil {
		*a = audience{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(b, &many); err != nil {
		return err
	}
	*a = many
	return nil
}

// principal は応答を主体にする。受けないトークンなら ok が偽。
func (r introspection) principal(token string) (p port.Principal, ok bool) {
	// アクセストークンだけを受ける（リフレッシュトークン・Personal Access Token は API の認証情報にしない）。
	if !r.Active || r.Sub == "" || (r.TokenType != "" && r.TokenType != "access_token") {
		return p, false
	}
	// 結び付けたトークンは、同じ鍵の証明（DPoP）か証明書を確かめないと盗んだ者にも使える。確かめられないので拒む。
	if len(r.Cnf) > 0 && string(r.Cnf) != "null" {
		return p, false
	}
	p = port.Principal{Type: port.PrincipalUser, ID: r.Sub, OrgID: r.OrgID, SID: r.SID, ClientID: r.ClientID, AAL: r.AAL, Token: token,
		Audiences: []string(r.Aud), Scopes: strings.Fields(r.Scope)}
	sa := strings.HasPrefix(r.Sub, serviceAccountPrefix)
	switch r.PrincipalType {
	case "":
	case port.PrincipalUser, port.PrincipalServiceAccount:
		// 種類と ID の接頭辞が食い違うものは受けない。
		if sa != (r.PrincipalType == port.PrincipalServiceAccount) {
			return port.Principal{}, false
		}
	default:
		return port.Principal{}, false
	}
	if sa {
		// サービスアカウントのトークンは client_id と sub がどちらもサービスアカウントの ID。所属の Org があれば org_id（iam#190）。
		if r.ClientID != r.Sub {
			return port.Principal{}, false
		}
		p.Type = port.PrincipalServiceAccount
		p.SID, p.AAL = "", 0
	}
	// act の形の誤りは、応答全体の誤り（iam の障害）ではなく、このトークンを受けない理由にする。
	var act *actClaim
	if len(r.Act) > 0 && json.Unmarshal(r.Act, &act) != nil {
		return port.Principal{}, false
	}
	actor, ok := act.actor()
	// 行為者を読めないトークンや、行為者の無いなりすましは、本人の操作と取り違えるので受けない。
	if !ok || (r.Impersonation && actor == nil) {
		return port.Principal{}, false
	}
	p.Actor, p.Impersonation, p.ImpersonationRequest = actor, r.Impersonation, r.ImpersonationRequest
	return p, true
}

// Authenticate は port.Authenticator の実装。
func (c *Client) Authenticate(ctx context.Context, token string) (port.Principal, error) {
	key := sha256.Sum256([]byte(token))
	now := c.cfg.Now()
	c.mu.Lock()
	if e, ok := c.cache[key]; ok && now.Before(e.expires) {
		c.mu.Unlock()
		if !e.active {
			return port.Principal{}, port.ErrUnauthenticated
		}
		return e.p, nil
	}
	c.mu.Unlock()

	form := url.Values{"token": {token}, "token_type_hint": {"access_token"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.cfg.PublicURL, "/")+"/oauth2/introspect", strings.NewReader(form.Encode()))
	if err != nil {
		return port.Principal{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.SetBasicAuth(url.QueryEscape(c.cfg.ClientID), url.QueryEscape(c.cfg.ClientSecret))
	var res introspection
	if err := c.do(req, &res); err != nil {
		return port.Principal{}, fmt.Errorf("iam: introspect: %w", err)
	}
	p, active := res.principal(token)
	expires := now.Add(c.cfg.CacheTTL)
	if active && res.Exp > 0 {
		if exp := time.Unix(res.Exp, 0); exp.Before(expires) {
			expires = exp
		}
	}
	c.mu.Lock()
	if len(c.cache) >= maxCache {
		for k, e := range c.cache {
			if !now.Before(e.expires) {
				delete(c.cache, k)
			}
		}
	}
	if len(c.cache) < maxCache {
		c.cache[key] = cached{p: p, active: active, expires: expires}
	}
	c.mu.Unlock()
	if !active {
		return port.Principal{}, port.ErrUnauthenticated
	}
	return p, nil
}

type checkRequest struct {
	PrincipalType string `json:"principal_type"`
	PrincipalID   string `json:"principal_id"`
	Action        string `json:"action"`
	OrgID         string `json:"org_id,omitempty"`
	ResourceType  string `json:"resource_type,omitempty"`
	ResourceID    string `json:"resource_id,omitempty"`
	AccessToken   string `json:"access_token,omitempty"`
}

type checkResult struct {
	Allowed bool     `json:"allowed"`
	Reasons []string `json:"reasons"`
	Unmet   []string `json:"unmet"`
	// StepUp は、認証をやり直せば満たせる条件（iam の ADR 0093。フィーチャー acr）。
	StepUp *struct {
		ACRValues string `json:"acr_values"`
		MaxAge    int64  `json:"max_age"`
	} `json:"step_up"`
}

// Check は port.Authorizer の実装。主体のアクセストークンを渡し、認証の文脈は iam に組み立てさせる（attested）。
// サービスアカウントのトークンがスコープで操作を限っていれば、先にそれを確かめる（足りなければ iam を呼ばない）。
func (c *Client) Check(ctx context.Context, r port.CheckRequest) (port.Decision, error) {
	if !scoped(r.Principal, r.Action) {
		return scopeMissing(), nil
	}
	body, err := json.Marshal(checkRequest{
		PrincipalType: r.Principal.Type,
		PrincipalID:   r.Principal.ID,
		Action:        Permission(c.cfg.PermissionCatalog, r.Action),
		OrgID:         r.Principal.OrgID,
		ResourceType:  r.ResourceType,
		ResourceID:    r.ResourceID,
		AccessToken:   r.Principal.Token,
	})
	if err != nil {
		return port.Decision{}, err
	}
	var res checkResult
	if err := c.admin(ctx, "/v1/admin/authz:check", body, &res); err != nil {
		var se *statusError
		// 主体か Org が無ければ 404（iam の仕様）。拒否として扱う。
		if errors.As(err, &se) && se.status == http.StatusNotFound {
			return notFound(), nil
		}
		return port.Decision{}, fmt.Errorf("iam: authz:check: %w", err)
	}
	return res.decision(r.Principal), nil
}

// decision は応答を判定の結果にする。ログインし直せるのはユーザーだけなので、サービスアカウントには StepUp を載せない。
func (r checkResult) decision(p port.Principal) port.Decision {
	d := port.Decision{Allowed: r.Allowed, Reasons: append(r.Reasons, r.Unmet...)}
	if !r.Allowed && r.StepUp != nil && p.Type == port.PrincipalUser {
		d.StepUp = &port.StepUp{ACRValues: r.StepUp.ACRValues, MaxAge: time.Duration(r.StepUp.MaxAge) * time.Second}
	}
	return d
}

// scoped は、サービスアカウントのトークンのスコープ（あれば）が操作を許しているか。
func scoped(p port.Principal, action string) bool {
	return p.Type != port.PrincipalServiceAccount || len(p.Scopes) == 0 || slices.Contains(p.Scopes, action)
}

func scopeMissing() port.Decision { return port.Decision{Reasons: []string{"scope_missing"}} }

func notFound() port.Decision { return port.Decision{Reasons: []string{"not_found"}} }

type batchCheckRequest struct {
	PrincipalType string      `json:"principal_type"`
	PrincipalID   string      `json:"principal_id"`
	OrgID         string      `json:"org_id,omitempty"`
	AccessToken   string      `json:"access_token,omitempty"`
	Checks        []batchItem `json:"checks"`
}

type batchItem struct {
	Action       string `json:"action"`
	ResourceType string `json:"resource_type,omitempty"`
	ResourceID   string `json:"resource_id,omitempty"`
}

// BatchCheck は port.BatchAuthorizer の実装。iam の authz:batch-check を BatchMax 件ごとに1回呼ぶ。1回でも失敗すれば全体をエラーにする。
func (c *Client) BatchCheck(ctx context.Context, p port.Principal, items []port.CheckItem) ([]port.Decision, error) {
	out := make([]port.Decision, len(items))
	var ask []int // iam に聞く項目の位置
	for i, it := range items {
		if scoped(p, it.Action) {
			ask = append(ask, i)
		} else {
			out[i] = scopeMissing()
		}
	}
	for chunk := range slices.Chunk(ask, c.cfg.BatchMax) {
		req := batchCheckRequest{PrincipalType: p.Type, PrincipalID: p.ID, OrgID: p.OrgID, AccessToken: p.Token, Checks: make([]batchItem, len(chunk))}
		for j, i := range chunk {
			req.Checks[j] = batchItem{Action: Permission(c.cfg.PermissionCatalog, items[i].Action), ResourceType: items[i].ResourceType, ResourceID: items[i].ResourceID}
		}
		body, err := json.Marshal(req)
		if err != nil {
			return nil, err
		}
		var res struct {
			Results []checkResult `json:"results"`
		}
		if err := c.admin(ctx, "/v1/admin/authz:batch-check", body, &res); err != nil {
			var se *statusError
			if errors.As(err, &se) && se.status == http.StatusNotFound {
				for _, i := range chunk {
					out[i] = notFound()
				}
				continue
			}
			return nil, fmt.Errorf("iam: authz:batch-check: %w", err)
		}
		if len(res.Results) != len(chunk) {
			return nil, fmt.Errorf("iam: authz:batch-check: %d results for %d checks", len(res.Results), len(chunk))
		}
		for j, i := range chunk {
			out[i] = res.Results[j].decision(p)
		}
	}
	return out, nil
}

// admin は管理 API を呼ぶ。AdminTokenSource のトークンが拒まれたら（失効など）、取り直して1度だけ呼び直す。
func (c *Client) admin(ctx context.Context, path string, body []byte, out any) error {
	for retried := false; ; retried = true {
		token := c.cfg.AdminToken
		if c.cfg.AdminTokenSource != nil {
			var err error
			if token, err = c.cfg.AdminTokenSource.Token(ctx); err != nil {
				return err
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.cfg.AdminURL, "/")+path, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		err = c.do(req, out)
		var se *statusError
		if c.cfg.AdminTokenSource == nil || !errors.As(err, &se) || se.status != http.StatusUnauthorized {
			return err
		}
		c.cfg.AdminTokenSource.Invalidate(token)
		if retried {
			return err
		}
	}
}

type statusError struct {
	status int
	body   string
}

func (e *statusError) Error() string { return fmt.Sprintf("status %d: %s", e.status, e.body) }

func (c *Client) do(req *http.Request, out any) error {
	resp, err := c.cfg.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return &statusError{status: resp.StatusCode, body: strings.TrimSpace(string(b))}
	}
	return json.Unmarshal(b, out)
}
