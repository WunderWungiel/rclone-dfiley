package dfiley

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/obscure"
	"github.com/rclone/rclone/lib/pacer"
)

func testClient(t *testing.T, handler http.HandlerFunc) (context.Context, *client) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	ctx, config := fs.AddConfig(context.Background())
	config.LowLevelRetries = 3
	c, err := newClient(ctx, &Options{
		Email:     "user@example.test",
		Password:  obscure.MustObscure("test password"),
		UserAgent: defaultUserAgent,
	}, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	fastPacing(c)
	return ctx, c
}

// fastPacing keeps tests quick while production paces every request at 100 ms.
func fastPacing(c *client) {
	c.pacer.ModifyCalculator(func(calc pacer.Calculator) {
		if d, ok := calc.(*pacer.Default); ok {
			d.Update(pacer.MinSleep(time.Millisecond))
		}
	})
}

func TestClientSessionRecovery(t *testing.T) {
	var logins, attempts atomic.Int32
	ctx, c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.UserAgent() != defaultUserAgent {
			t.Error("unexpected User-Agent")
		}
		cookie, _ := r.Cookie("filebob_user_session")
		switch r.URL.Path {
		case "/login":
			switch r.Method {
			case http.MethodGet:
				http.SetCookie(w, &http.Cookie{Name: "filebob_user_session", Value: "guest", Path: "/"})
				fmt.Fprint(w, `<meta content="guest-token" name="csrf-token">`)
			case http.MethodPost:
				if cookie == nil || cookie.Value != "guest" || r.FormValue("_token") != "guest-token" ||
					r.FormValue("email") != "user@example.test" || r.FormValue("password") != "test password" ||
					r.FormValue("remember") != "on" {
					t.Error("login request did not match the web form")
				}
				session := fmt.Sprint(logins.Add(1))
				http.SetCookie(w, &http.Cookie{Name: "filebob_user_session", Value: session, Path: "/"})
				http.Redirect(w, r, "/user", http.StatusFound)
			}
		case "/user/files":
			if cookie == nil || cookie.Value == "guest" || (cookie.Value == "1" && attempts.Load() >= 3) {
				http.Redirect(w, r, "/login", http.StatusFound)
				return
			}
			fmt.Fprintf(w, `<meta name="csrf-token" content="session-%s-%t">`, cookie.Value, attempts.Load() > 0)
		case "/upload":
			body, err := io.ReadAll(r.Body)
			if err != nil || string(body) != "chunk data" {
				t.Error("upload body was not replayed")
			}
			attempt := attempts.Add(1)
			token := r.Header.Get("X-CSRF-TOKEN")
			switch attempt {
			case 1:
				if token != "session-1-false" {
					t.Error("first request did not use the authenticated CSRF token")
				}
				w.WriteHeader(419)
			case 2:
				if token != "session-1-true" {
					t.Error("419 replay did not use a refreshed CSRF token")
				}
				w.WriteHeader(http.StatusOK)
			case 3:
				http.Redirect(w, r, "/login", http.StatusFound)
			case 4:
				if token != "session-2-true" || cookie == nil || cookie.Value != "2" {
					t.Error("re-login replay did not use the new session")
				}
				conn, _, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				_ = conn.Close()
			case 5:
				w.WriteHeader(http.StatusServiceUnavailable)
			case 6:
				fmt.Fprint(w, "ok")
			default:
				t.Error("unexpected upload retry")
				w.WriteHeader(http.StatusBadRequest)
			}
		default:
			t.Error("client followed a redirect")
			w.WriteHeader(http.StatusNotFound)
		}
	})

	for range 2 {
		res, err := c.call(ctx, http.MethodPost, "/upload", nil, []byte("chunk data"), true)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
	}
	if logins.Load() != 2 || attempts.Load() != 6 {
		t.Fatalf("got %d logins and %d upload attempts", logins.Load(), attempts.Load())
	}
}

