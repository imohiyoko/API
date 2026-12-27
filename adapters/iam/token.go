package iam

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/imohiyoko/API/port"
	"github.com/imohiyoko/auditlog"
)

// 呼ぶ側の部品（ADR 0010）：サービスアカウントのトークンの取得（TokenSource）、呼び出しに付ける RoundTripper（Transport）、
// 利用者のトークンを下流のサービス向けに替えるもの（Exchanger）。

// TokenSourceConfig は TokenSource の設定。
type TokenSourceConfig struct {
	// AdminURL は iam の管理 API の URL（POST /v1/admin/token を呼ぶ）。
	AdminURL string
	// ClientID・ClientSecret は、サービスアカウントの ID（sva_…）と client_secret の認証情報。
	ClientID     string
	ClientSecret string
	// Resource は呼ぶ先のリソースの URI（RFC 8707。相手の口の AudienceConfig.Resource）。空なら iam の管理 API 向けのトークン。
	Resource string
	// Scopes は求めるスコープ。空なら、リソースのスコープのすべて。
	Scopes     []string
	HTTPClient *http.Client
	// Now は時刻（テスト用）。nil なら time.Now。
	Now func() time.Time
}

// refreshBefore は、期限のどれだけ前から取り直すか。寿命の短いトークンでは寿命の 1/5。
const refreshBefore = time.Minute

// fetchTimeout は1回の取得の上限。待っている呼び出し元の ctx とは別に数える。
const fetchTimeout = 10 * time.Second

// TokenSource は、サービスアカウントのトークンを client credentials で取り、期限の前まで使い回す。並行に使える。
type TokenSource struct {
	cfg  TokenSourceConfig
	http *http.Client

	mu       sync.Mutex
	token    string
	refresh  time.Time // これを過ぎたら取り直す
	expires  time.Time
	inflight *fetch
}

// fetch は進行中の取得。done が閉じたら token か err が決まっている。
type fetch struct {
	done  chan struct{}
	token string
	err   error
}

