package kynon

// The hand-written core: auth, retries, typed errors, pagination and the streams (sdk-design §5).
//
// THE RULES THIS FILE HOLDS, each pinned by tests:
//   - A refresh token presented twice reads to the server as theft and revokes every renewal of the account, so a refresh
//     is SINGLE-FLIGHT: one in flight per client; every other caller waits for it and uses its result.
//   - A POST is retried only where the contract says it is safe (operation.retryable); a chat turn is never re-sent.
//   - A key never appears in an error or a log: nothing here prints one.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"iter"
	"math"
	mrand "math/rand/v2"
	"mime/multipart"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"time"
)

type reach int

const (
	reachKey   reach = iota // an API key or a sign-in token
	reachToken              // a sign-in token only
	reachOpen               // no sign-in
)

type kind int

const (
	kindJson kind = iota
	kindBinary
	kindNone
	kindChat // the typed chat stream
	kindSse  // any other event stream
)

type pagination struct{ style, items, total, next string }

// operation is what the generated layer knows of one operation - a row of gen_operations.go.
type operation struct {
	name, method, path string
	reach              reach
	kind               kind
	pagination         *pagination
	idempotent         bool
	idempotencyKey     string
	deprecated         bool
	multipart          bool
}

// retryable: safe to send twice - a GET, PUT or DELETE by its method, a POST only where the contract says so, or where
// the server dedupes it by an Idempotency-Key we send (a retried POST could start a second chat turn or run).
func (o *operation) retryable() bool {
	switch o.method {
	case "GET", "PUT", "DELETE", "HEAD":
		return true
	}
	return o.idempotent || o.idempotencyKey != ""
}

// request is what a generated method hands the core.
type request struct {
	path      []string // name, value pairs for the path template
	query     url.Values
	header    http.Header
	body      any
	multipart *Multipart
}

// File is one file of a multipart upload.
type File struct {
	Field    string // the form field's name
	Filename string
	Content  io.Reader
}

// Multipart is a multipart/form-data body: plain Fields and Files.
type Multipart struct {
	Fields map[string]string
	Files  []File
}

// payload is a request body, built once so that a retry sends the same bytes.
type payload struct {
	data  []byte
	ctype string
}

func buildPayload(req request) (payload, error) {
	if req.multipart != nil {
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		for k, v := range req.multipart.Fields {
			if err := w.WriteField(k, v); err != nil {
				return payload{}, err
			}
		}
		for _, f := range req.multipart.Files {
			part, err := w.CreateFormFile(f.Field, f.Filename)
			if err != nil {
				return payload{}, err
			}
			if _, err := io.Copy(part, f.Content); err != nil {
				return payload{}, err
			}
		}
		if err := w.Close(); err != nil {
			return payload{}, err
		}
		return payload{buf.Bytes(), w.FormDataContentType()}, nil
	}
	if req.body == nil {
		return payload{}, nil
	}
	if v := reflect.ValueOf(req.body); v.Kind() == reflect.Pointer && v.IsNil() {
		return payload{}, nil
	}
	data, err := json.Marshal(req.body)
	if err != nil {
		return payload{}, err
	}
	return payload{data, "application/json"}, nil
}

// tokenExpiry is a sign-in token's own exp (never a constant: the server's lifetime is configured); ok is false when
// the token is unreadable.
func tokenExpiry(token string) (exp float64, ok bool) {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return 0, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return 0, false
	}
	var claims struct {
		Exp *float64 `json:"exp"`
	}
	if json.Unmarshal(raw, &claims) != nil || claims.Exp == nil {
		return 0, false
	}
	return *claims.Exp, true
}

const (
	refreshAhead = 30 * time.Second
	maxWait      = 60 * time.Second
)

