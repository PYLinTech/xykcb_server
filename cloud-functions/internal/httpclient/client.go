package httpclient

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"sync"
	"time"

	"xykcb-server/internal/auth"
	"xykcb-server/internal/model"
)

const (
	defaultTimeout = 25 * time.Second
	maxBodyBytes   = 32 * 1024 * 1024
	maxRedirects   = 6
	retryBackoff   = 150 * time.Millisecond
	userAgent      = "Mozilla/5.0 (compatible; xykcb-server/1.0)"
)

var (
	rateLimitRetryWindow   = 30 * time.Second
	rateLimitRetryInterval = 1 * time.Second
)

type noRateLimitRetryCtxKey struct{}

// WithNoRateLimitRetry disables the 30s rate-limit retry loop for ctx (e.g., final post-relogin probe).
func WithNoRateLimitRetry(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, noRateLimitRetryCtxKey{}, true)
}

func isNoRateLimitRetry(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(noRateLimitRetryCtxKey{}).(bool)
	return v
}

// SetRateLimitRetryForTest overrides the 429 retry window/interval and returns a restore callback.
func SetRateLimitRetryForTest(window, interval time.Duration) func() {
	prevWin, prevInt := rateLimitRetryWindow, rateLimitRetryInterval
	rateLimitRetryWindow = window
	rateLimitRetryInterval = interval
	return func() {
		rateLimitRetryWindow = prevWin
		rateLimitRetryInterval = prevInt
	}
}

// IsRateLimitedError reports whether err represents an upstream or portal rate-limit error.
func IsRateLimitedError(err error) bool {
	var apiErr *model.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	return apiErr.HTTPStatus == http.StatusTooManyRequests || apiErr.Code == "RATE_LIMITED"
}

var sharedTransport = &http.Transport{
	Proxy:                 http.ProxyFromEnvironment,
	DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
	MaxIdleConns:          64,
	MaxIdleConnsPerHost:   32,
	IdleConnTimeout:       90 * time.Second,
	ForceAttemptHTTP2:     true,
	TLSHandshakeTimeout:   10 * time.Second,
	ResponseHeaderTimeout: 20 * time.Second,
	ExpectContinueTimeout: 1 * time.Second,
}

// Response wraps an upstream HTTP response.
type Response struct {
	Status      int
	URL         string
	ContentType string
	Bytes       []byte
}

// Text returns the response body decoded as UTF-8 text.
func (r Response) Text() string {
	return string(r.Bytes)
}

// Client is a safe, bounded HTTP client scoped to a single upstream school origin.
type Client struct {
	baseURL *url.URL
	jar     http.CookieJar
	http    *http.Client

	mu      sync.Mutex
	cookies []trackedCookie
}

type trackedCookie struct {
	cookie    auth.SerializedCookie
	expiresAt time.Time
	hasExpiry bool
}

// New creates a single-session Client rooted at baseURL using standard DNS and TLS verification.
func New(baseURL string) (*Client, error) {
	return newClient(baseURL, true)
}

// NewStateless creates a cookie-less Client safe to reuse concurrently for token-header-based providers.
func NewStateless(baseURL string) (*Client, error) {
	return newClient(baseURL, false)
}

