package kynon

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// -- a scripted server ----------------------------------------------------------------------------------------------

type reply func(w http.ResponseWriter, r *http.Request)

func js(status int, body any, hdr ...string) reply {
	return func(w http.ResponseWriter, r *http.Request) {
		for i := 0; i+1 < len(hdr); i += 2 {
			w.Header().Set(hdr[i], hdr[i+1])
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}
}

func raw(status int, ctype, body string) reply {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", ctype)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

type seen struct {
	Method, Path, RawPath, Query string
	Header                       http.Header
	Body                         string
}

type server struct {
	t      *testing.T
	mu     sync.Mutex
	routes map[string][]reply
	Seen   []seen
	slept  []time.Duration
	srv    *httptest.Server
}

func newServer(t *testing.T) *server {
	s := &server{t: t, routes: map[string][]reply{}}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.Seen = append(s.Seen, seen{r.Method, r.URL.Path, r.URL.EscapedPath(), r.URL.RawQuery, r.Header.Clone(), string(body)})
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		list := s.routes[r.Method+" "+r.URL.Path]
		var h reply
		if len(list) > 1 {
			h, s.routes[r.Method+" "+r.URL.Path] = list[0], list[1:]
		} else if len(list) == 1 {
			h = list[0]
		}
		s.mu.Unlock()
		if h == nil {
			js(599, map[string]string{"error": "no route in the test"})(w, r)
			return
		}
		h(w, r)
	}))
	t.Cleanup(s.srv.Close)
	return s
}

// on scripts the answers of a route: each call takes the next, the last repeats.
func (s *server) on(method, path string, replies ...reply) *server {
	s.mu.Lock()
	s.routes[method+" "+path] = replies
	s.mu.Unlock()
	return s
}

func (s *server) count(method, path string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, r := range s.Seen {
		if r.Method == method && r.Path == path {
			n++
		}
	}
	return n
}

func (s *server) client(opts ...Option) *Client {
	s.t.Helper()
	c, err := New(append([]Option{WithBaseURL(s.srv.URL), WithAPIKey("kyn_abc_secret")}, opts...)...)
	if err != nil {
		s.t.Fatal(err)
	}
	c.sleep = func(_ context.Context, d time.Duration) error {
		s.mu.Lock()
		s.slept = append(s.slept, d)
		s.mu.Unlock()
		return nil
	}
	return c
}

