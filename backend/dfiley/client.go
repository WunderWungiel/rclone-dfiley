package dfiley

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/pquerna/otp/totp"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/obscure"
	"github.com/rclone/rclone/fs/fserrors"
	"github.com/rclone/rclone/fs/fshttp"
	"github.com/rclone/rclone/lib/pacer"
	"golang.org/x/net/html"
	"golang.org/x/net/publicsuffix"
)

const (
	statusPageExpired = 419
	twoFactorPath     = "/checkpoint/2fa/verify"
	throttleDelay     = time.Minute
)

var retryStatusCodes = []int{
	http.StatusRequestTimeout,
	http.StatusTooManyRequests,
	http.StatusInternalServerError,
	http.StatusBadGateway,
	http.StatusServiceUnavailable,
	http.StatusGatewayTimeout,
}

var (
	errSessionExpired    = errors.New("dfiley session expired")
	errTwoFactorRequired = errors.New("dfiley asks for a 2FA code")
)

// A new session value identifies each successful refresh, even if Laravel
// returns the same token again.
type session struct {
	token string
}

type client struct {
	http         *http.Client
	downloadHTTP *http.Client
	pacer        *fs.Pacer
	baseURL      string
	email        string
	password     string
	otpSecret    string // empty without 2FA
	throttle     time.Duration

	sessionMu sync.RWMutex
	session   *session
}

func newClient(ctx context.Context, opt *Options, baseURL string) (*client, error) {
	if opt.Email == "" || opt.Password == "" {
		return nil, errors.New("dfiley requires an email and password")
	}
	password, err := obscure.Reveal(opt.Password)
	if err != nil {
		return nil, fmt.Errorf("revealing dfiley password: %w", err)
	}
	var otpSecret string
	if opt.OTPSecretKey != "" {
		if otpSecret, err = obscure.Reveal(opt.OTPSecretKey); err != nil {
			return nil, fmt.Errorf("revealing dfiley otp_secret_key: %w", err)
		}
		// Keys are often shown in space separated groups.
		otpSecret = strings.ReplaceAll(otpSecret, " ", "")
		if otpSecret == "" {
			return nil, errors.New("invalid dfiley otp_secret_key: empty")
		}
		if _, err := totp.GenerateCode(otpSecret, time.Now()); err != nil {
			return nil, fmt.Errorf("invalid dfiley otp_secret_key: %w", err)
		}
	}
	ctx, config := fs.AddConfig(ctx)
	config.UserAgent = opt.UserAgent
	// Both request and response data can contain credentials and CSRF tokens.
	config.Dump = 0
	httpClient := fshttp.NewClient(ctx)
	httpClient.Jar, err = cookiejar.New(&cookiejar.Options{PublicSuffixList: publicsuffix.List})
	if err != nil {
		return nil, err
	}
	// The caller needs to distinguish login redirects from successful API
	// redirects. External downloads use a separate, unauthenticated request.
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	// Global request headers may contain credentials for the site.
	downloadCtx, downloadConfig := fs.AddConfig(ctx)
	downloadConfig.Headers = nil
	downloadConfig.Cookie = false
	downloadHTTP := fshttp.NewClient(downloadCtx)
	downloadHTTP.CheckRedirect = httpClient.CheckRedirect
	return &client{
		http:         httpClient,
		downloadHTTP: downloadHTTP,
		pacer:        fs.NewPacer(ctx, pacer.NewDefault(pacer.MinSleep(100*time.Millisecond), pacer.MaxSleep(2*time.Second), pacer.DecayConstant(2))),
		baseURL:      strings.TrimRight(baseURL, "/"),
		email:        opt.Email,
		password:     password,
		otpSecret:    otpSecret,
		throttle:     throttleDelay,
	}, nil
}

