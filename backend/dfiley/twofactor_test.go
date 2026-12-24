package dfiley

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/pquerna/otp/totp"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/obscure"
)

const testOTPSecret = "JBSWY3DPEHPK3PXP"

// twoFactorSite behaves like dfiley with 2FA enabled: a password login, or the
// remember cookie, gives a session that must still pass the code page.
type twoFactorSite struct {
	mu       sync.Mutex
	sessions map[string]bool // session cookie -> code accepted
	next     int
	logins   int
	codes    int

	// expireCodes makes the first n code submissions expire the session.
	expireCodes int
}

func (s *twoFactorSite) start(w http.ResponseWriter, verified bool) {
	s.next++
	id := fmt.Sprint(s.next)
	s.sessions[id] = verified
	http.SetCookie(w, &http.Cookie{Name: "filebob_user_session", Value: id, Path: "/"})
}

func (s *twoFactorSite) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var id string
	if cookie, err := r.Cookie("filebob_user_session"); err == nil {
		id = cookie.Value
	}
	verified, authenticated := s.sessions[id]
	if _, err := r.Cookie("remember_web_test"); err == nil && !authenticated {
		s.start(w, false)
		authenticated = true
	}
	const page = `<meta name="csrf-token" content="token">`
	switch {
	case r.URL.Path == "/login" && authenticated:
		http.Redirect(w, r, "/user", http.StatusFound)
	case r.URL.Path == "/login" && r.Method == http.MethodGet:
		_, _ = fmt.Fprint(w, page)
	case r.URL.Path == "/login":
		s.logins++
		s.start(w, false)
		http.SetCookie(w, &http.Cookie{Name: "remember_web_test", Value: "1", Path: "/"})
		http.Redirect(w, r, "/user", http.StatusFound)
	case !authenticated:
		http.Redirect(w, r, "/login", http.StatusFound)
	case r.URL.Path == "/checkpoint/2fa/verify" && r.Method == http.MethodGet:
		_, _ = fmt.Fprint(w, page)
	case r.URL.Path == "/checkpoint/2fa/verify":
		s.codes++
		if s.expireCodes > 0 {
			s.expireCodes--
			clear(s.sessions)
			http.SetCookie(w, &http.Cookie{Name: "remember_web_test", Value: "", MaxAge: -1, Path: "/"})
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		if r.FormValue("_token") != "token" || !totp.Validate(r.FormValue("otp_code"), testOTPSecret) {
			http.Redirect(w, r, "/checkpoint/2fa/verify", http.StatusFound)
			return
		}
		// A success does not depend on the session cookie being replaced.
		current := id
		if current == "" {
			current = fmt.Sprint(s.next)
		}
		s.sessions[current] = true
		http.Redirect(w, r, "/user/dashboard", http.StatusFound)
	case !verified:
		http.Redirect(w, r, "/checkpoint/2fa/verify", http.StatusFound)
	default:
		_, _ = fmt.Fprint(w, page)
	}
}

func twoFactorClient(t *testing.T, secret string) (context.Context, *twoFactorSite, *client, error) {
	t.Helper()
	site := &twoFactorSite{sessions: map[string]bool{}}
	server := httptest.NewServer(site)
	t.Cleanup(server.Close)
	ctx, config := fs.AddConfig(context.Background())
	config.LowLevelRetries = 1
	opt := &Options{Email: "user@example.test", Password: obscure.MustObscure("test password")}
	if secret != "" {
		opt.OTPSecretKey = obscure.MustObscure(secret)
	}
	c, err := newClient(ctx, opt, server.URL)
	if err == nil {
		fastPacing(c)
	}
	return ctx, site, c, err
}

func get(ctx context.Context, t *testing.T, c *client) {
	t.Helper()
	res, err := c.call(ctx, http.MethodGet, "/user/files", nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("got HTTP %d", res.StatusCode)
	}
}

func TestTwoFactorLogin(t *testing.T) {
	// Authenticator apps show keys lower case or in groups.
	for _, secret := range []string{testOTPSecret, "jbsw y3dp ehpk 3pxp"} {
		ctx, site, c, err := twoFactorClient(t, secret)
		if err != nil {
			t.Fatal(err)
		}
		get(ctx, t, c)
		if site.logins != 1 || site.codes != 1 {
			t.Fatalf("got %d logins and %d codes", site.logins, site.codes)
		}
	}
}

// After a session expires the remember cookie still signs us in, but dfiley
// asks for the code again.
func TestTwoFactorAfterSessionExpiry(t *testing.T) {
	ctx, site, c, err := twoFactorClient(t, testOTPSecret)
	if err != nil {
		t.Fatal(err)
	}
	get(ctx, t, c)
	site.mu.Lock()
	clear(site.sessions)
	site.mu.Unlock()
	get(ctx, t, c)
	if site.logins != 1 || site.codes != 2 {
		t.Fatalf("got %d logins and %d codes", site.logins, site.codes)
	}
}

// A session expiry while the code is being submitted starts a new password
// login and tries the code again instead of looking like a rejected code.
func TestTwoFactorRetriesAfterSessionExpiresDuringCode(t *testing.T) {
	ctx, site, c, err := twoFactorClient(t, testOTPSecret)
	if err != nil {
		t.Fatal(err)
	}
	site.mu.Lock()
	site.expireCodes = 1
	site.mu.Unlock()
	get(ctx, t, c)
	if site.logins != 2 || site.codes != 2 {
		t.Fatalf("got %d logins and %d codes", site.logins, site.codes)
	}
}

func TestTwoFactorErrors(t *testing.T) {
	for _, test := range []struct {
		secret, want string
		codes        int
	}{
		{"", "set otp_secret_key", 0},
		{"KRSXG5CTMVRXEZLU", "rejected the 2FA code", 1},
	} {
		ctx, site, c, err := twoFactorClient(t, test.secret)
		if err != nil {
			t.Fatal(err)
		}
		_, err = c.call(ctx, http.MethodGet, "/user/files", nil, nil, false)
		if err == nil || !strings.Contains(err.Error(), test.want) {
			t.Fatalf("got error %v, want %q", err, test.want)
		}
		if site.codes != test.codes {
			t.Fatalf("got %d codes, want %d", site.codes, test.codes)
		}
	}
}

func TestTwoFactorInvalidKey(t *testing.T) {
	for _, secret := range []string{"not base32!", "   "} {
		_, _, _, err := twoFactorClient(t, secret)
		if err == nil || !strings.Contains(err.Error(), "otp_secret_key") {
			t.Fatalf("secret %q: got error %v", secret, err)
		}
	}
}