func jwt(ttl time.Duration) string {
	enc := func(v any) string {
		b, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	return enc(map[string]string{"alg": "none"}) + "." + enc(map[string]any{"exp": time.Now().Add(ttl).Unix()}) + ".sig"
}

var ctx = context.Background()

func sessionsPage(n, off, total int) map[string]any {
	items := []map[string]any{}
	for i := 0; i < n; i++ {
		items = append(items, map[string]any{"session_id": fmt.Sprintf("s%d", off+i), "title": "t"})
	}
	return map[string]any{"limit": 2, "offset": off, "total": total, "sessions": items}
}

// -- calls ----------------------------------------------------------------------------------------------------------

func TestAKeyIsSentAsABearerAndPathAndQueryAreEncoded(t *testing.T) {
	s := newServer(t).on("GET", "/api/v1/automation/sessions/a/b", js(200, map[string]any{"messages": []any{}}))
	_, err := s.client().Sessions.Get(ctx, "a/b")
	if err != nil {
		t.Fatal(err)
	}
	r := s.Seen[0]
	if r.Header.Get("Authorization") != "Bearer kyn_abc_secret" || r.RawPath != "/api/v1/automation/sessions/a%2Fb" {
		t.Fatalf("got %q %q", r.Header.Get("Authorization"), r.RawPath)
	}
	if !strings.HasPrefix(r.Header.Get("User-Agent"), "kynon-go/") {
		t.Fatal("no user agent")
	}
}

func TestAnOpenOperationSendsNoCredentials(t *testing.T) {
	s := newServer(t).on("GET", "/", js(200, map[string]any{"api_version": "0.139.0"}))
	v, err := s.client().CheckAPIVersion(ctx)
	if err != nil || v != "0.139.0" {
		t.Fatal(v, err)
	}
	if s.Seen[0].Header.Get("Authorization") != "" {
		t.Fatal("an open operation sent a credential")
	}
}

func TestCheckAPIVersionFlagsAVersionOutsideTheRange(t *testing.T) {
	for served, ok := range map[string]bool{"0.139.0": true, "0.140.2": true, "0.138.9": false, "1.0.0": false} {
		s := newServer(t).on("GET", "/", js(200, map[string]any{"api_version": served}))
		v, err := s.client().CheckAPIVersion(ctx)
		var bad *UnsupportedAPIError
		if v != served || errors.As(err, &bad) == ok {
			t.Errorf("%s: v=%s err=%v", served, v, err)
		}
	}
}

func TestAnUnsetQueryValueIsDroppedAndASetOneIsSent(t *testing.T) {
	s := newServer(t).on("GET", "/api/v1/automation/sessions", js(200, sessionsPage(0, 0, 0)))
	_, err := s.client().Sessions.List(ctx, &SessionsListParams{Limit: Ptr(int64(5))})
	if err != nil || s.Seen[0].Query != "limit=5" {
		t.Fatal(err, s.Seen[0].Query)
	}
}

func TestAnswersKeepTheTypedFieldsAndTolerateUnknownOnes(t *testing.T) {
	body := sessionsPage(1, 0, 1)
	body["something_new"] = map[string]any{"x": 1}
	s := newServer(t).on("GET", "/api/v1/automation/sessions", js(200, body))
	page, err := s.client().Sessions.List(ctx, nil)
	if err != nil || page.Total != 1 || page.Sessions[0].SessionID != "s0" {
		t.Fatal(page, err)
	}
}

func TestEachRefusalIsItsOwnKindWithTheServersWords(t *testing.T) {
	cases := []struct {
		status int
		body   map[string]any
		kind   error
		parent error
	}{
		{422, map[string]any{"error": "bad_request", "detail": "limit must be positive"}, ErrBadRequest, nil},
		{401, map[string]any{"error": "unauthenticated", "detail": "expired"}, ErrAuthentication, nil},
		{401, map[string]any{"error": "totp_required", "detail": map[string]any{"message": "code", "methods": []string{"totp", "passkey"}}}, ErrTotpRequired, ErrAuthentication},
		{401, map[string]any{"error": "totp_used", "detail": "used"}, ErrTotpUsed, ErrAuthentication},
		{403, map[string]any{"error": "forbidden", "detail": "no"}, ErrPermission, nil},
		{403, map[string]any{"error": "terms_not_accepted", "detail": "accept"}, ErrTermsNotAccepted, ErrPermission},
		{404, map[string]any{"error": "not_found", "detail": "no such"}, ErrNotFound, nil},
		{409, map[string]any{"error": "conflict", "detail": "dup"}, ErrConflict, nil},
		{500, map[string]any{"error": "internal_error", "detail": "oops"}, ErrServer, nil},
	}
	for _, tc := range cases {
		s := newServer(t).on("GET", "/api/v1/automation/sessions", js(tc.status, tc.body))
		_, err := s.client(WithMaxRetries(0)).Sessions.List(ctx, nil)
		var api *APIError
		if !errors.As(err, &api) || !errors.Is(err, tc.kind) || api.Status != tc.status {
			t.Fatalf("%d: %v", tc.status, err)
		}
		if tc.parent != nil && !errors.Is(err, tc.parent) {
			t.Fatalf("%v is not a %v", err, tc.parent)
		}
		if tc.kind == ErrNotFound && (errors.Is(err, ErrConflict) || api.Message != "no such" || api.Code != "not_found") {
			t.Fatalf("%+v", api)
		}
		if tc.kind == ErrTotpRequired && strings.Join(api.TotpMethods(), ",") != "totp,passkey" {
			t.Fatal(api.TotpMethods())
		}
	}
}

func TestAKeyRefusedOnAPersonsRouteIsKeyNotAllowed(t *testing.T) {
	// llm.validate is reach "token": a person's route.
	s := newServer(t).on("POST", "/api/v1/llm/validate", js(403, map[string]any{"error": "forbidden", "detail": "token only"}))
	_, err := s.client().LLM.Validate(ctx, &LLMValidateRequest{})
	if !errors.Is(err, ErrKeyNotAllowed) || !errors.Is(err, ErrPermission) {
		t.Fatal(err)
	}
	// the same refusal for a signed-in person is a plain permission error
	p := newServer(t).on("POST", "/api/v1/llm/validate", js(403, map[string]any{"error": "forbidden", "detail": "no"}))
	c, _ := New(WithBaseURL(p.srv.URL), WithTokens(jwt(time.Hour), "r0"))
	_, err = c.LLM.Validate(ctx, &LLMValidateRequest{})
	if errors.Is(err, ErrKeyNotAllowed) || !errors.Is(err, ErrPermission) {
		t.Fatal(err)
	}
}

func TestAKeyNeverAppearsInAnError(t *testing.T) {
	s := newServer(t).on("GET", "/api/v1/automation/sessions", js(401, map[string]any{"error": "unauthenticated", "detail": "bad key"}))
	_, err := s.client().Sessions.List(ctx, nil)
	if err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatal(err)
	}
}

