// Command livegate is the Go SDK's runner of the shared live scenario (live/scenario.json): it drives the legs against a
// RUNNING deployment as a throwaway account the caller made, and prints one JSON line per leg. The backend's
// tests/live/live_gate_sdk_runner.py runs it and judges the lines.
//
//	KYNON_GATE_BASE_URL=http://host:8001 KYNON_GATE_EMAIL=... KYNON_GATE_PASSWORD=... KYNON_GATE_RUN_TAG=... go run ./cmd/livegate
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	kynon "github.com/GenAI-Resonance/kynon-sdks/go"
)

// counter counts the requests that cross the transport and tags every one with the run's tag.
type counter struct {
	tag      string
	mu       sync.Mutex
	requests []string // "METHOD path"
}

func (c *counter) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	if c.tag != "" {
		r.Header.Set("X-Run-Tag", c.tag)
	}
	c.mu.Lock()
	c.requests = append(c.requests, r.Method+" "+r.URL.Path)
	c.mu.Unlock()
	return http.DefaultTransport.RoundTrip(r)
}

func (c *counter) count(what string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, r := range c.requests {
		if r == what {
			n++
		}
	}
	return n
}

func leg(id string, ok bool, detail string) {
	line, _ := json.Marshal(map[string]any{"leg": id, "ok": ok, "detail": detail})
	fmt.Println(string(line))
}

