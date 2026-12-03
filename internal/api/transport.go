package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/bronto-community/bronto-cli/internal/clierr"
)

// TokenSource returns a currently valid bearer token, refreshing it when
// needed. It must be safe for concurrent use.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// IdempotentHint marks a POST as safe to retry (search queries are
// reads in POST clothing). The header is internal — stripped before the
// request leaves the transport.
const IdempotentHint = "X-Bronto-Cli-Idempotent"

// Transport adds auth + User-Agent headers and retries idempotent requests
// on 429/502/503/504, honoring Retry-After. GET/HEAD are always eligible;
// POSTs opt in via IdempotentHint.
type Transport struct {
	APIKey string
	// BearerToken, when set, is sent as Authorization: Bearer instead of
	// the API key header: a browser-login session's ID token.
	BearerToken string
	// BearerSource, when set, supplies the bearer token for each attempt
	// instead of BearerToken, so a long-running command (tail, exports
	// --wait) can refresh a session's short-lived token as it goes. An
	// error from it fails the request with that error.
	BearerSource TokenSource
	UserAgent    string
	Base         http.RoundTripper
	MaxRetries   int
	Sleep        func(time.Duration) // injectable for tests; nil = time.Sleep
}

func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.Base
	if base == nil {
		base = http.DefaultTransport
	}

	idempotent := req.Method == http.MethodGet || req.Method == http.MethodHead ||
		req.Header.Get(IdempotentHint) == "true"
	replayable := req.Body == nil || req.GetBody != nil

	body := req.Body
	var resp *http.Response
	var err error
	for attempt := 0; ; attempt++ {
		attemptReq := req.Clone(req.Context())
		attemptReq.Body = body
		attemptReq.Header.Del(IdempotentHint)
		switch {
		case t.BearerSource != nil:
			tok, err := t.BearerSource.Token(req.Context())
			if err != nil {
				return nil, err
			}
			attemptReq.Header.Set("Authorization", "Bearer "+tok)
		case t.BearerToken != "":
			attemptReq.Header.Set("Authorization", "Bearer "+t.BearerToken)
		default:
			attemptReq.Header.Set("X-BRONTO-API-KEY", t.APIKey)
		}
		attemptReq.Header.Set("User-Agent", t.UserAgent)

		resp, err = base.RoundTrip(attemptReq)
		if err != nil {
			return nil, err
		}
		if !idempotent || !replayable || attempt >= t.MaxRetries || !retryableStatus(resp.StatusCode) {
			return resp, nil
		}
		_ = resp.Body.Close()

		if req.GetBody != nil {
			body, err = req.GetBody()
			if err != nil {
				return nil, err
			}
		}

		if err := t.wait(req, retryDelay(resp, attempt)); err != nil {
			return nil, err
		}
	}
}

// wait blocks for d, or returns early with the context's error if req's
// context is canceled first. If Sleep is set (tests), it is used unconditionally
// and is not context-aware.
func (t *Transport) wait(req *http.Request, d time.Duration) error {
	if t.Sleep != nil {
		t.Sleep(d)
		return nil
	}
	select {
	case <-time.After(d):
		return nil
	case <-req.Context().Done():
		return req.Context().Err()
	}
}

func retryableStatus(s int) bool {
	return s == http.StatusTooManyRequests || s == http.StatusBadGateway ||
		s == http.StatusServiceUnavailable || s == http.StatusGatewayTimeout
}

func retryDelay(resp *http.Response, attempt int) time.Duration {
	d := computeRetryDelay(resp, attempt)
	if d > 30*time.Second {
		d = 30 * time.Second
	}
	return d
}

func computeRetryDelay(resp *http.Response, attempt int) time.Duration {
	if ra := resp.Header.Get("Retry-After"); ra != "" {
		if secs, err := strconv.Atoi(ra); err == nil {
			if secs < 0 {
				return 0
			}
			return time.Duration(secs) * time.Second
		}
		if t, err := http.ParseTime(ra); err == nil {
			if d := time.Until(t); d > 0 {
				return d
			}
			return 0
		}
	}
	return time.Duration(500*(1<<attempt)) * time.Millisecond
}

