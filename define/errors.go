package define

import (
	"fmt"
	"net/http"
	"time"

	"github.com/imohiyoko/API/port"
)

// Code はエラーの種類。プロトコルごとの表し方（HTTP の状態コードなど）は runtime が決める。
type Code string

const (
	CodeInvalidArgument Code = "invalid_argument"
	CodeUnauthenticated Code = "unauthenticated"
	// CodeInsufficientAuthentication は、権限はあるが、より強い認証か、やり直した認証が要る（RFC 9470）。Error.StepUp に必要な認証が載る。
	CodeInsufficientAuthentication Code = "insufficient_user_authentication"
	CodePermissionDenied           Code = "permission_denied"
	CodeNotFound                   Code = "not_found"
	CodeConflict                   Code = "conflict"
	CodeFailedPrecondition         Code = "failed_precondition"
	CodeResourceExhausted          Code = "resource_exhausted" // レートリミットを超えた
	CodeUnavailable                Code = "unavailable"
	CodeInternal                   Code = "internal"
)

// Error はハンドラーが返すエラー。*Error 以外の error は CodeInternal として扱う。
type Error struct {
	Code    Code
	Message string
	// Reasons は理由のコード（iam の拒否の理由など）。見せるかは公開範囲で決まる（design.md 4.1）。
	Reasons []string
	// RetryAfter は、もう一度呼べるまでの時間（レートリミット）。0 なら知らせない。
	RetryAfter time.Duration
	// ShowReasons は、Reasons をどの公開範囲でも見せるか。契約やシートのように、本人か管理者が直せる理由のときだけ真にする。
	ShowReasons bool
	// StepUp は、CodeInsufficientAuthentication のときの必要な認証。本人が直せるので、どの公開範囲でも見せる。
	StepUp *port.StepUp
}

func (e *Error) Error() string {
	if e.Message == "" {
		return string(e.Code)
	}
	return string(e.Code) + ": " + e.Message
}

// Errorf は Error を作る。
func Errorf(code Code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// Denied は、許されなかった判定を Error にする。認証をやり直せば通るなら insufficient_user_authentication、そうでなければ permission_denied。
func Denied(d port.Decision) *Error {
	if d.StepUp != nil {
		return &Error{Code: CodeInsufficientAuthentication, Reasons: d.Reasons, StepUp: d.StepUp}
	}
	return &Error{Code: CodePermissionDenied, Reasons: d.Reasons}
}

// HTTPStatus は Code の HTTP の状態コード。
func HTTPStatus(c Code) int {
	switch c {
	case CodeInvalidArgument:
		return http.StatusBadRequest
	case CodeUnauthenticated, CodeInsufficientAuthentication:
		return http.StatusUnauthorized
	case CodePermissionDenied:
		return http.StatusForbidden
	case CodeNotFound:
		return http.StatusNotFound
	case CodeConflict:
		return http.StatusConflict
	case CodeFailedPrecondition:
		return http.StatusPreconditionFailed
	case CodeResourceExhausted:
		return http.StatusTooManyRequests
	case CodeUnavailable:
		return http.StatusServiceUnavailable
	default:
		return http.StatusInternalServerError
	}
}