func newClient(baseURL string, withCookies bool) (*Client, error) {
	parsed, err := url.Parse(strings.TrimRight(strings.TrimSpace(baseURL), "/"))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return nil, model.NewAPIError(http.StatusInternalServerError, "INTERNAL_ERROR", "Invalid upstream base URL", err)
	}
	var jar http.CookieJar
	if withCookies {
		jar, _ = cookiejar.New(nil)
	}
	return &Client{
		baseURL: parsed,
		jar:     jar,
		http: &http.Client{
			Timeout:   defaultTimeout,
			Jar:       jar,
			Transport: sharedTransport,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

// ExportCookies returns all active cookies recorded across root and context paths (e.g. "/" and "/jsxsd").
func (c *Client) ExportCookies() []auth.SerializedCookie {
	if c.jar == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	now := time.Now()
	if len(c.cookies) > 0 {
		out := make([]auth.SerializedCookie, 0, len(c.cookies))
		for _, tc := range c.cookies {
			if tc.hasExpiry && !tc.expiresAt.After(now) {
				continue
			}
			out = append(out, tc.cookie)
		}
		return out
	}

	// Fallback if cookies were inserted directly into the underlying jar.
	cookies := c.jar.Cookies(c.baseURL)
	out := make([]auth.SerializedCookie, 0, len(cookies))
	for _, ck := range cookies {
		out = append(out, auth.SerializedCookie{
			Name:   ck.Name,
			Value:  ck.Value,
			Domain: ck.Domain,
			Path:   ck.Path,
			Secure: ck.Secure,
		})
	}
	return out
}

// ImportCookies restores previously serialized cookies onto their exact origin/subpath scopes.
func (c *Client) ImportCookies(cookies []auth.SerializedCookie) {
	if c.jar == nil || len(cookies) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	for _, ck := range cookies {
		path := ck.Path
		if path == "" {
			path = "/"
		}
		norm := ck
		norm.Path = path
		c.upsertTrackedLocked(trackedCookie{cookie: norm})

		target := *c.baseURL
		if strings.HasPrefix(path, "/") {
			target.Path = path
		} else {
			target.Path = "/"
		}
		c.jar.SetCookies(&target, []*http.Cookie{{
			Name:   norm.Name,
			Value:  norm.Value,
			Domain: norm.Domain,
			Path:   path,
			Secure: norm.Secure,
		}})
	}
}

func (c *Client) recordResponseCookies(reqURL *url.URL, respCookies []*http.Cookie) {
	if c.jar == nil || reqURL == nil || len(respCookies) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	now := time.Now()
	defaultPath := defaultCookiePath(reqURL.Path)
	for _, ck := range respCookies {
		if ck == nil || ck.Name == "" {
			continue
		}
		path := ck.Path
		if !strings.HasPrefix(path, "/") {
			path = defaultPath
		}
		domain := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(ck.Domain), "."))
		if domain != "" && !hostMatchesDomain(strings.ToLower(reqURL.Hostname()), domain) {
			continue
		}

		sc := auth.SerializedCookie{
			Name:   ck.Name,
			Value:  ck.Value,
			Domain: domain,
			Path:   path,
			Secure: ck.Secure,
		}
		var expiresAt time.Time
		hasExpiry := false
		deleted := false
		if ck.MaxAge < 0 {
			deleted = true
		} else if ck.MaxAge > 0 {
			expiresAt = now.Add(time.Duration(ck.MaxAge) * time.Second)
			hasExpiry = true
		} else if !ck.Expires.IsZero() {
			if !ck.Expires.After(now) {
				deleted = true
			} else {
				expiresAt = ck.Expires
				hasExpiry = true
			}
		}

		if deleted {
			c.deleteTrackedLocked(sc)
		} else {
			c.upsertTrackedLocked(trackedCookie{
				cookie:    sc,
				expiresAt: expiresAt,
				hasExpiry: hasExpiry,
			})
		}
	}
}

func (c *Client) upsertTrackedLocked(item trackedCookie) {
	for i := range c.cookies {
		if sameCookieKey(c.cookies[i].cookie, item.cookie) {
			c.cookies[i] = item
			return
		}
	}
	c.cookies = append(c.cookies, item)
}

func (c *Client) deleteTrackedLocked(target auth.SerializedCookie) {
	filtered := c.cookies[:0]
	for _, tc := range c.cookies {
		if sameCookieKey(tc.cookie, target) {
			continue
		}
		filtered = append(filtered, tc)
	}
	c.cookies = filtered
}

func sameCookieKey(a, b auth.SerializedCookie) bool {
	return a.Name == b.Name &&
		strings.EqualFold(a.Domain, b.Domain) &&
		normalizePath(a.Path) == normalizePath(b.Path)
}

func normalizePath(p string) string {
	if p == "" {
		return "/"
	}
	return p
}

func defaultCookiePath(reqPath string) string {
	if !strings.HasPrefix(reqPath, "/") || reqPath == "/" {
		return "/"
	}
	idx := strings.LastIndex(reqPath, "/")
	if idx <= 0 {
		return "/"
	}
	return reqPath[:idx]
}

func hostMatchesDomain(host, domain string) bool {
	return host == domain || strings.HasSuffix(host, "."+domain)
}

// Get performs an HTTP GET request against path relative to baseURL.
func (c *Client) Get(ctx context.Context, path string, headers map[string]string) (Response, error) {
	return c.Do(ctx, http.MethodGet, path, nil, "", headers)
}

// PostForm performs an HTTP POST request with URL-encoded form parameters.
func (c *Client) PostForm(ctx context.Context, path string, fields url.Values, headers map[string]string) (Response, error) {
	var body []byte
	if fields != nil {
		body = []byte(fields.Encode())
	}
	return c.Do(ctx, http.MethodPost, path, body, "application/x-www-form-urlencoded;charset=UTF-8", headers)
}

