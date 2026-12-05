package kynon

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// Every error this library returns is one of: *APIError (the server answered with an error status), *ConnectionError (no
// answer came), *ResponseShapeError (an answer the SDK's types do not hold) or *StreamInterruptedError (a chat stream
// ended without its done). The kind of an *APIError is tested with errors.Is against the Err... values below:
//
//	if errors.Is(err, kynon.ErrNotFound) { ... }
//	var api *kynon.APIError
//	if errors.As(err, &api) { fmt.Println(api.Status, api.Code, api.Message) }
//
// The server's own words are the message. A key never appears in an error.
var (
	ErrBadRequest     = errors.New("kynon: bad request")          // 400, 413, 415, 422
	ErrAuthentication = errors.New("kynon: not signed in")        // 401
	ErrTotpRequired   = errors.New("kynon: two-step code needed") // 401 totp_required: sign in again with the code
	ErrTotpUsed       = errors.New("kynon: two-step code already used")
	ErrPermission     = errors.New("kynon: permission denied") // 403
	// ErrKeyNotAllowed is a 403 on a person's route (reach "token") reached with an API key: a key cannot approve a held
	// call, mint keys or accept the Terms. Sign in with SignIn for these.
	ErrKeyNotAllowed = errors.New("kynon: an API key cannot do this; sign in as a person")
	// ErrTermsNotAccepted: the member (or the tenant) has not accepted the Terms. The SDK never accepts on the caller's
	// behalf.
	ErrTermsNotAccepted = errors.New("kynon: the Terms are not accepted")
	ErrNotFound         = errors.New("kynon: not found")    // 404
	ErrConflict         = errors.New("kynon: conflict")     // 409
	ErrRateLimited      = errors.New("kynon: rate limited") // 429; APIError.RetryAfter
	ErrServer           = errors.New("kynon: server error") // 5xx
)

// parent is the kind a kind is a special case of: errors.Is(err, ErrPermission) is true for a key-not-allowed error.
var parent = map[error]error{
	ErrTotpRequired:     ErrAuthentication,
	ErrTotpUsed:         ErrAuthentication,
	ErrKeyNotAllowed:    ErrPermission,
	ErrTermsNotAccepted: ErrPermission,
}

// APIError is an answer with an error status.
type APIError struct {
	Status     int
	Code       string // the server's top-level "error" code, when it sent one
	Message    string
	Body       any           // the parsed answer body, when it was JSON
	RetryAfter time.Duration // a 429's or 503's Retry-After, when sent
	kind       error
}

func (e *APIError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("kynon: %d %s: %s", e.Status, e.Code, e.Message)
	}
	return fmt.Sprintf("kynon: %d: %s", e.Status, e.Message)
}

// Is reports whether the error is of the given kind (one of the Err... values).
func (e *APIError) Is(target error) bool {
	for k := e.kind; k != nil; k = parent[k] {
		if k == target {
			return true
		}
	}
	return false
}

// TotpMethods lists the second factors a two-step account accepts (an ErrTotpRequired error); "totp" when unstated.
func (e *APIError) TotpMethods() []string {
	if body, ok := e.Body.(map[string]any); ok {
		if detail, ok := body["detail"].(map[string]any); ok {
			if list, ok := detail["methods"].([]any); ok {
				var out []string
				for _, m := range list {
					if s, ok := m.(string); ok {
						out = append(out, s)
					}
				}
				return out
			}
		}
	}
	return []string{"totp"}
}

// ConnectionError: no answer came - the connection failed or timed out (after the retries a retryable call gets).
type ConnectionError struct {
	Op  string
	Err error
}

func (e *ConnectionError) Error() string { return fmt.Sprintf("kynon: %s: no answer: %v", e.Op, e.Err) }
func (e *ConnectionError) Unwrap() error { return e.Err }

// ResponseShapeError: the server answered something the SDK's types do not hold - an SDK older than the server, most
// often.
type ResponseShapeError struct {
	Op  string
	Err error
}

func (e *ResponseShapeError) Error() string {
	return fmt.Sprintf("kynon: %s: the answer does not fit the SDK's types: %v", e.Op, e.Err)
}
func (e *ResponseShapeError) Unwrap() error { return e.Err }

// StreamInterruptedError: a chat stream ended without its done. A turn cannot be resumed and the POST is never re-sent:
// read the turn's outcome from its session. TurnID is the stream's first frame, when it arrived.
type StreamInterruptedError struct {
	Op     string
	TurnID string
	Err    error
}

func (e *StreamInterruptedError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("kynon: %s: the stream dropped: %v", e.Op, e.Err)
	}
	return fmt.Sprintf("kynon: %s: the stream ended without its done", e.Op)
}
func (e *StreamInterruptedError) Unwrap() error { return e.Err }

// UnsupportedAPIError is what CheckAPIVersion returns when the server's API version is outside SupportedAPI.
type UnsupportedAPIError struct{ Server string }

func (e *UnsupportedAPIError) Error() string {
	return fmt.Sprintf("kynon: the server speaks API %s; this SDK supports API %s", e.Server, SupportedAPI)
}

var kindByCode = map[string]error{
	"totp_required": ErrTotpRequired, "totp_used": ErrTotpUsed,
	"terms_not_accepted": ErrTermsNotAccepted, "tenant_terms_not_accepted": ErrTermsNotAccepted,
	"accept_current_first": ErrTermsNotAccepted, "rate_limited": ErrRateLimited, "quota_exceeded": ErrRateLimited,
}

var kindByStatus = map[int]error{
	400: ErrBadRequest, 413: ErrBadRequest, 415: ErrBadRequest, 422: ErrBadRequest,
	401: ErrAuthentication, 403: ErrPermission, 404: ErrNotFound, 409: ErrConflict, 429: ErrRateLimited,
}

// apiErrorFrom builds the error an answer with `status` and a parsed `body` (or nil) is.
func apiErrorFrom(status int, body any, retryAfter time.Duration, keyOnPersonRoute bool) *APIError {
	m, _ := body.(map[string]any)
	code, _ := m["error"].(string)
	var message string
	switch detail := m["detail"].(type) {
	case string:
		message = detail
	case map[string]any:
		for _, k := range []string{"message", "detail", "error"} {
			if s, ok := detail[k].(string); ok && s != "" {
				message = s
				break
			}
		}
		if message == "" {
			message = fmt.Sprint(detail)
		}
	default:
		if s, ok := m["message"].(string); ok {
			message = s
		} else if m["detail"] != nil {
			message = fmt.Sprint(m["detail"])
		} else if body != nil {
			message = fmt.Sprint(body)
		}
	}
	kind := kindByCode[code]
	if kind == nil {
		kind = kindByStatus[status]
	}
	if kind == nil && status >= 500 {
		kind = ErrServer
	}
	if kind == ErrPermission && keyOnPersonRoute {
		kind = ErrKeyNotAllowed
	}
	return &APIError{Status: status, Code: code, Message: strings.TrimSpace(message), Body: body, RetryAfter: retryAfter, kind: kind}
}
