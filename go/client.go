// Package kynon is Kynon's Go SDK: a client for the platform's public API, generated from its contract
// (contract/public-api.json) with a hand-written core for sign-in, retries, typed errors, pagination and the chat stream.
//
//	client, err := kynon.New(kynon.WithBaseURL("https://kynon.example.com")) // the key from KYNON_API_KEY
//	page, err := client.Sessions.List(ctx, nil)
//	for session, err := range client.Sessions.ListAll(ctx, nil) { ... }
//	for ev, err := range client.Chat.Stream(ctx, &kynon.StreamChatRequest{...}) { ... }
//
// Copyright 2026 GenAI Resonance LLP. Licensed under the Apache License, Version 2.0.
package kynon

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Version is this SDK's own semantic version (sdk-design §4).
const Version = "0.2.0"

// MinAPIVersion is the oldest API version this SDK supports: the one it was generated from. The API only adds in minor
// versions, so a newer minor works (and only lacks the new operations); a new major (1.0) is outside the range.
const MinAPIVersion = "0.139"

// SupportedAPI is the API versions this SDK supports.
const SupportedAPI = ">=0.139,<1.0"

const maxAPIExclusive = "1.0"

var userAgent = "kynon-go/" + Version

// tokens is what the client signs calls with: an API key, or a sign-in token pair.
type tokens struct {
	mu                      sync.Mutex
	apiKey, access, refresh string
}

func (t *tokens) get() (key, access, refresh string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.apiKey, t.access, t.refresh
}

func (t *tokens) setSession(access, refresh string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.apiKey, t.access = "", access
	if refresh != "" {
		t.refresh = refresh
	}
}

// Client is the Kynon API client. Make one with New; it is safe for concurrent use. Each resource is a field:
// client.Sessions, client.Agents.Runs, client.Chat ...
type Client struct {
	*services

	baseURL    string
	http       *http.Client
	maxRetries int
	timeout    time.Duration
	tokens     tokens
	refreshMu  sync.Mutex
	sleep      func(context.Context, time.Duration) error
}

// Option configures New.
type Option func(*config)

type config struct {
	apiKey, baseURL, access, refresh string
	http                             *http.Client
	maxRetries                       int
	timeout                          time.Duration
}

// WithAPIKey signs calls with an API key (default: KYNON_API_KEY, or DAA_API_KEY, from the environment).
func WithAPIKey(key string) Option { return func(c *config) { c.apiKey = key } }

// WithBaseURL is the address of your Kynon deployment (default: KYNON_BASE_URL).
func WithBaseURL(u string) Option { return func(c *config) { c.baseURL = u } }

// WithTokens signs calls with an existing sign-in token pair; the client refreshes it.
func WithTokens(access, refresh string) Option {
	return func(c *config) { c.access, c.refresh = access, refresh }
}

// WithHTTPClient uses your own http.Client (proxies, TLS, tracing). Its Timeout should be zero: a chat stream is long.
func WithHTTPClient(h *http.Client) Option { return func(c *config) { c.http = h } }

// WithMaxRetries is how many times a retryable call is retried on a connection failure, 429 or 503 (default 2).
func WithMaxRetries(n int) Option { return func(c *config) { c.maxRetries = n } }

// WithTimeout bounds each non-streaming call, retries included (default 60 s; 0 for none). Use ctx for a stream.
func WithTimeout(d time.Duration) Option { return func(c *config) { c.timeout = d } }

func env(names ...string) string {
	for _, n := range names {
		if v := os.Getenv(n); v != "" {
			return v
		}
	}
	return ""
}

// New makes a client.
func New(opts ...Option) (*Client, error) {
	cfg := config{maxRetries: 2, timeout: 60 * time.Second}
	for _, o := range opts {
		o(&cfg)
	}
	if cfg.apiKey == "" {
		cfg.apiKey = env("KYNON_API_KEY", "DAA_API_KEY")
	}
	if cfg.baseURL == "" {
		cfg.baseURL = env("KYNON_BASE_URL")
	}
	if cfg.baseURL == "" {
		return nil, errors.New("kynon: a base URL is required (WithBaseURL or KYNON_BASE_URL): the address of your Kynon deployment")
	}
	if cfg.apiKey != "" && (cfg.access != "" || cfg.refresh != "") {
		return nil, errors.New("kynon: give an API key or sign-in tokens, not both")
	}
	if cfg.http == nil {
		cfg.http = &http.Client{}
	}
	c := &Client{
		baseURL: strings.TrimRight(cfg.baseURL, "/"), http: cfg.http, maxRetries: cfg.maxRetries, timeout: cfg.timeout,
		sleep: func(ctx context.Context, d time.Duration) error {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-t.C:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	}
	c.tokens.apiKey, c.tokens.access, c.tokens.refresh = cfg.apiKey, cfg.access, cfg.refresh
	c.services = newServices(c)
	return c, nil
}

// Ptr is a pointer to v, for the optional fields of the request types: &kynon.X{Name: kynon.Ptr("a")}.
func Ptr[T any](v T) *T { return &v }

// SignIn signs in with a password and keeps the tokens (the client renews them, single-flight). With two-step on it
// returns an error that errors.Is(err, ErrTotpRequired): call again with totpCode.
func (c *Client) SignIn(ctx context.Context, email, password, totpCode string) error {
	body := &LoginRequest{Email: email, Password: password}
	if totpCode != "" {
		body.TOTPCode = &totpCode
	}
	answer, err := c.Auth.Login(ctx, body)
	if err != nil {
		return err
	}
	if answer == nil || answer.AccessToken == "" {
		return &ResponseShapeError{Op: "auth.login", Err: errors.New("no access token in the answer")}
	}
	c.tokens.setSession(answer.AccessToken, answer.RefreshToken)
	return nil
}

func majorMinor(v string) (int, int, bool) {
	parts := strings.Split(v, ".")
	if len(parts) < 2 {
		return 0, 0, false
	}
	a, e1 := strconv.Atoi(parts[0])
	b, e2 := strconv.Atoi(parts[1])
	return a, b, e1 == nil && e2 == nil
}

// APIVersionSupported reports whether an API version is in SupportedAPI (an unreadable one is not held against it).
func APIVersionSupported(v string) bool {
	maj, min, ok := majorMinor(v)
	if !ok {
		return true
	}
	loMaj, loMin, _ := majorMinor(MinAPIVersion)
	hiMaj, hiMin, _ := majorMinor(maxAPIExclusive)
	return (maj > loMaj || maj == loMaj && min >= loMin) && (maj < hiMaj || maj == hiMaj && min < hiMin)
}

// CheckAPIVersion returns the server's API version. When it is outside SupportedAPI the version is returned with an
// *UnsupportedAPIError, which a caller may log and carry on from: the SDK is not blocked by it.
func (c *Client) CheckAPIVersion(ctx context.Context) (string, error) {
	info, err := c.Server.Info(ctx)
	if err != nil {
		return "", err
	}
	m, _ := info.(map[string]any)
	got := fmt.Sprint(m["api_version"])
	if m["api_version"] == nil {
		got = ""
	}
	if got != "" && !APIVersionSupported(got) {
		return got, &UnsupportedAPIError{Server: got}
	}
	return got, nil
}