func must(err error, what string) {
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", what, err)
		os.Exit(3)
	}
}

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	base, email, password := os.Getenv("KYNON_GATE_BASE_URL"), os.Getenv("KYNON_GATE_EMAIL"), os.Getenv("KYNON_GATE_PASSWORD")
	if base == "" || email == "" || password == "" {
		fmt.Fprintln(os.Stderr, "NOTHING MEASURED: KYNON_GATE_BASE_URL, KYNON_GATE_EMAIL and KYNON_GATE_PASSWORD are required")
		os.Exit(2)
	}
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e9)
	tr := &counter{tag: os.Getenv("KYNON_GATE_RUN_TAG")}
	hc := func() *http.Client { return &http.Client{Transport: tr} }

	c, err := kynon.New(kynon.WithBaseURL(base), kynon.WithHTTPClient(hc()), kynon.WithTimeout(10*time.Minute))
	must(err, "new")
	if err := c.SignIn(ctx, email, password, ""); err != nil {
		if errors.Is(err, kynon.ErrTermsNotAccepted) {
			fmt.Fprintln(os.Stderr, "NOTHING MEASURED: the throwaway has not accepted the Terms")
			os.Exit(2)
		}
		must(err, "sign in")
	}
	leg("signin", true, "signed in")

	// 1. a chat turn on the stream
	session, err := c.Sessions.Create(ctx, &kynon.SessionCreateRequest{Title: kynon.Ptr("sdk gate " + suffix)})
	must(err, "create session")
	sid := session.SessionID
	var kinds, starts, ends []string
	var streamErr error
	for ev, err := range c.Chat.Stream(ctx, &kynon.StreamChatRequest{
		Query:     "Make a two-step plan with your plan tool, then add 6 and 7 with the python tool.",
		SessionID: &sid,
	}) {
		if err != nil {
			streamErr = err
			break
		}
		kinds = append(kinds, ev.EventType())
		switch e := ev.(type) {
		case *kynon.ToolStartEvent:
			starts = append(starts, e.Name)
		case *kynon.ToolEndEvent:
			ends = append(ends, e.Name)
		}
	}
	okStream := streamErr == nil && len(kinds) > 0 && kinds[0] == "turn" && kinds[len(kinds)-1] == "done"
	leg("chat_stream", okStream, fmt.Sprintf("%d events, error %v", len(kinds), streamErr))
	leg("tool_pairs", sameStrings(starts, ends), fmt.Sprint(starts))
	stored, err := c.Sessions.Get(ctx, sid)
	must(err, "read the session back")
	leg("turn_stored", len(stored.Messages) >= 2, fmt.Sprintf("%d messages", len(stored.Messages)))

	// 2. pagination past the first page
	for i := 0; i < 3; i++ {
		_, err := c.Sessions.Create(ctx, &kynon.SessionCreateRequest{Title: kynon.Ptr(fmt.Sprintf("sdk page %s %d", suffix, i))})
		must(err, "create chat")
	}
	before := tr.count("GET /api/v1/automation/sessions")
	found := map[string]bool{}
	for s, err := range c.Sessions.ListAll(ctx, &kynon.SessionsListParams{Limit: kynon.Ptr(int64(2))}) {
		must(err, "list all")
		found[s.SessionID] = true
	}
	pages := tr.count("GET /api/v1/automation/sessions") - before
	leg("pagination_pages", pages >= 2 && found[sid], fmt.Sprintf("%d pages", pages))
	all, err := c.Sessions.List(ctx, &kynon.SessionsListParams{Limit: kynon.Ptr(int64(200))})
	must(err, "list")
	titles := map[string]bool{}
	for _, s := range all.Sessions {
		titles[s.Title] = true
	}
	allFound := len(found) >= 4
	for i := 0; i < 3; i++ {
		allFound = allFound && titles[fmt.Sprintf("sdk page %s %d", suffix, i)]
	}
	leg("pagination_all", allFound, fmt.Sprintf("%d chats reached", len(found)))

	// 3. a key reaches what it reaches; a typed refusal where a person is needed
	keys, err := c.Developers.Keys.List(ctx, nil)
	must(err, "list keys")
	scopes := keys.Scopes
	if len(scopes) > 3 {
		scopes = scopes[:3]
	}
	issued, err := c.Developers.Keys.Create(ctx, &kynon.CreateKey{Name: "sdk gate " + suffix, Scopes: scopes, CurrentPassword: &password})
	must(err, "create key")
	kc, err := kynon.New(kynon.WithBaseURL(base), kynon.WithAPIKey(issued.Token), kynon.WithHTTPClient(hc()))
	must(err, "key client")
	list, err := kc.Sessions.List(ctx, nil)
	leg("key_reads", err == nil && len(list.Sessions) >= 4, fmt.Sprintf("%v", err))
	_, err = kc.Developers.Keys.Create(ctx, &kynon.CreateKey{Name: "no", Scopes: scopes[:1], CurrentPassword: &password})
	var api *kynon.APIError
	leg("key_refused", errors.Is(err, kynon.ErrKeyNotAllowed) && errors.As(err, &api) && api.Status == 403, fmt.Sprintf("%v", err))

	// 4. a typed error
	_, err = c.Sessions.Get(ctx, "nope-"+suffix)
	leg("not_found", errors.Is(err, kynon.ErrNotFound) && errors.As(err, &api) && api.Status == 404, fmt.Sprintf("%v", err))

	// 5. single-flight refresh under concurrency: a stale access token and the real refresh token
	refresh := refreshToken(ctx, tr, base, email, password)
	racing, err := kynon.New(kynon.WithBaseURL(base), kynon.WithTokens("stale."+suffix, refresh), kynon.WithHTTPClient(hc()))
	must(err, "racing client")
	refreshesBefore := tr.count("POST /api/v1/auth/refresh")
	var failed atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, err := racing.Sessions.List(ctx, nil); err != nil {
				failed.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	leg("refresh_calls", failed.Load() == 0, fmt.Sprintf("%d of 8 failed", failed.Load()))
	leg("refresh_single_flight", tr.count("POST /api/v1/auth/refresh")-refreshesBefore == 1, fmt.Sprintf("%d refreshes", tr.count("POST /api/v1/auth/refresh")-refreshesBefore))
	time.Sleep(time.Second)
	again, err := racing.Sessions.List(ctx, nil)
	leg("still_signed_in", err == nil && len(again.Sessions) >= 4, fmt.Sprintf("%v", err))
}

// refreshToken signs in a second time, with a client of its own, only to hold a refresh token to race with: the first
// client's pair is not touched.
func refreshToken(ctx context.Context, tr *counter, base, email, password string) string {
	body, _ := json.Marshal(map[string]string{"email": email, "password": password})
	req, _ := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(base, "/")+"/api/v1/auth/login", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Transport: tr}).Do(req)
	must(err, "second sign-in")
	defer resp.Body.Close()
	var out struct {
		Refresh string `json:"refresh_token"`
	}
	must(json.NewDecoder(resp.Body).Decode(&out), "second sign-in answer")
	if out.Refresh == "" {
		must(errors.New("no refresh token"), "second sign-in")
	}
	return out.Refresh
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	m := map[string]int{}
	for _, s := range a {
		m[s]++
	}
	for _, s := range b {
		m[s]--
	}
	for _, n := range m {
		if n != 0 {
			return false
		}
	}
	return true
}