func (c *Client) newKey() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// due: a sign-in token whose exp is under 30 s away is refreshed before the call.
func (c *Client) due() (access string, due bool) {
	key, access, refresh := c.tokens.get()
	if key != "" || refresh == "" {
		return access, false
	}
	exp, ok := tokenExpiry(access)
	return access, ok && exp-float64(time.Now().Unix()) < refreshAhead.Seconds()
}

// refresh renews the pair if `failed` is still the current access token. SINGLE-FLIGHT: callers queue on the lock, and
// one that finds the token already changed (a refresh that finished while it waited) uses that and does not post.
func (c *Client) refresh(ctx context.Context, failed string) (bool, error) {
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()
	_, access, refresh := c.tokens.get()
	if access != failed {
		return true, nil
	}
	if refresh == "" {
		return false, nil
	}
	body, _ := json.Marshal(map[string]string{"refresh_token": refresh})
	req, err := http.NewRequestWithContext(ctx, "POST", c.baseURL+"/api/v1/auth/refresh", bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", userAgent)
	resp, err := c.http.Do(req)
	if err != nil {
		return false, &ConnectionError{Op: "refresh", Err: err}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return false, &ConnectionError{Op: "refresh", Err: err}
	}
	if resp.StatusCode >= 400 {
		return false, nil
	}
	var answer struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
	}
	if json.Unmarshal(data, &answer) != nil || answer.Access == "" {
		return false, nil
	}
	c.tokens.setSession(answer.Access, answer.Refresh)
	return true, nil
}

func delay(attempt int, resp *http.Response) time.Duration {
	if resp != nil {
		if after := resp.Header.Get("Retry-After"); after != "" {
			if secs, err := strconv.ParseFloat(after, 64); err == nil {
				d := time.Duration(secs * float64(time.Second))
				return max(0, min(d, maxWait))
			}
		}
	}
	base := min(500*time.Millisecond*time.Duration(math.Pow(2, float64(attempt))), 8*time.Second)
	return time.Duration(float64(base) * (0.5 + mrand.Float64()/2))
}

func retryAfter(h http.Header) time.Duration {
	if secs, err := strconv.ParseFloat(h.Get("Retry-After"), 64); err == nil && secs > 0 {
		return time.Duration(secs * float64(time.Second))
	}
	return 0
}

func (c *Client) errorFrom(op *operation, resp *http.Response, data []byte) *APIError {
	var body any
	if json.Unmarshal(data, &body) != nil {
		body = nil
	}
	key, _, _ := c.tokens.get()
	return apiErrorFrom(resp.StatusCode, body, retryAfter(resp.Header), key != "" && op.reach == reachToken)
}

func pathString(v any) string { return fmt.Sprint(v) }

// build is one HTTP request for op.
func (c *Client) build(ctx context.Context, op *operation, req request, pl payload, idem string) (*http.Request, string, error) {
	p := op.path
	for i := 0; i+1 < len(req.path); i += 2 {
		if req.path[i+1] == "" {
			return nil, "", fmt.Errorf("kynon: %s: %s is required", op.name, req.path[i])
		}
		p = strings.ReplaceAll(p, "{"+req.path[i]+"}", url.PathEscape(req.path[i+1]))
	}
	u, err := url.Parse(c.baseURL + p)
	if err != nil {
		return nil, "", fmt.Errorf("kynon: %s: %w", op.name, err)
	}
	u.RawQuery = req.query.Encode()
	var body io.Reader
	if pl.data != nil {
		body = bytes.NewReader(pl.data)
	}
	hr, err := http.NewRequestWithContext(ctx, op.method, u.String(), body)
	if err != nil {
		return nil, "", err
	}
	hr.Header.Set("User-Agent", userAgent)
	if op.kind == kindChat || op.kind == kindSse {
		hr.Header.Set("Accept", "text/event-stream")
	} else {
		hr.Header.Set("Accept", "application/json")
	}
	if pl.ctype != "" {
		hr.Header.Set("Content-Type", pl.ctype)
	}
	key, access, _ := c.tokens.get()
	bearer := key
	if bearer == "" {
		bearer = access
	}
	if bearer != "" && op.reach != reachOpen {
		hr.Header.Set("Authorization", "Bearer "+bearer)
	}
	for k, vs := range req.header {
		for _, v := range vs {
			hr.Header.Set(k, v)
		}
	}
	if op.idempotencyKey != "" && hr.Header.Get(op.idempotencyKey) == "" {
		hr.Header.Set(op.idempotencyKey, idem)
	}
	return hr, access, nil
}

