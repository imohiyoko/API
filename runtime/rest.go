package runtime

import (
	"encoding/json"
	"errors"
	"io"
	"math"
	"mime"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/imohiyoko/API/define"
	"github.com/imohiyoko/API/manifest"
	"github.com/imohiyoko/API/port"
	"github.com/imohiyoko/imohiyoko-go/trace"
)

// MaxBody は本文（gRPC ではメッセージ）の上限。
const MaxBody = 1 << 20

func newRESTHandler(m *manifest.Manifest, aud string, calls map[string]*opCall) http.Handler {
	mux := http.NewServeMux()
	for i := range m.Operations {
		spec := &m.Operations[i]
		if !spec.Exposed(aud, manifest.REST) {
			continue
		}
		method, path, _ := spec.ResolveHTTP() // Check 済み
		mux.Handle(method+" "+path, &restOp{calls[spec.Name]})
	}
	return mux
}

type restOp struct {
	*opCall
}

func (h *restOp) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer func() {
		if v := recover(); v != nil {
			h.cfg.Logger.Error("api handler panic", "operation", h.spec.Name, "panic", v)
			h.writeError(w, define.Errorf(define.CodeInternal, "handler panicked"))
		}
	}()
	token, hasToken := Bearer(r.Header.Get("Authorization"))
	ctx := WithTraceparent(r.Context(), r.Header.Get(trace.Header))
	if h.ac.EdgeIDHeader != "" {
		ctx = withEdgeID(ctx, r.Header.Values(h.ac.EdgeIDHeader))
	}
	body, err := h.run(ctx, token, hasToken, ClientHost(r.RemoteAddr), r.UserAgent(), &restSource{r: r, m: h.m, aud: h.aud, needBody: hasBody(h.spec)})
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, body)
}

// errorBody は REST のエラーの本文。見せる中身は公開範囲の Disclosure で決まる。
type errorBody struct {
	Error   string   `json:"error"`
	Message string   `json:"message,omitempty"`
	Reasons []string `json:"reasons,omitempty"`
	// StepUp は WWW-Authenticate と同じ中身（ブラウザの別オリジンの画面は、そのヘッダーを読めないことがある）。
	StepUp *stepUpBody `json:"step_up,omitempty"`
}

type stepUpBody struct {
	ACRValues string `json:"acr_values,omitempty"`
	MaxAge    int64  `json:"max_age,omitempty"`
}

// stepUpChallenge は RFC 9470 3 の WWW-Authenticate の値。
func stepUpChallenge(s *port.StepUp) string {
	v := `Bearer error="insufficient_user_authentication", error_description="a stronger or more recent authentication is required"`
	if s == nil {
		return v
	}
	if s.ACRValues != "" {
		v += `, acr_values="` + strings.Map(quotable, s.ACRValues) + `"`
	}
	if s.MaxAge > 0 {
		v += `, max_age="` + strconv.FormatInt(MaxAgeSeconds(s), 10) + `"`
	}
	return v
}

// quotable は、引用符で囲んだ値に置ける文字だけを残す（port の実装が返した値でヘッダーを壊さない）。
func quotable(r rune) rune {
	if r < ' ' || r > '~' || r == '"' || r == '\\' {
		return -1
	}
	return r
}

// MaxAgeSeconds は StepUp.MaxAge を秒（切り上げ）で返す。求めないなら 0。
func MaxAgeSeconds(s *port.StepUp) int64 { return int64(math.Ceil(s.MaxAge.Seconds())) }

func (h *restOp) writeError(w http.ResponseWriter, err error) {
	e := h.public(err)
	if e.Code == define.CodeUnauthenticated {
		w.Header().Set("WWW-Authenticate", "Bearer")
	}
	body := errorBody{Error: string(e.Code), Message: e.Message, Reasons: e.Reasons}
	if e.Code == define.CodeInsufficientAuthentication {
		w.Header().Set("WWW-Authenticate", stepUpChallenge(e.StepUp))
		if e.StepUp != nil {
			body.StepUp = &stepUpBody{ACRValues: e.StepUp.ACRValues, MaxAge: MaxAgeSeconds(e.StepUp)}
		}
	}
	if e.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(e.RetryAfter.Seconds()))))
	}
	writeJSON(w, define.HTTPStatus(e.Code), body)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// Bearer は Authorization の値（HTTP のヘッダー、gRPC の metadata）から Bearer のトークンを取り出す。
func Bearer(h string) (string, bool) {
	scheme, token, ok := strings.Cut(h, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || token == "" {
		return "", false
	}
	return strings.TrimSpace(token), true
}

func hasBody(op *manifest.Operation) bool {
	return slices.ContainsFunc(op.Input.Fields, func(f manifest.Field) bool { return f.In == "body" })
}

type restSource struct {
	r        *http.Request
	m        *manifest.Manifest
	aud      string
	needBody bool
	body     map[string]json.RawMessage
	read     bool
}

func (s *restSource) PathValue(name string) string { return s.r.PathValue(name) }

func (s *restSource) QueryValues(name string) ([]string, bool) {
	v, ok := s.r.URL.Query()[name]
	return v, ok
}

func (s *restSource) Visible(min string) bool { return s.m.Visible(min, s.aud) }

func (s *restSource) Body() (map[string]json.RawMessage, error) {
	if s.read {
		return s.body, nil
	}
	s.read = true
	raw, err := io.ReadAll(io.LimitReader(s.r.Body, MaxBody+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > MaxBody {
		return nil, errors.New("too large")
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil, nil
	}
	if !s.needBody {
		return nil, errors.New("this operation takes no body")
	}
	if ct := s.r.Header.Get("Content-Type"); ct != "" {
		if mt, _, _ := mime.ParseMediaType(ct); mt != "application/json" {
			return nil, errors.New("content type must be application/json")
		}
	}
	if err := json.Unmarshal(raw, &s.body); err != nil {
		return nil, errors.New("must be a JSON object")
	}
	return s.body, nil
}

// ClientHost は接続元のアドレスからポートを除く（匿名の呼び出しのレートリミットの単位）。
func ClientHost(addr string) string {
	if h, _, err := net.SplitHostPort(addr); err == nil {
		return h
	}
	return addr
}