func TestAConnectionThatNeverAnswersIsAConnectionErrorAfterTheRetries(t *testing.T) {
	s := newServer(t)
	url := s.srv.URL
	s.srv.Close()
	c, _ := New(WithBaseURL(url), WithAPIKey("kyn_a_b"), WithMaxRetries(2))
	var slept int32
	c.sleep = func(context.Context, time.Duration) error { atomic.AddInt32(&slept, 1); return nil }
	_, err := c.Sessions.List(ctx, nil)
	var ce *ConnectionError
	if !errors.As(err, &ce) || slept != 2 {
		t.Fatal(err, slept)
	}
	slept = 0
	_, err = c.Sessions.Create(ctx, &SessionCreateRequest{})
	if !errors.As(err, &ce) || slept != 0 {
		t.Fatalf("a POST that creates was retried: %v %d", err, slept)
	}
}

func TestAGetIsRetriedOn503And429WaitingWhatTheServerSays(t *testing.T) {
	s := newServer(t).on("GET", "/api/v1/automation/sessions",
		js(429, map[string]any{"error": "rate_limited"}, "Retry-After", "3"),
		js(503, map[string]any{"error": "unavailable"}),
		js(200, sessionsPage(0, 0, 0)))
	if _, err := s.client().Sessions.List(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if s.count("GET", "/api/v1/automation/sessions") != 3 || s.slept[0] != 3*time.Second || s.slept[1] <= 0 || s.slept[1] > time.Second {
		t.Fatal(s.slept)
	}
}

func TestAPostThatCreatesIsNeverRetried(t *testing.T) {
	s := newServer(t).on("POST", "/api/v1/automation/sessions", js(503, map[string]any{"error": "unavailable"}), js(201, map[string]any{"session_id": "s"}))
	_, err := s.client().Sessions.Create(ctx, &SessionCreateRequest{})
	if !errors.Is(err, ErrServer) || s.count("POST", "/api/v1/automation/sessions") != 1 {
		t.Fatal(err)
	}
}

func TestAPostTheContractMarksIdempotentIsRetried(t *testing.T) {
	s := newServer(t).on("POST", "/api/v1/llm/validate", js(503, map[string]any{"error": "unavailable"}), js(200, map[string]any{"ok": true}))
	_, _ = s.client().LLM.Validate(ctx, &LLMValidateRequest{})
	if s.count("POST", "/api/v1/llm/validate") != 2 {
		t.Fatal("not retried")
	}
}

func TestARunIsRetriedUnderOneIdempotencyKeyAndACallersKeyWins(t *testing.T) {
	s := newServer(t).on("POST", "/api/v1/agents/a/runs", js(503, map[string]any{"error": "unavailable"}), js(201, map[string]any{"links": map[string]string{}}))
	c := s.client()
	if _, err := c.Agents.Runs.Create(ctx, "a", &StartRun{Input: "x"}, nil); err != nil {
		t.Fatal(err)
	}
	k1, k2 := s.Seen[0].Header.Get("Idempotency-Key"), s.Seen[1].Header.Get("Idempotency-Key")
	if len(s.Seen) != 2 || k1 == "" || k1 != k2 {
		t.Fatal(k1, k2)
	}
	if _, err := c.Agents.Runs.Create(ctx, "a", &StartRun{Input: "x"}, &AgentsRunsCreateParams{IdempotencyKey: Ptr("mine")}); err != nil {
		t.Fatal(err)
	}
	if s.Seen[len(s.Seen)-1].Header.Get("Idempotency-Key") != "mine" {
		t.Fatal("the caller's key was replaced")
	}
}

// -- refresh --------------------------------------------------------------------------------------------------------

// theftAware: a refresh token presented twice is theft and every later refresh is refused, as the real server's.
func theftAware(t *testing.T) (*server, *atomic.Int32, *atomic.Bool) {
	s := newServer(t)
	var mu sync.Mutex
	spent := map[string]bool{}
	var refreshes atomic.Int32
	var theft atomic.Bool
	valid := ""
	s.on("POST", "/api/v1/auth/refresh", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Refresh string `json:"refresh_token"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		mu.Lock()
		defer mu.Unlock()
		if spent[in.Refresh] {
			theft.Store(true)
			js(401, map[string]any{"error": "invalid_token", "detail": "reuse"})(w, r)
			return
		}
		spent[in.Refresh] = true
		n := refreshes.Add(1)
		time.Sleep(20 * time.Millisecond)
		valid = jwt(30 * time.Minute)
		js(200, map[string]any{"access_token": valid, "refresh_token": fmt.Sprintf("r%d", n), "role": "User"})(w, r)
	})
	s.on("GET", "/api/v1/automation/sessions", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		ok := valid != "" && r.Header.Get("Authorization") == "Bearer "+valid
		mu.Unlock()
		if !ok {
			js(401, map[string]any{"error": "unauthenticated", "detail": "expired"})(w, r)
			return
		}
		js(200, sessionsPage(0, 0, 0))(w, r)
	})
	return s, &refreshes, &theft
}

func TestConcurrentCallersWithAnExpiredTokenRefreshExactlyOnce(t *testing.T) {
	s, refreshes, theft := theftAware(t)
	c, _ := New(WithBaseURL(s.srv.URL), WithTokens("expired.token.x", "r0"))
	var wg sync.WaitGroup
	errs := make(chan error, 12)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := c.Sessions.List(ctx, nil)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if refreshes.Load() != 1 || theft.Load() {
		t.Fatalf("refreshes=%d theft=%v", refreshes.Load(), theft.Load())
	}
}

func TestATokenNearItsOwnExpiryIsRefreshedBeforeTheCall(t *testing.T) {
	s, refreshes, _ := theftAware(t)
	c, _ := New(WithBaseURL(s.srv.URL), WithTokens(jwt(10*time.Second), "r0"))
	if _, err := c.Sessions.List(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if refreshes.Load() != 1 || s.count("GET", "/api/v1/automation/sessions") != 1 {
		t.Fatal("the call went out with the stale token first")
	}
}

func TestARefreshTheServerRefusesEndsInThe401NotALoop(t *testing.T) {
	s := newServer(t).
		on("POST", "/api/v1/auth/refresh", js(401, map[string]any{"error": "invalid_token"})).
		on("GET", "/api/v1/automation/sessions", js(401, map[string]any{"error": "unauthenticated", "detail": "expired"}))
	c, _ := New(WithBaseURL(s.srv.URL), WithTokens(jwt(time.Hour), "r0"))
	_, err := c.Sessions.List(ctx, nil)
	if !errors.Is(err, ErrAuthentication) || s.count("POST", "/api/v1/auth/refresh") != 1 || s.count("GET", "/api/v1/automation/sessions") != 1 {
		t.Fatal(err)
	}
}

func TestSignInKeepsTheTokensAndUsesThem(t *testing.T) {
	access := jwt(time.Hour)
	s := newServer(t).
		on("POST", "/api/v1/auth/login", js(200, map[string]any{"access_token": access, "refresh_token": "r0", "role": "User"})).
		on("GET", "/api/v1/automation/sessions", js(200, sessionsPage(0, 0, 0)))
	c, _ := New(WithBaseURL(s.srv.URL))
	if err := c.SignIn(ctx, "a@b.test", "pw", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Sessions.List(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if s.Seen[1].Header.Get("Authorization") != "Bearer "+access || strings.Contains(s.Seen[0].Body, "totp_code") {
		t.Fatalf("%v %s", s.Seen[1].Header, s.Seen[0].Body)
	}
	s.on("POST", "/api/v1/auth/login", js(401, map[string]any{"error": "totp_required", "detail": map[string]any{"methods": []string{"totp"}}}))
	if err := c.SignIn(ctx, "a@b.test", "pw", ""); !errors.Is(err, ErrTotpRequired) {
		t.Fatal(err)
	}
}

func TestTheClientNeedsABaseURLAndNotBothCredentials(t *testing.T) {
	t.Setenv("KYNON_BASE_URL", "")
	t.Setenv("KYNON_API_KEY", "")
	t.Setenv("DAA_API_KEY", "")
	if _, err := New(WithAPIKey("k")); err == nil {
		t.Fatal("no base url accepted")
	}
	if _, err := New(WithBaseURL("http://x.test"), WithAPIKey("k"), WithTokens("a", "r")); err == nil {
		t.Fatal("both credentials accepted")
	}
	t.Setenv("KYNON_BASE_URL", "http://env.test/")
	t.Setenv("DAA_API_KEY", "kyn_env_k")
	c, err := New()
	if err != nil || c.baseURL != "http://env.test" || c.tokens.apiKey != "kyn_env_k" {
		t.Fatal(c, err)
	}
}

// -- pagination -----------------------------------------------------------------------------------------------------

func TestOffsetWithTotalPagesUntilTheTotal(t *testing.T) {
	s := newServer(t)
	s.on("GET", "/api/v1/automation/sessions", func(w http.ResponseWriter, r *http.Request) {
		var off int
		fmt.Sscan(r.URL.Query().Get("offset"), &off)
		js(200, sessionsPage(min(2, 5-off), off, 5))(w, r)
	})
	var got []string
	for item, err := range s.client().Sessions.ListAll(ctx, &SessionsListParams{Limit: Ptr(int64(2))}) {
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, item.SessionID)
	}
	if strings.Join(got, ",") != "s0,s1,s2,s3,s4" || s.count("GET", "/api/v1/automation/sessions") != 3 {
		t.Fatal(got)
	}
}

func TestABareListEndsAtAnEmptyPage(t *testing.T) {
	s := newServer(t)
	s.on("GET", "/api/v1/workflow/runs", func(w http.ResponseWriter, r *http.Request) {
		var off int
		fmt.Sscan(r.URL.Query().Get("offset"), &off)
		var runs []map[string]any
		for i := off; i < min(off+3, 7); i++ {
			runs = append(runs, map[string]any{"run_id": fmt.Sprintf("r%d", i)})
		}
		js(200, runs)(w, r)
	})
	n := 0
	for _, err := range s.client().Workflow.Runs.ListAll(ctx, nil) {
		if err != nil {
			t.Fatal(err)
		}
		n++
	}
	if n != 7 {
		t.Fatal(n)
	}
}

func TestNextOffsetDecidesWhereAPageGoesNext(t *testing.T) {
	s := newServer(t)
	s.on("GET", "/api/v1/automation/sessions/search", func(w http.ResponseWriter, r *http.Request) {
		var off int
		fmt.Sscan(r.URL.Query().Get("offset"), &off)
		var next any
		if off < 20 {
			next = off + 10
		}
		js(200, map[string]any{"query": "q", "scanned": 1, "complete": off >= 20, "next_offset": next,
			"results": []map[string]any{{"session_id": fmt.Sprintf("x%d", off), "title": "t", "matches": []any{}, "more": 0}}})(w, r)
	})
	var got []string
	for item, err := range s.client().Sessions.SearchAll(ctx, &SessionsSearchParams{Q: "q"}) {
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, item.SessionID)
	}
	if strings.Join(got, ",") != "x0,x10,x20" {
		t.Fatal(got)
	}
}

func TestACursorIsHandedBackUntilNone(t *testing.T) {
	s := newServer(t)
	s.on("GET", "/api/v1/sources/box/browse", func(w http.ResponseWriter, r *http.Request) {
		next := map[string]any{"": "c1", "c1": "c2", "c2": nil}[r.URL.Query().Get("cursor")]
		js(200, map[string]any{"items": []map[string]any{{"name": "f"}}, "next_cursor": next})(w, r)
	})
	n := 0
	for _, err := range s.client().Sources.Browse.ListAll(ctx, "box", nil) {
		if err != nil {
			t.Fatal(err)
		}
		n++
	}
	if n != 3 {
		t.Fatal(n)
	}
}

func TestAnEmptyPageStopsTheIteratorWhateverTheTotalSays(t *testing.T) {
	s := newServer(t).on("GET", "/api/v1/automation/sessions", js(200, sessionsPage(0, 0, 99)))
	for _, err := range s.client().Sessions.ListAll(ctx, nil) {
		t.Fatal("an item", err)
	}
	if s.count("GET", "/api/v1/automation/sessions") != 1 {
		t.Fatal("asked again")
	}
}

func TestAPageErrorEndsTheIterationWithTheError(t *testing.T) {
	s := newServer(t).on("GET", "/api/v1/automation/sessions", js(404, map[string]any{"error": "not_found"}))
	var last error
	for _, err := range s.client().Sessions.ListAll(ctx, nil) {
		last = err
	}
	if !errors.Is(last, ErrNotFound) {
		t.Fatal(last)
	}
}

// -- the chat stream ------------------------------------------------------------------------------------------------

func sse(frames ...[2]string) string {
	var b strings.Builder
	for _, f := range frames {
		fmt.Fprintf(&b, "event: %s\ndata: %s\n\n", f[0], f[1])
	}
	return b.String()
}

var chatFrames = [][2]string{
	{"turn", `{"type":"turn","turn_id":"t1"}`},
	{"model", `{"type":"model","model":"m"}`},
	{"active_skills", `{"type":"active_skills","active_skills":[]}`},
	{"message", `"Hel"`},
	{"message", `"lo"`},
	{"plan", `{"type":"plan","steps":["a","b"],"done":0}`},
	{"tool_start", `{"type":"tool_start","name":"t"}`},
	{"tool_end", `{"type":"tool_end","name":"t","status":"success"}`},
	{"something_new", `{"type":"something_new","x":1}`},
	{"done", `{"type":"done","answer_seq":4}`},
}

func TestTheChatStreamIsTypedEventsInOrderWithTokensAndUnknowns(t *testing.T) {
	s := newServer(t).on("POST", "/api/v1/automation/chat/stream", raw(200, "text/event-stream", ": heartbeat\n\n"+sse(chatFrames...)))
	var types []string
	var text strings.Builder
	var all []ChatEvent
	for ev, err := range s.client().Chat.Stream(ctx, &StreamChatRequest{Query: "hi"}) {
		if err != nil {
			t.Fatal(err)
		}
		types = append(types, fmt.Sprintf("%T", ev))
		if m, ok := ev.(*MessageEvent); ok {
			text.WriteString(m.Content)
		}
		all = append(all, ev)
	}
	want := "*kynon.TurnEvent *kynon.ModelEvent *kynon.ActiveSkillsEvent *kynon.MessageEvent *kynon.MessageEvent *kynon.PlanEvent *kynon.ToolStartEvent *kynon.ToolEndEvent *kynon.UnknownEvent *kynon.DoneEvent"
	if strings.Join(types, " ") != want || text.String() != "Hello" {
		t.Fatal(types)
	}
	if all[7].(*ToolEndEvent).Status != "success" || *all[9].(*DoneEvent).AnswerSeq != 4 || len(all[5].(*PlanEvent).Steps) != 2 {
		t.Fatal("event fields lost")
	}
	if u := all[8].(*UnknownEvent); u.Type != "something_new" || u.Data["x"].(float64) != 1 || u.EventType() != "something_new" {
		t.Fatal(u)
	}
	if s.Seen[0].Header.Get("Accept") != "text/event-stream" || !strings.Contains(s.Seen[0].Body, `"query":"hi"`) {
		t.Fatal(s.Seen[0])
	}
}

func TestAStreamThatDropsNamesTheTurnAndIsNotReSent(t *testing.T) {
	s := newServer(t)
	s.on("POST", "/api/v1/automation/chat/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Content-Length", "100000") // promise more than is sent: the read fails
		_, _ = io.WriteString(w, sse(chatFrames[:4]...))
	})
	var types []string
	var last error
	for ev, err := range s.client().Chat.Stream(ctx, &StreamChatRequest{Query: "hi"}) {
		if err != nil {
			last = err
			break
		}
		types = append(types, ev.EventType())
	}
	var si *StreamInterruptedError
	if !errors.As(last, &si) || si.TurnID != "t1" || strings.Join(types, ",") != "turn,model,active_skills,message" {
		t.Fatal(last, types)
	}
	if s.count("POST", "/api/v1/automation/chat/stream") != 1 {
		t.Fatal("the turn was re-sent")
	}
}

func TestAStreamThatEndsWithoutDoneIsInterrupted(t *testing.T) {
	s := newServer(t).on("POST", "/api/v1/automation/chat/stream", raw(200, "text/event-stream", sse(chatFrames[:2]...)))
	var last error
	for _, err := range s.client().Chat.Stream(ctx, &StreamChatRequest{Query: "hi"}) {
		last = err
	}
	var si *StreamInterruptedError
	if !errors.As(last, &si) || si.TurnID != "t1" {
		t.Fatal(last)
	}
}

func TestErrorEventsAreEventsAndARefusedStreamFailsBeforeAny(t *testing.T) {
	frames := [][2]string{{"error", `{"type":"error","content":"boom"}`}, {"done", `{"type":"done","error":"boom"}`}}
	s := newServer(t).on("POST", "/api/v1/automation/chat/stream", raw(200, "text/event-stream", sse(frames...)))
	var evs []ChatEvent
	for ev, err := range s.client().Chat.Stream(ctx, &StreamChatRequest{Query: "hi"}) {
		if err != nil {
			t.Fatal(err)
		}
		evs = append(evs, ev)
	}
	if evs[0].(*ErrorEvent).Content != "boom" || evs[1].(*DoneEvent).Error != "boom" {
		t.Fatal(evs)
	}
	s.on("POST", "/api/v1/automation/chat/stream", js(429, map[string]any{"error": "rate_limited", "detail": "slow"}, "Retry-After", "7"))
	n, var_ := 0, error(nil)
	for _, err := range s.client().Chat.Stream(ctx, &StreamChatRequest{Query: "hi"}) {
		n++
		var_ = err
	}
	var api *APIError
	if n != 1 || !errors.As(var_, &api) || !errors.Is(var_, ErrRateLimited) || api.RetryAfter != 7*time.Second {
		t.Fatal(n, var_)
	}
	if s.count("POST", "/api/v1/automation/chat/stream") != 2 {
		t.Fatal("a refused stream was retried")
	}
}

func TestBreakingOutOfAStreamClosesIt(t *testing.T) {
	s := newServer(t).on("POST", "/api/v1/automation/chat/stream", raw(200, "text/event-stream", sse(chatFrames...)))
	n := 0
	for _, err := range s.client().Chat.Stream(ctx, &StreamChatRequest{Query: "hi"}) {
		if err != nil {
			t.Fatal(err)
		}
		if n++; n == 2 {
			break
		}
	}
	if n != 2 {
		t.Fatal(n)
	}
}

func TestAnotherEventStreamYieldsRawFrames(t *testing.T) {
	s := newServer(t).on("GET", "/api/v1/workflow/runs/r1/events", raw(200, "text/event-stream", "id: 3\nevent: step\ndata: {\"a\": 1}\n\nevent: end\ndata: ok\n\n"))
	var got []SSEEvent
	for ev, err := range s.client().Workflow.Runs.Events.List(ctx, "r1", nil) {
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, ev)
	}
	if len(got) != 2 || got[0].Event != "step" || got[0].ID != "3" || got[0].Data.(map[string]any)["a"].(float64) != 1 || got[1].Data != "ok" {
		t.Fatal(got)
	}
}

func TestFramesHandleCRLFCommentsAndAFinalFrameWithoutABlankLine(t *testing.T) {
	var got []frame
	for f, err := range frames(strings.NewReader(": hb\r\nevent: a\r\ndata: 1\r\ndata: 2\r\n\r\nevent: b\ndata: 3")) {
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, f)
	}
	if len(got) != 2 || got[0].data != "1\n2" || got[0].event != "a" || got[1].data != "3" {
		t.Fatal(got)
	}
}