// do sends op and returns the answer when its status is below 400; an error status is an *APIError. It retries a
// retryable call on a connection failure, 429 and 503, and refreshes a sign-in token once on a 401. A stream is never
// retried. The caller closes the body.
func (c *Client) do(ctx context.Context, op *operation, req request, stream bool) (*http.Response, error) {
	pl, err := buildPayload(req)
	if err != nil {
		return nil, fmt.Errorf("kynon: %s: %w", op.name, err)
	}
	idem := ""
	if op.idempotencyKey != "" {
		idem = c.newKey()
	}
	if access, due := c.due(); due {
		if _, err := c.refresh(ctx, access); err != nil {
			return nil, err
		}
	}
	attempt, refreshed := 0, false
	for {
		hr, sentWith, err := c.build(ctx, op, req, pl, idem)
		if err != nil {
			return nil, err
		}
		resp, err := c.http.Do(hr)
		if err != nil {
			if !stream && op.retryable() && attempt < c.maxRetries && ctx.Err() == nil {
				if serr := c.sleep(ctx, delay(attempt, nil)); serr != nil {
					return nil, &ConnectionError{Op: op.name, Err: serr}
				}
				attempt++
				continue
			}
			return nil, &ConnectionError{Op: op.name, Err: err}
		}
		key, _, _ := c.tokens.get()
		if resp.StatusCode == 401 && !refreshed && key == "" && op.reach != reachOpen {
			refreshed = true
			data, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			ok, rerr := c.refresh(ctx, sentWith)
			if rerr != nil {
				return nil, rerr
			}
			if ok {
				continue
			}
			return nil, c.errorFrom(op, resp, data)
		}
		if (resp.StatusCode == 429 || resp.StatusCode == 503) && !stream && op.retryable() && attempt < c.maxRetries {
			wait := delay(attempt, resp)
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if serr := c.sleep(ctx, wait); serr != nil {
				return nil, &ConnectionError{Op: op.name, Err: serr}
			}
			attempt++
			continue
		}
		if resp.StatusCode >= 400 {
			data, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			return nil, c.errorFrom(op, resp, data)
		}
		return resp, nil
	}
}

func (c *Client) withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if c.timeout <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, c.timeout)
}

// call sends op and decodes its answer as T.
func call[T any](ctx context.Context, c *Client, op *operation, req request) (T, error) {
	var out T
	ctx, cancel := c.withTimeout(ctx)
	defer cancel()
	resp, err := c.do(ctx, op, req, false)
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return out, &ConnectionError{Op: op.name, Err: err}
	}
	switch {
	case op.kind == kindNone || resp.StatusCode == 204:
		return out, nil
	case op.kind == kindBinary:
		if b, ok := any(data).(T); ok {
			return b, nil
		}
		return out, nil
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return out, nil
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return out, &ResponseShapeError{Op: op.name, Err: err}
	}
	return out, nil
}