// call sends an authenticated, site-relative request. Set retry for writes
// whose body and operation can be replayed after an ambiguous failure, such
// as an upload chunk with the same upload ID and index. The caller owns the
// returned body on success, including on a redirect.
func (c *client) call(ctx context.Context, method, path string, headers http.Header, body []byte, retry bool) (*http.Response, error) {
	if err := c.ensureSession(ctx, nil); err != nil {
		return nil, err
	}
	headers = headers.Clone()
	if headers == nil {
		headers = make(http.Header)
	}
	for refreshed := false; ; refreshed = true {
		// Hold the read lock through the cookie jar update in http.Do. A
		// response from an old session must finish before re-login starts.
		c.sessionMu.RLock()
		current := c.session
		if current == nil {
			c.sessionMu.RUnlock()
			return nil, errSessionExpired
		}
		if method != http.MethodGet && method != http.MethodHead {
			headers.Set("X-CSRF-TOKEN", current.token)
		}
		res, err := c.send(ctx, method, path, headers, body, retry)
		c.sessionMu.RUnlock()
		if !sessionRejected(res) {
			return res, err
		}
		if err == nil {
			_ = res.Body.Close()
		}
		if refreshed {
			return nil, errSessionExpired
		}
		if err := c.ensureSession(ctx, current); err != nil {
			return nil, err
		}
	}
}

// ensureSession refreshes a rejected session once for concurrent callers.
// A request that used an older session can immediately use its replacement.
func (c *client) ensureSession(ctx context.Context, rejected *session) error {
	c.sessionMu.RLock()
	current := c.session
	c.sessionMu.RUnlock()
	if current != nil && current != rejected {
		return nil
	}

	c.sessionMu.Lock()
	defer c.sessionMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.session != nil && c.session != rejected {
		return nil
	}
	c.session = nil
	var token string
	var err error
	for range 2 {
		token, err = c.refreshSession(ctx)
		if !errors.Is(err, errSessionExpired) {
			break
		}
	}
	if err != nil {
		return err
	}
	c.session = &session{token: token}
	return nil
}

// refreshSession loads a CSRF token, logging in and passing 2FA when needed.
func (c *client) refreshSession(ctx context.Context) (string, error) {
	token, err := c.loadToken(ctx, "/user/files")
	if err == nil {
		return token, nil
	}
	if errors.Is(err, errSessionExpired) {
		token, err = c.login(ctx)
	} else if !errors.Is(err, errTwoFactorRequired) {
		return "", fmt.Errorf("loading dfiley CSRF token: %w", err)
	}
	// The remember cookie or the password may only get us to the code page.
	if errors.Is(err, errTwoFactorRequired) {
		token, err = c.verifyTwoFactor(ctx)
	}
	if err != nil {
		return "", fmt.Errorf("dfiley login failed: %w", err)
	}
	return token, nil
}

func (c *client) login(ctx context.Context) (string, error) {
	token, err := c.loadToken(ctx, "/login")
	if err != nil {
		return "", err
	}
	form := url.Values{
		"_token":   {token},
		"email":    {c.email},
		"password": {c.password},
		"remember": {"on"},
	}
	headers := http.Header{"Content-Type": {"application/x-www-form-urlencoded"}}
	res, err := c.send(ctx, http.MethodPost, "/login", headers, []byte(form.Encode()), false)
	if err != nil {
		return "", err
	}
	_ = res.Body.Close()
	if redirectsTo(res, "/login") {
		return "", errors.New("credentials were rejected")
	}
	// A successful login rotates the token. The protected page also verifies
	// the login before subsequent calls use the cookie jar.
	return c.loadToken(ctx, "/user/files")
}

// verifyTwoFactor submits a TOTP code for a session that is signed in but
// waiting at the code page.
func (c *client) verifyTwoFactor(ctx context.Context) (string, error) {
	if c.otpSecret == "" {
		return "", errors.New("the account has 2FA enabled: set otp_secret_key")
	}
	token, err := c.loadToken(ctx, twoFactorPath)
	if err != nil {
		return "", err
	}
	code, err := totp.GenerateCode(c.otpSecret, time.Now())
	if err != nil {
		return "", err
	}
	form := url.Values{"_token": {token}, "otp_code": {code}}
	headers := http.Header{"Content-Type": {"application/x-www-form-urlencoded"}}
	res, err := c.send(ctx, http.MethodPost, twoFactorPath, headers, []byte(form.Encode()), false)
	if err != nil {
		if sessionExpired(res) {
			return "", errSessionExpired
		}
		return "", err
	}
	_ = res.Body.Close()
	if sessionExpired(res) {
		return "", errSessionExpired
	}
	token, err = c.loadToken(ctx, "/user/files")
	if errors.Is(err, errTwoFactorRequired) {
		return "", errors.New("dfiley rejected the 2FA code: check otp_secret_key and your computer's clock")
	}
	return token, err
}

