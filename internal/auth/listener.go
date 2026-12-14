package auth

import (
	"context"
	"crypto/ecdh"
	"crypto/subtle"
	"errors"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"
)

// CallbackError is a sign-in the web app ended with an error parameter,
// such as the person cancelling or their org having CLI login turned off.
type CallbackError struct {
	Code        string // the error parameter, e.g. "access_denied"
	Description string // error_description, from the web app: untrusted text
}

func (e *CallbackError) Error() string {
	if e.Description == "" {
		return e.Code
	}
	return e.Code + ": " + e.Description
}

// Listener is the single-use callback server on 127.0.0.1.
type Listener struct {
	ln    net.Listener
	key   *ecdh.PrivateKey
	state string

	mu       sync.Mutex
	consumed bool
	result   chan result
}

type result struct {
	h   *Handoff
	err error
}

// Listen opens the callback listener on a free 127.0.0.1 port.
func Listen(key *ecdh.PrivateKey, state string, port int) (*Listener, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
	if err != nil {
		return nil, err
	}
	return &Listener{ln: ln, key: key, state: state, result: make(chan result, 1)}, nil
}

// Port is the port the listener is bound to.
func (l *Listener) Port() int { return l.ln.Addr().(*net.TCPAddr).Port }

// RedirectURI is the callback URL to hand the web app.
func (l *Listener) RedirectURI() string {
	return "http://127.0.0.1:" + strconv.Itoa(l.Port()) + "/callback"
}

// Wait serves the callback until a sign-in completes or fails, or ctx is
// done, and always shuts the server down before returning. Requests with
// a wrong or missing state are refused but don't end the wait: they are
// not the browser we sent, and must not be able to cancel the login.
func (l *Listener) Wait(ctx context.Context) (*Handoff, error) {
	srv := &http.Server{Handler: l, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(l.ln) }()
	defer func() {
		// Let the success page finish sending, but never hang on exit.
		sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if srv.Shutdown(sctx) != nil {
			_ = srv.Close()
		}
	}()
	select {
	case r := <-l.result:
		return r.h, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Close releases the port when Wait was never called.
func (l *Listener) Close() error { return l.ln.Close() }

func (l *Listener) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/callback" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writePage(w, http.StatusMethodNotAllowed, "Method not allowed.")
		return
	}
	q := r.URL.Query()
	if subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(l.state)) != 1 {
		writePage(w, http.StatusBadRequest, "This sign-in link doesn't match the one the bronto CLI is waiting for. Start the sign-in again from the bronto CLI.")
		return
	}

	l.mu.Lock()
	if l.consumed {
		l.mu.Unlock()
		writePage(w, http.StatusGone, "This sign-in was already used. You can close this tab.")
		return
	}
	l.consumed = true
	l.mu.Unlock()

	h, err := l.handle(q)
	if err != nil {
		writePage(w, http.StatusBadRequest, "Sign-in failed: "+err.Error()+". Return to your terminal.")
	} else {
		writePage(w, http.StatusOK, "Signed in. You can close this tab.")
	}
	l.result <- result{h: h, err: err}
}

func (l *Listener) handle(q url.Values) (*Handoff, error) {
	if code := q.Get("error"); code != "" {
		return nil, &CallbackError{Code: code, Description: q.Get("error_description")}
	}
	return Open(l.key, l.state, Sealed{EPK: q.Get("epk"), IV: q.Get("iv"), CT: q.Get("ct")})
}

// writePage answers the browser. The callback URL carries the encrypted
// hand-off, so the page must not leak it through a Referer or a cache.
func writePage(w http.ResponseWriter, status int, msg string) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `<!doctype html><html><head><meta charset="utf-8"><title>bronto CLI</title>`+
		`<style>body{font:16px system-ui,sans-serif;margin:4rem auto;max-width:32rem;padding:0 1rem}</style>`+
		`</head><body><p>%s</p></body></html>`, html.EscapeString(msg))
}

// IsCallbackError reports whether err is a CallbackError with this code.
func IsCallbackError(err error, code string) bool {
	var ce *CallbackError
	return errors.As(err, &ce) && ce.Code == code
}