func TestClientRetriesThrottledRequests(t *testing.T) {
	var requests atomic.Int32
	var timesMu sync.Mutex
	var firstAttempt, secondAttempt time.Time
	ctx, c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user/files" {
			t.Error("request reached an unexpected endpoint")
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if requests.Add(1) == 1 {
			timesMu.Lock()
			firstAttempt = time.Now()
			timesMu.Unlock()
			w.WriteHeader(http.StatusForbidden)
			return
		}
		timesMu.Lock()
		if secondAttempt.IsZero() {
			secondAttempt = time.Now()
		}
		timesMu.Unlock()
		fmt.Fprint(w, `<meta name="csrf-token" content="session-token">`)
	})
	c.throttle = 25 * time.Millisecond

	res, err := c.call(ctx, http.MethodGet, "/user/files", nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if got := requests.Load(); got < 2 {
		t.Fatalf("got %d requests after a 403, want a retry", got)
	}
	timesMu.Lock()
	defer timesMu.Unlock()
	if gap := secondAttempt.Sub(firstAttempt); gap < c.throttle {
		t.Fatalf("retried %v after a 403, want at least the %v throttle", gap, c.throttle)
	}
}

func TestClientGivesUpAfterThrottledRetries(t *testing.T) {
	var requests atomic.Int32
	ctx, c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user/files" {
			t.Error("request reached an unexpected endpoint")
			w.WriteHeader(http.StatusNotFound)
			return
		}
		requests.Add(1)
		w.WriteHeader(http.StatusForbidden)
	})
	c.throttle = time.Millisecond

	_, err := c.call(ctx, http.MethodGet, "/user/files", nil, nil, false)
	if err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("expected a 403 error after retries, got %v", err)
	}
	if retryAfter, ok := pacer.IsRetryAfter(err); !ok || retryAfter != c.throttle {
		t.Fatalf("got retry-after %v, %t, want the %v throttle", retryAfter, ok, c.throttle)
	}
	if got, want := requests.Load(), 3; got != int32(want) {
		t.Fatalf("got %d requests, want %d (configured low-level retries)", got, want)
	}
}

func TestStorageForbiddenResponsesAreNotRetried(t *testing.T) {
	var requests atomic.Int32
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(store.Close)
	ctx, c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("request reached the dfiley site")
		w.WriteHeader(http.StatusNotFound)
	})

	if _, err := c.downloadGet(ctx, store.URL+"/download", nil, false, http.StatusOK); err == nil {
		t.Fatal("expected the forbidden download to fail")
	}
	if _, err := c.uploadPart(ctx, store.URL+"/upload", []byte("data")); err == nil {
		t.Fatal("expected the forbidden upload part to fail")
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("made %d storage requests, want one per forbidden call", got)
	}
}

func TestClientRejectsFailedLogin(t *testing.T) {
	var calls atomic.Int32
	ctx, c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user/files" {
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		if r.URL.Path != "/login" {
			t.Error("request reached an unexpected endpoint")
			w.WriteHeader(http.StatusNotFound)
			return
		}
		calls.Add(1)
		if r.Method == http.MethodPost {
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		fmt.Fprint(w, `<meta name="csrf-token" content="guest-token">`)
	})
	_, err := c.call(ctx, http.MethodGet, "/user/files", nil, nil, false)
	if err == nil || !strings.Contains(err.Error(), "login failed") {
		t.Fatalf("expected login failure, got %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("got %d login requests, want 2", calls.Load())
	}
}

func TestClientRecoversAfterLoginTokenFetchFails(t *testing.T) {
	var tokenFetches atomic.Int32
	ctx, c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, cookieErr := r.Cookie("filebob_user_session")
		switch r.URL.Path {
		case "/login":
			if cookieErr == nil {
				http.Redirect(w, r, "/user", http.StatusFound)
				return
			}
			if r.Method == http.MethodPost {
				http.SetCookie(w, &http.Cookie{Name: "filebob_user_session", Value: "signed-in", Path: "/"})
				http.Redirect(w, r, "/user", http.StatusFound)
				return
			}
			fmt.Fprint(w, `<meta name="csrf-token" content="guest-token">`)
		case "/user/files":
			if cookieErr != nil {
				http.Redirect(w, r, "/login", http.StatusFound)
				return
			}
			if tokenFetches.Add(1) <= 3 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			fmt.Fprint(w, `<meta name="csrf-token" content="signed-in-token">`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	if _, err := c.call(ctx, http.MethodGet, "/user/files", nil, nil, false); err == nil {
		t.Fatal("expected the first token fetch to exhaust its retries")
	}
	res, err := c.call(ctx, http.MethodGet, "/user/files", nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
}