func (c *client) loadToken(ctx context.Context, path string) (string, error) {
	res, err := c.send(ctx, http.MethodGet, path, nil, nil, false)
	if sessionRejected(res) {
		if err == nil {
			_ = res.Body.Close()
		}
		if redirectsTo(res, twoFactorPath) {
			return "", errTwoFactorRequired
		}
		return "", errSessionExpired
	}
	if err != nil {
		return "", err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("loading %s: HTTP %d", path, res.StatusCode)
	}
	return readCSRFToken(res.Body)
}

func readCSRFToken(r io.Reader) (string, error) {
	z := html.NewTokenizer(r)
	for {
		switch z.Next() {
		case html.ErrorToken:
			if err := z.Err(); err != io.EOF {
				return "", err
			}
			return "", errors.New("page has no CSRF token")
		case html.StartTagToken, html.SelfClosingTagToken:
			name, more := z.TagName()
			if string(name) != "meta" {
				continue
			}
			var csrf bool
			var token string
			for more {
				var key, value []byte
				key, value, more = z.TagAttr()
				switch string(key) {
				case "name":
					csrf = string(value) == "csrf-token"
				case "content":
					token = string(value)
				}
			}
			if csrf && token != "" {
				return token, nil
			}
		}
	}
}

func redirectsTo(res *http.Response, path string) bool {
	if res.StatusCode < 300 || res.StatusCode >= 400 {
		return false
	}
	location, err := res.Location()
	return err == nil && location.Scheme == res.Request.URL.Scheme &&
		location.Host == res.Request.URL.Host && location.Path == path
}

func sessionExpired(res *http.Response) bool {
	return res != nil && (res.StatusCode == statusPageExpired ||
		res.StatusCode == http.StatusUnauthorized || redirectsTo(res, "/login"))
}

func sessionRejected(res *http.Response) bool {
	return res != nil && (sessionExpired(res) || redirectsTo(res, twoFactorPath))
}

// fileForm submits a form under /user/files and checks the expected redirect.
func (c *client) fileForm(ctx context.Context, endpoint string, form url.Values) error {
	headers := http.Header{
		"Content-Type": {"application/x-www-form-urlencoded"},
		"Referer":      {c.baseURL + "/user/files"},
	}
	res, err := c.call(ctx, http.MethodPost, "/user/files/"+endpoint, headers, []byte(form.Encode()), false)
	if err != nil {
		if res != nil && res.StatusCode == http.StatusNotFound {
			return fs.ErrorObjectNotFound
		}
		return err
	}
	defer func() { _ = res.Body.Close() }()
	location, err := res.Location()
	if res.StatusCode != http.StatusFound || err != nil || location.Host != res.Request.URL.Host ||
		location.Scheme != res.Request.URL.Scheme || location.Path != "/user/files" {
		return fmt.Errorf("unexpected dfiley response for %s: HTTP %d", endpoint, res.StatusCode)
	}
	return nil
}

// send paces each HTTP attempt. A fresh reader per attempt preserves chunk
// bodies across transport retries. Error responses retain status and headers.
func (c *client) send(ctx context.Context, method, path string, headers http.Header, body []byte, retry bool) (*http.Response, error) {
	if !strings.HasPrefix(path, "/") {
		return nil, errors.New("dfiley request path must start with /")
	}
	var res *http.Response
	call := c.pacer.CallNoRetry
	if retry || method == http.MethodGet || method == http.MethodHead {
		call = c.pacer.Call
	}
	err := call(func() (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bytes.NewReader(body))
		if err != nil {
			return false, err
		}
		req.Header = headers.Clone()
		if req.Header == nil {
			req.Header = make(http.Header)
		}
		throttled := false
		res, err = c.http.Do(req)
		if err == nil && res.StatusCode >= 400 {
			_ = res.Body.Close()
			err = fmt.Errorf("dfiley HTTP %d", res.StatusCode)
			// A 403 is dfiley throttling automated traffic, not a bad
			// request. Back off on a minute scale instead of failing.
			if res.StatusCode == http.StatusForbidden {
				err = pacer.RetryAfterError(err, c.throttle)
				throttled = true
			}
		}
		if fserrors.ContextError(ctx, &err) {
			if res != nil && res.StatusCode < 400 {
				_ = res.Body.Close()
			}
			return false, err
		}
		return throttled || fserrors.ShouldRetry(err) || fserrors.ShouldRetryHTTP(res, retryStatusCodes), err
	})
	return res, err
}
