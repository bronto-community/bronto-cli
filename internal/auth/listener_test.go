package auth

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func newTestListener(t *testing.T) (*Listener, string) {
	t.Helper()
	key, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	state, _ := NewState()
	l, err := Listen(key, state, 0)
	if err != nil {
		t.Fatal(err)
	}
	return l, state
}

// callbackURL builds what the web app redirects the browser to.
func callbackURL(t *testing.T, l *Listener, state string, h Handoff) string {
	t.Helper()
	s, err := Seal(PublicKeyParam(l.key), state, h)
	if err != nil {
		t.Fatal(err)
	}
	q := url.Values{"state": {state}, "epk": {s.EPK}, "iv": {s.IV}, "ct": {s.CT}}
	return l.RedirectURI() + "?" + q.Encode()
}

func get(t *testing.T, u string) (int, string) {
	t.Helper()
	resp, err := http.Get(u) // #nosec G107 -- test listener on 127.0.0.1
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

type waitResult struct {
	h   *Handoff
	err error
}

func startWait(ctx context.Context, l *Listener) chan waitResult {
	ch := make(chan waitResult, 1)
	go func() {
		h, err := l.Wait(ctx)
		ch <- waitResult{h, err}
	}()
	return ch
}

func TestRedirectURIIsLoopbackCallback(t *testing.T) {
	l, _ := newTestListener(t)
	defer func() { _ = l.Close() }()
	u, err := url.Parse(l.RedirectURI())
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Path != "/callback" || u.Port() == "" {
		t.Fatalf("redirect URI %q", l.RedirectURI())
	}
}

func TestWaitSuccess(t *testing.T) {
	l, state := newTestListener(t)
	ch := startWait(context.Background(), l)
	status, body := get(t, callbackURL(t, l, state, validHandoff()))
	if status != http.StatusOK || !strings.Contains(body, "You can close this tab") {
		t.Fatalf("%d %s", status, body)
	}
	r := <-ch
	if r.err != nil || r.h.RefreshToken != "rt-secret" {
		t.Fatalf("%+v %v", r.h, r.err)
	}
	// The server is gone once Wait returns.
	if _, err := net.DialTimeout("tcp", l.ln.Addr().String(), time.Second); err == nil {
		t.Fatal("listener still accepting after Wait returned")
	}
}

func TestWrongStateIsRefusedAndWaitContinues(t *testing.T) {
	l, state := newTestListener(t)
	ch := startWait(context.Background(), l)
	status, _ := get(t, callbackURL(t, l, "not-the-state", validHandoff()))
	if status != http.StatusBadRequest {
		t.Fatalf("wrong state: status %d", status)
	}
	status, _ = get(t, l.RedirectURI()) // no state at all
	if status != http.StatusBadRequest {
		t.Fatalf("missing state: status %d", status)
	}
	select {
	case r := <-ch:
		t.Fatalf("wait ended on a wrong state: %v", r.err)
	case <-time.After(50 * time.Millisecond):
	}
	if status, _ := get(t, callbackURL(t, l, state, validHandoff())); status != http.StatusOK {
		t.Fatalf("real callback: status %d", status)
	}
	if r := <-ch; r.err != nil {
		t.Fatal(r.err)
	}
}

func TestErrorParamEndsWait(t *testing.T) {
	l, state := newTestListener(t)
	ch := startWait(context.Background(), l)
	q := url.Values{"state": {state}, "error": {"access_denied"}, "error_description": {"<b>cancelled</b>"}}
	status, body := get(t, l.RedirectURI()+"?"+q.Encode())
	if status != http.StatusBadRequest {
		t.Fatalf("status %d", status)
	}
	if strings.Contains(body, "<b>") {
		t.Fatalf("error_description not escaped: %s", body)
	}
	r := <-ch
	if !IsCallbackError(r.err, "access_denied") {
		t.Fatalf("want access_denied, got %v", r.err)
	}
}

func TestBadHandoffEndsWait(t *testing.T) {
	l, state := newTestListener(t)
	ch := startWait(context.Background(), l)
	q := url.Values{"state": {state}, "epk": {"x"}, "iv": {"x"}, "ct": {"x"}}
	if status, _ := get(t, l.RedirectURI()+"?"+q.Encode()); status != http.StatusBadRequest {
		t.Fatalf("status %d", status)
	}
	if r := <-ch; !errors.Is(r.err, ErrBadHandoff) {
		t.Fatalf("want ErrBadHandoff, got %v", r.err)
	}
}

func TestWaitHonoursContext(t *testing.T) {
	l, _ := newTestListener(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := l.Wait(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want deadline exceeded, got %v", err)
	}
	if _, err := net.DialTimeout("tcp", l.ln.Addr().String(), time.Second); err == nil {
		t.Fatal("listener still accepting after timeout")
	}
}

// The handler alone, for what the browser sees on requests that aren't a
// first, valid callback.
func TestHandlerRefusals(t *testing.T) {
	l, state := newTestListener(t)
	defer func() { _ = l.Close() }()
	serve := func(method, target string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		l.ServeHTTP(rec, httptest.NewRequest(method, target, nil))
		return rec
	}
	if rec := serve(http.MethodGet, "/favicon.ico"); rec.Code != http.StatusNotFound {
		t.Fatalf("other path: %d", rec.Code)
	}
	if rec := serve(http.MethodPost, "/callback?state="+state); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST: %d", rec.Code)
	}

	s, _ := Seal(PublicKeyParam(l.key), state, validHandoff())
	target := "/callback?" + url.Values{"state": {state}, "epk": {s.EPK}, "iv": {s.IV}, "ct": {s.CT}}.Encode()
	first := serve(http.MethodGet, target)
	if first.Code != http.StatusOK {
		t.Fatalf("first: %d", first.Code)
	}
	for _, h := range []string{"Cache-Control", "Referrer-Policy", "Content-Security-Policy"} {
		if first.Header().Get(h) == "" {
			t.Errorf("missing %s header", h)
		}
	}
	if rec := serve(http.MethodGet, target); rec.Code != http.StatusGone {
		t.Fatalf("replay: %d", rec.Code)
	}
}