// NewHTTPClient returns the Bronto API client. Its base transport is
// OpenTelemetry-instrumented, below the retry loop: every attempt gets its
// own client span and W3C traceparent header. Spans are named "{method}
// {url.template}" (see SpanName). With tracing off (the default) the spans
// are no-ops, and traceparent is only sent when the caller passed one in
// via TRACEPARENT.
func NewHTTPClient(apiKey, version string) *http.Client {
	return &http.Client{
		Timeout:       30 * time.Second,
		CheckRedirect: refuseCrossHostRedirect,
		Transport: &Transport{
			APIKey:     apiKey,
			UserAgent:  UserAgent(version),
			MaxRetries: 2,
			Base:       newTracingTransport(http.DefaultTransport),
		},
	}
}

// UserAgent is the User-Agent the CLI sends to Bronto, for example
// "bronto-cli/0.7.0 (darwin; arm64)". The backend tells CLI traffic apart
// by the "bronto-cli/" prefix; the comment names the platform the binary
// was built for.
func UserAgent(version string) string {
	return fmt.Sprintf("bronto-cli/%s (%s; %s)", version, runtime.GOOS, runtime.GOARCH)
}

// refuseCrossHostRedirect stops the client before it follows a redirect to
// a different host. The API key is attached per-hop inside
// Transport.RoundTrip as the custom X-BRONTO-API-KEY header, which
// net/http does NOT strip on cross-domain redirects (its stripping only
// covers Authorization/Cookie/etc. set on the original request), so a
// redirect to an attacker host would otherwise carry the key. Same-host
// redirects (the only kind Bronto's API issues) still follow normally,
// unless they downgrade https to http: that would send the key in
// cleartext. 2026-07-23 audit.
func refuseCrossHostRedirect(req *http.Request, via []*http.Request) error {
	if len(via) == 0 {
		return nil
	}
	if req.URL.Host != via[0].URL.Host {
		return fmt.Errorf("refusing to follow cross-host redirect to %q (would leak the API key); "+
			"if this endpoint is legitimate, set base_url to it directly", req.URL.Host)
	}
	if via[0].URL.Scheme == "https" && req.URL.Scheme != "https" {
		return fmt.Errorf("refusing to follow redirect from https to %s://%s (would send the API key in cleartext)",
			req.URL.Scheme, req.URL.Host)
	}
	if len(via) >= 10 {
		return fmt.Errorf("stopped after 10 redirects")
	}
	return nil
}

// IngestionKeyHint explains the usual cause of a 403 from the management
// API: an ingestion-only key, which is accepted but lacks the role.
const IngestionKeyHint = "You are likely using an ingestion key. This CLI needs a management key (Settings → API Keys in the Bronto UI)."

// ErrorFromStatus maps a non-2xx API response to a typed error. Nil for 2xx.
func ErrorFromStatus(status int, body []byte) *clierr.Error {
	if status >= 200 && status < 300 {
		return nil
	}
	msg := fmt.Sprintf("Bronto API returned %d", status)
	var apiMsg struct {
		Message string `json:"message"`
		Details string `json:"details"`
	}
	if err := json.Unmarshal(body, &apiMsg); err == nil && (apiMsg.Message != "" || apiMsg.Details != "") {
		// Live Bronto errors carry "details"; some shapes use "message".
		// Either beats echoing the whole upstream JSON blob at the user.
		detail := apiMsg.Message
		if detail == "" {
			detail = apiMsg.Details
		}
		msg = fmt.Sprintf("Bronto API returned %d: %s", status, detail)
	} else if trimmed := strings.TrimSpace(string(body)); trimmed != "" {
		// No recognizable message field: surface a snippet of the raw body —
		// validation errors often arrive in other shapes, and hiding them
		// leaves users (and CI) debugging blind.
		if len(trimmed) > 300 {
			trimmed = trimmed[:300] + "…"
		}
		msg = fmt.Sprintf("Bronto API returned %d: %s", status, trimmed)
	}
	switch {
	case status == http.StatusUnauthorized:
		return clierr.New("auth_invalid_key", msg).
			WithHint("The key was not accepted: it may be mistyped, revoked, or for another account or region. " +
				"Run 'bronto auth login' to store a valid key, or set BRONTO_API_KEY. 'bronto auth status' shows what is configured.")
	case status == http.StatusForbidden:
		return clierr.New("auth_insufficient_role", msg).
			WithHint(IngestionKeyHint).
			WithDocs("https://docs.bronto.io/api-reference/api-keys/overview")
	case status == http.StatusNotFound:
		return clierr.New("resource_not_found", msg)
	case status == http.StatusTooManyRequests:
		return clierr.New("rate_limited", msg).WithRetryable()
	case status >= 500:
		return clierr.New("api_server_error", msg).WithRetryable()
	default:
		return clierr.New("api_error", msg)
	}
}