// NewTokenSource は TokenSource を作る。最初の取得は Token を呼んだとき。
func NewTokenSource(cfg TokenSourceConfig) (*TokenSource, error) {
	if cfg.AdminURL == "" || cfg.ClientID == "" || cfg.ClientSecret == "" {
		return nil, errors.New("iam: TokenSource: AdminURL, ClientID and ClientSecret are required")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	cfg.Scopes = slices.Clone(cfg.Scopes)
	return &TokenSource{cfg: cfg, http: noRedirect(cfg.HTTPClient)}, nil
}

// Token は使えるトークンを返す。同時に呼ばれても取得は1回にする。取り直しに失敗しても、今のトークンの期限の内ならそれを返す。
func (s *TokenSource) Token(ctx context.Context) (string, error) {
	s.mu.Lock()
	now := s.cfg.Now()
	if s.token != "" && now.Before(s.refresh) {
		defer s.mu.Unlock()
		return s.token, nil
	}
	f := s.inflight
	if f == nil {
		f = &fetch{done: make(chan struct{})}
		s.inflight = f
		// 最初に呼んだ人が諦めても、待っているほかの人のために続ける。
		go s.fetch(context.WithoutCancel(ctx), f)
	}
	s.mu.Unlock()
	select {
	case <-f.done:
		return f.token, f.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// Invalidate は token を捨て、次の Token で取り直させる（相手に拒まれたとき）。もう取り直していれば何もしない。
func (s *TokenSource) Invalidate(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token == token {
		s.token = ""
	}
}

func (s *TokenSource) fetch(ctx context.Context, f *fetch) {
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	form := url.Values{"grant_type": {"client_credentials"}}
	if s.cfg.Resource != "" {
		form.Set("resource", s.cfg.Resource)
	}
	if len(s.cfg.Scopes) > 0 {
		form.Set("scope", strings.Join(s.cfg.Scopes, " "))
	}
	start := s.cfg.Now()
	res, err := postToken(ctx, s.http, s.cfg.AdminURL, "/v1/admin/token", s.cfg.ClientID, s.cfg.ClientSecret, form)

	s.mu.Lock()
	defer s.mu.Unlock()
	s.inflight = nil
	defer close(f.done)
	if err != nil {
		if s.token != "" && s.cfg.Now().Before(s.expires) {
			f.token = s.token
			return
		}
		f.err = fmt.Errorf("iam: client credentials: %w", err)
		return
	}
	// expires_in が無ければ期限が分からないので、使い回さない。
	life := time.Duration(res.ExpiresIn) * time.Second
	s.token, s.expires, s.refresh = res.AccessToken, start.Add(life), start.Add(life-min(refreshBefore, life/5))
	f.token = res.AccessToken
}

// Transport は、Target への要求に Source のトークンを付ける http.RoundTripper。
//
// 付けるのは、スキームとホスト（ポートを含む）が Target と同じ要求だけ。転送された先や、誤って渡されたほかの宛先には付けない。
// 要求にもう Authorization があれば（Exchanger で替えたトークンなど）、それをそのまま使う。
//
// 要求の ctx に trace-id があれば（ハンドラーの ctx にはある）、traceparent も付ける。両方のサービスの操作ログが同じ trace_id で並ぶ。
type Transport struct {
	source *TokenSource
	target *url.URL
	base   http.RoundTripper
}

// NewTransport は Transport を作る。target は呼ぶ先の URL（例：https://crm.internal:8090）で、パスは見ない。base が nil なら
// http.DefaultTransport。
func NewTransport(source *TokenSource, target string, base http.RoundTripper) (*Transport, error) {
	u, err := url.Parse(target)
	if err != nil {
		return nil, fmt.Errorf("iam: Transport: %w", err)
	}
	if source == nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, fmt.Errorf("iam: Transport: a TokenSource and an absolute http(s) URL are required, got %q", target)
	}
	if base == nil {
		base = http.DefaultTransport
	}
	return &Transport{source: source, target: u, base: base}, nil
}

// RoundTrip は http.RoundTripper の実装。401 なら、次の要求でトークンを取り直す（この要求は送り直さない）。
func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if !sameOrigin(req.URL, t.target) {
		return t.base.RoundTrip(req)
	}
	if tp := auditlog.Traceparent(req.Context()); tp != "" && req.Header.Get(auditlog.TraceparentHeader) == "" {
		req = req.Clone(req.Context()) // RoundTripper は渡された要求を変えてはならない
		req.Header.Set(auditlog.TraceparentHeader, tp)
	}
	if req.Header.Get("Authorization") != "" {
		return t.base.RoundTrip(req)
	}
	token, err := t.source.Token(req.Context())
	if err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	r := req.Clone(req.Context())
	r.Header.Set("Authorization", "Bearer "+token)
	resp, err := t.base.RoundTrip(r)
	if err == nil && resp.StatusCode == http.StatusUnauthorized {
		t.source.Invalidate(token)
	}
	return resp, err
}

func sameOrigin(a, b *url.URL) bool {
	return a.Scheme == b.Scheme && strings.EqualFold(a.Hostname(), b.Hostname()) && portOf(a) == portOf(b)
}

func portOf(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if u.Scheme == "https" {
		return "443"
	}
	return "80"
}

// ExchangerConfig は Exchanger の設定。
type ExchangerConfig struct {
	// PublicURL は iam の公開 API の URL（POST /oauth2/token を呼ぶ）。
	PublicURL string
	// ClientID・ClientSecret は、交換を許した機密の連携先の認証情報（iam の PUT /v1/admin/clients/{id}/token-exchange）。
	// イントロスペクションを呼ぶ連携先（Config.ClientID）と同じでよい。
	ClientID     string
	ClientSecret string
	HTTPClient   *http.Client
}

// Exchanger は、受けた利用者のトークンを下流のサービス向けのトークンに替える（Token Exchange、RFC 8693。iam の ADR 0099）。
//
// 替えたトークンは、主体・Org・sid が元の利用者のままで、行為者（port.Principal.Actor）がこの連携先になる。元のトークンの失効・
// ログアウトで一緒に使えなくなり、期限も元のトークンを超えない。
type Exchanger struct {
	cfg  ExchangerConfig
	http *http.Client
}

// NewExchanger は Exchanger を作る。
func NewExchanger(cfg ExchangerConfig) (*Exchanger, error) {
	if cfg.PublicURL == "" || cfg.ClientID == "" || cfg.ClientSecret == "" {
		return nil, errors.New("iam: Exchanger: PublicURL, ClientID and ClientSecret are required")
	}
	return &Exchanger{cfg: cfg, http: noRedirect(cfg.HTTPClient)}, nil
}

// Exchange は token（受けた利用者のアクセストークン。port.Principal.Token）を、resource（呼ぶ先の口の AudienceConfig.Resource）
// 向けに替える。scopes は元のトークンのスコープを縮めるときだけ渡す。元のトークンが使えなければ port.ErrUnauthenticated。
//
// 結果は持たない。同じ要求の中で何度も呼ぶなら、返ったトークンを使い回す（ほかの利用者の要求に使わないこと）。
func (e *Exchanger) Exchange(ctx context.Context, token, resource string, scopes ...string) (string, error) {
	if token == "" || resource == "" {
		return "", errors.New("iam: token exchange: token and resource are required")
	}
	form := url.Values{
		"grant_type":           {"urn:ietf:params:oauth:grant-type:token-exchange"},
		"subject_token":        {token},
		"subject_token_type":   {accessTokenType},
		"requested_token_type": {accessTokenType},
		"resource":             {resource},
	}
	if len(scopes) > 0 {
		form.Set("scope", strings.Join(scopes, " "))
	}
	res, err := postToken(ctx, e.http, e.cfg.PublicURL, "/oauth2/token", e.cfg.ClientID, e.cfg.ClientSecret, form)
	var oe *oauthError
	if errors.As(err, &oe) && oe.Code == "invalid_grant" {
		return "", fmt.Errorf("iam: token exchange: %w", errors.Join(port.ErrUnauthenticated, err))
	}
	if err != nil {
		return "", fmt.Errorf("iam: token exchange: %w", err)
	}
	return res.AccessToken, nil
}

const accessTokenType = "urn:ietf:params:oauth:token-type:access_token" // #nosec G101 -- トークンの種類の名前

type tokenResponse struct {
	AccessToken string `json:"access_token"`
	TokenType   string `json:"token_type"`
	ExpiresIn   int64  `json:"expires_in"`
}

// oauthError はトークンの口の誤り（RFC 6749 5.2）。秘密は入らない。
type oauthError struct {
	Status      int    `json:"-"`
	Code        string `json:"error"`
	Description string `json:"error_description"`
}

func (e *oauthError) Error() string {
	return strings.TrimSpace(fmt.Sprintf("status %d: %s %s", e.Status, e.Code, e.Description))
}

func postToken(ctx context.Context, c *http.Client, base, path, id, secret string, form url.Values) (tokenResponse, error) {
	var res tokenResponse
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(base, "/")+path, strings.NewReader(form.Encode()))
	if err != nil {
		return res, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.SetBasicAuth(url.QueryEscape(id), url.QueryEscape(secret))
	resp, err := c.Do(req)
	if err != nil {
		return res, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return res, err
	}
	if resp.StatusCode != http.StatusOK {
		oe := &oauthError{}
		_ = json.Unmarshal(b, oe) // JSON でなければ状態だけ
		oe.Status = resp.StatusCode
		return res, oe
	}
	if err := json.Unmarshal(b, &res); err != nil {
		// 応答にはトークンが入りうるので、中身を誤りに載せない。
		return tokenResponse{}, errors.New("the token response is not valid JSON")
	}
	if res.AccessToken == "" || !strings.EqualFold(res.TokenType, "Bearer") {
		return tokenResponse{}, errors.New("the token response has no bearer access token")
	}
	return res, nil
}

// noRedirect は、秘密を載せた要求を転送先に送らない http.Client を返す。
func noRedirect(c *http.Client) *http.Client {
	out := http.Client{Timeout: 5 * time.Second}
	if c != nil {
		out = *c
	}
	out.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &out
}