// PostEmpty performs an HTTP POST request with no body (parameters typically in query string).
func (c *Client) PostEmpty(ctx context.Context, path string, headers map[string]string) (Response, error) {
	return c.Do(ctx, http.MethodPost, path, nil, "application/x-www-form-urlencoded;charset=UTF-8", headers)
}

// Do executes an HTTP request with bounded redirects, size caps, and error classification.
func (c *Client) Do(ctx context.Context, method, path string, body []byte, contentType string, headers map[string]string) (Response, error) {
	targetURL, err := c.resolve(path)
	if err != nil {
		return Response{}, model.NewAPIError(http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to resolve upstream path", err)
	}

	maxTries := 1
	if strings.EqualFold(method, http.MethodGet) || strings.EqualFold(method, http.MethodHead) {
		maxTries = 2
	}

	attempt := 0
	var rateLimitStart time.Time
	for {
		res, retryable, err := c.doOnce(ctx, method, targetURL, body, contentType, headers)
		if err == nil {
			return res, nil
		}
		if ctx.Err() != nil {
			return Response{}, err
		}
		if IsRateLimitedError(err) {
			if isNoRateLimitRetry(ctx) {
				return Response{}, err
			}
			if rateLimitStart.IsZero() {
				rateLimitStart = time.Now()
			}
			remaining := rateLimitRetryWindow - time.Since(rateLimitStart)
			if remaining <= 0 {
				return Response{}, err
			}
			wait := rateLimitRetryInterval
			if wait <= 0 {
				wait = time.Millisecond
			}
			if wait > remaining {
				wait = remaining
			}
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return Response{}, classifyNetError(ctx.Err())
			case <-timer.C:
			}
			continue
		}

		attempt++
		if !retryable || attempt >= maxTries {
			return Response{}, err
		}
		timer := time.NewTimer(retryBackoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return Response{}, classifyNetError(ctx.Err())
		case <-timer.C:
		}
	}
}