// paginate yields the items of every page of a paged list, asking for the next page as the iteration needs it (the
// contract's x-sdk.pagination: offset or cursor, with a total or a next marker, or neither - an empty page ends it).
func paginate[T any](ctx context.Context, c *Client, op *operation, req request) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		var zero T
		q := url.Values{}
		for k, v := range req.query {
			q[k] = append([]string(nil), v...)
		}
		for {
			req.query = q
			data, err := call[json.RawMessage](ctx, c, op, req)
			if err != nil {
				yield(zero, err)
				return
			}
			rawItems, page, err := splitPage(op, data)
			if err != nil {
				yield(zero, &ResponseShapeError{Op: op.name, Err: err})
				return
			}
			for _, raw := range rawItems {
				var item T
				if err := json.Unmarshal(raw, &item); err != nil {
					yield(zero, &ResponseShapeError{Op: op.name, Err: err})
					return
				}
				if !yield(item, nil) {
					return
				}
			}
			next, ok, err := nextQuery(op.pagination, q, page, len(rawItems))
			if err != nil {
				yield(zero, &ResponseShapeError{Op: op.name, Err: err})
				return
			}
			if !ok {
				return
			}
			q = next
		}
	}
}

// splitPage is a page's items (raw) and the page's other fields; items "$" is a bare list.
func splitPage(op *operation, data []byte) ([]json.RawMessage, map[string]json.RawMessage, error) {
	var items []json.RawMessage
	if op.pagination.items == "$" {
		if err := json.Unmarshal(data, &items); err != nil {
			return nil, nil, err
		}
		return items, nil, nil
	}
	var page map[string]json.RawMessage
	if err := json.Unmarshal(data, &page); err != nil {
		return nil, nil, err
	}
	if raw, ok := page[op.pagination.items]; ok && string(raw) != "null" {
		if err := json.Unmarshal(raw, &items); err != nil {
			return nil, nil, err
		}
	}
	return items, page, nil
}

// pageValue is a page field as a string ("" when absent or null).
func pageValue(page map[string]json.RawMessage, field string) (string, bool) {
	raw, ok := page[field]
	if field == "" || !ok || string(raw) == "null" {
		return "", false
	}
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if dec.Decode(&v) != nil {
		return "", false
	}
	return fmt.Sprint(v), true
}

// nextQuery is the query of the page after this one, or ok false when it was the last.
func nextQuery(pg *pagination, q url.Values, page map[string]json.RawMessage, got int) (url.Values, bool, error) {
	out := url.Values{}
	for k, v := range q {
		out[k] = append([]string(nil), v...)
	}
	if pg.style == "cursor" {
		next, ok := pageValue(page, pg.next)
		if !ok || next == "" {
			return nil, false, nil
		}
		out.Set("cursor", next)
		return out, true, nil
	}
	start, _ := strconv.Atoi(q.Get("offset"))
	if pg.next != "" {
		next, ok := pageValue(page, pg.next)
		if !ok {
			return nil, false, nil
		}
		out.Set("offset", next)
		return out, true, nil
	}
	if got == 0 {
		return nil, false, nil
	}
	if total, ok := pageValue(page, pg.total); ok {
		if n, err := strconv.Atoi(total); err == nil && start+got >= n {
			return nil, false, nil
		}
	}
	out.Set("offset", strconv.Itoa(start+got))
	return out, true, nil
}

// values and headers collect a generated Params struct's fields, skipping what is nil.
type values url.Values
type headers http.Header

func (v values) add(name string, x any)  { addAny(func(s string) { url.Values(v).Add(name, s) }, x) }
func (h headers) add(name string, x any) { addAny(func(s string) { http.Header(h).Add(name, s) }, x) }

func addAny(add func(string), x any) {
	rv := reflect.ValueOf(x)
	switch rv.Kind() {
	case reflect.Invalid:
		return
	case reflect.Pointer:
		if !rv.IsNil() {
			addAny(add, rv.Elem().Interface())
		}
	case reflect.Slice:
		for i := 0; i < rv.Len(); i++ {
			addAny(add, rv.Index(i).Interface())
		}
	case reflect.Map, reflect.Interface:
		if !rv.IsNil() {
			data, _ := json.Marshal(x)
			add(string(data))
		}
	case reflect.Float32, reflect.Float64:
		add(strconv.FormatFloat(rv.Float(), 'f', -1, 64))
	default:
		add(fmt.Sprint(x))
	}
}