func (c *Client) doOnce(ctx context.Context, method, startURL string, body []byte, contentType string, headers map[string]string) (Response, bool, error) {
	currentURL := startURL
	currentMethod := strings.ToUpper(strings.TrimSpace(method))
	currentBody := body
	currentCT := contentType
	referer := c.baseURL.String() + "/"

	for hops := 0; hops < maxRedirects; hops++ {
		var bodyReader io.Reader
		if currentMethod != http.MethodGet && currentMethod != http.MethodHead {
			bodyReader = bytes.NewReader(currentBody)
		}
		req, err := http.NewRequestWithContext(ctx, currentMethod, currentURL, bodyReader)
		if err != nil {
			return Response{}, false, model.NewAPIError(http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to construct upstream request", err)
		}
		req.Header.Set("User-Agent", userAgent)
		req.Header.Set("Referer", referer)
		if currentMethod != http.MethodGet && currentMethod != http.MethodHead && currentCT != "" {
			req.Header.Set("Content-Type", currentCT)
		}
		for k, v := range headers {
			if !strings.EqualFold(req.URL.Host, c.baseURL.Host) && isSensitiveHeader(k) {
				continue
			}
			if strings.EqualFold(k, "Cookie") {
				continue
			}
			req.Header.Set(k, v)
		}

		resp, err := c.http.Do(req)
		if err != nil {
			return Response{}, !errors.Is(err, context.Canceled), classifyNetError(err)
		}

		c.recordResponseCookies(resp.Request.URL, resp.Cookies())

		if isRedirect(resp.StatusCode) {
			loc := resp.Header.Get("Location")
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			if loc == "" {
				return Response{}, false, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Upstream returned empty redirect location", nil)
			}
			nextRef, err := url.Parse(loc)
			if err != nil {
				return Response{}, false, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Upstream returned invalid redirect location", err)
			}
			nextURL := resp.Request.URL.ResolveReference(nextRef)
			if (nextURL.Scheme != "http" && nextURL.Scheme != "https") || nextURL.User != nil {
				return Response{}, false, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Upstream redirected to unsupported URL", nil)
			}
			if !c.isSameOrigin(nextURL) {
				return Response{}, false, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Upstream redirected to a disallowed external host or scheme", nil)
			}
			referer = resp.Request.URL.Scheme + "://" + resp.Request.URL.Host + "/"
			currentURL = nextURL.String()
			switch resp.StatusCode {
			case http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
				// Preserve method, body, and Content-Type.
			case http.StatusSeeOther:
				if currentMethod != http.MethodHead {
					currentMethod = http.MethodGet
					currentBody = nil
					currentCT = ""
				}
			default: // 301, 302
				if currentMethod == http.MethodPost {
					currentMethod = http.MethodGet
					currentBody = nil
					currentCT = ""
				}
			}
			continue
		}

		if resp.ContentLength > maxBodyBytes {
			_ = resp.Body.Close()
			return Response{}, false, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Upstream response exceeded 32 MiB limit", nil)
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			return Response{}, true, model.NewAPIError(http.StatusTooManyRequests, "RATE_LIMITED", "Upstream rate-limited the request", nil)
		}
		if resp.StatusCode >= 500 {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			retryable := resp.StatusCode == http.StatusBadGateway ||
				resp.StatusCode == http.StatusServiceUnavailable ||
				resp.StatusCode == http.StatusGatewayTimeout
			return Response{}, retryable, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Upstream server returned 5xx error", nil)
		}

		var (
			raw     []byte
			readErr error
		)
		limited := io.LimitReader(resp.Body, maxBodyBytes+1)
		if resp.ContentLength > 0 && resp.ContentLength <= maxBodyBytes {
			buf := bytes.NewBuffer(make([]byte, 0, resp.ContentLength))
			_, readErr = io.Copy(buf, limited)
			raw = buf.Bytes()
		} else {
			raw, readErr = io.ReadAll(limited)
		}
		_ = resp.Body.Close()
		if readErr != nil {
			return Response{}, !errors.Is(readErr, context.Canceled), classifyNetError(readErr)
		}
		if len(raw) > maxBodyBytes {
			return Response{}, false, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Upstream response exceeded 32 MiB limit", nil)
		}
		if bytes.Contains(raw, []byte("操作系统过于频繁")) {
			return Response{}, true, model.NewAPIError(http.StatusTooManyRequests, "RATE_LIMITED", "Upstream school portal rate-limited the request", nil)
		}
		return Response{
			Status:      resp.StatusCode,
			URL:         resp.Request.URL.String(),
			ContentType: resp.Header.Get("Content-Type"),
			Bytes:       raw,
		}, false, nil
	}

	return Response{}, false, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Upstream exceeded maximum redirect hops", nil)
}

func isSensitiveHeader(k string) bool {
	return strings.EqualFold(k, "Authorization") || strings.EqualFold(k, "token") || strings.EqualFold(k, "Cookie")
}

func effectivePort(u *url.URL) string {
	if u == nil {
		return ""
	}
	if p := u.Port(); p != "" {
		return p
	}
	if strings.EqualFold(u.Scheme, "https") {
		return "443"
	}
	if strings.EqualFold(u.Scheme, "http") {
		return "80"
	}
	return ""
}

func (c *Client) isSameOrigin(u *url.URL) bool {
	if u == nil || c.baseURL == nil {
		return false
	}
	return strings.EqualFold(u.Scheme, c.baseURL.Scheme) &&
		strings.EqualFold(u.Hostname(), c.baseURL.Hostname()) &&
		effectivePort(u) == effectivePort(c.baseURL)
}

func (c *Client) resolve(path string) (string, error) {
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
		u, err := url.Parse(path)
		if err != nil {
			return "", err
		}
		if !c.isSameOrigin(u) {
			return "", errors.New("disallowed cross-origin request URL")
		}
		return u.String(), nil
	}
	ref, err := url.Parse(path)
	if err != nil {
		return "", err
	}
	base := *c.baseURL
	if strings.HasPrefix(path, "/") {
		// Preserve base URL path prefixes such as /njwhd when joining /login.
		base.Path = strings.TrimRight(base.Path, "/") + ref.Path
		base.RawQuery = ref.RawQuery
		base.Fragment = ref.Fragment
		return base.String(), nil
	}
	return c.baseURL.ResolveReference(ref).String(), nil
}

func isRedirect(status int) bool {
	return status == http.StatusMovedPermanently ||
		status == http.StatusFound ||
		status == http.StatusSeeOther ||
		status == http.StatusTemporaryRedirect ||
		status == http.StatusPermanentRedirect
}

func classifyNetError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return model.NewAPIError(http.StatusGatewayTimeout, "UPSTREAM_TIMEOUT", "Upstream request timed out", err)
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return model.NewAPIError(http.StatusGatewayTimeout, "UPSTREAM_TIMEOUT", "Upstream request timed out", err)
	}
	return model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Upstream network request failed", err)
}
