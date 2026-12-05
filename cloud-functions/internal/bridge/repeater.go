package bridge

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"xykcb-server/internal/model"
)

const (
	defaultIdleTTLSeconds = 300
	minIdleTTLSeconds     = 60
	maxIdleTTLSeconds     = 3600
	httpTimeout           = 8 * time.Second
	maxRepeaterCreateBody = 1 << 20
	maxRepeaterCloseDrain = 128 << 10
)

var (
	rateLimitRetryWindow   = 30 * time.Second
	rateLimitRetryInterval = 1 * time.Second
)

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

// Config configures the XiaoyuRepeater control-plane HTTP client.
type Config struct {
	RepeaterURL    string
	APIKey         string
	PublicWSURL    string
	IdleTTLSeconds int
	CloseSecret    []byte
	HTTPClient     *http.Client
}

// Session contains per-session room credentials returned to the Mini Program host.
type Session struct {
	RoomID             string `json:"roomId"`
	HostToken          string `json:"hostToken"`
	WebToken           string `json:"webToken"`
	CloseToken         string `json:"closeToken"`
	SessionKey         string `json:"sessionKey"`
	WSURL              string `json:"wsUrl"`
	ExpiresIdleSeconds int    `json:"expiresIdleSeconds"`
}

// Client provisions and closes stateless token-auth relay rooms in XiaoyuRepeater.
type Client struct {
	cfg      Config
	closeKey []byte
	http     *http.Client
}

var (
	defaultOnce   sync.Once
	defaultClient *Client
)

// DefaultClient returns a lazily initialized process-wide repeater bridge client.
func DefaultClient() *Client {
	defaultOnce.Do(func() {
		defaultClient = NewClient(LoadConfigFromEnv())
	})
	return defaultClient
}

// LoadConfigFromEnv reads repeater configuration from environment variables.
func LoadConfigFromEnv() Config {
	idleTTL := defaultIdleTTLSeconds
	if raw := strings.TrimSpace(os.Getenv("XYKCB_REPEATER_IDLE_TTL_SECONDS")); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil {
			idleTTL = parsed
		}
	}
	apiKey := strings.TrimSpace(os.Getenv("XYKCB_REPEATER_API_KEY"))
	sessionSecret := strings.TrimSpace(os.Getenv("XYKCB_SESSION_SECRET"))
	var closeSecret []byte
	if apiKey != "" || sessionSecret != "" {
		sum := sha256.Sum256([]byte("xykcb-miniapp-bridge-v1:" + sessionSecret + ":" + apiKey))
		closeSecret = sum[:]
	}
	return Config{
		RepeaterURL:    strings.TrimRight(strings.TrimSpace(os.Getenv("XYKCB_REPEATER_URL")), "/"),
		APIKey:         apiKey,
		PublicWSURL:    strings.TrimRight(strings.TrimSpace(os.Getenv("XYKCB_REPEATER_PUBLIC_WS_URL")), "/"),
		IdleTTLSeconds: idleTTL,
		CloseSecret:    closeSecret,
	}
}

// NewClient constructs a repeater bridge Client from Config.
func NewClient(cfg Config) *Client {
	cfg.RepeaterURL = strings.TrimRight(strings.TrimSpace(cfg.RepeaterURL), "/")
	cfg.APIKey = strings.TrimSpace(cfg.APIKey)
	cfg.PublicWSURL = strings.TrimRight(strings.TrimSpace(cfg.PublicWSURL), "/")
	if cfg.IdleTTLSeconds <= 0 {
		cfg.IdleTTLSeconds = defaultIdleTTLSeconds
	}
	if cfg.IdleTTLSeconds < minIdleTTLSeconds {
		cfg.IdleTTLSeconds = minIdleTTLSeconds
	}
	if cfg.IdleTTLSeconds > maxIdleTTLSeconds {
		cfg.IdleTTLSeconds = maxIdleTTLSeconds
	}

	var closeKey []byte
	if len(cfg.CloseSecret) > 0 {
		sum := sha256.Sum256(cfg.CloseSecret)
		closeKey = sum[:]
	} else if cfg.APIKey != "" {
		sum := sha256.Sum256([]byte("xykcb-miniapp-bridge-v1::" + cfg.APIKey))
		closeKey = sum[:]
	}

	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{
			Timeout: httpTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	return &Client{
		cfg:      cfg,
		closeKey: closeKey,
		http:     httpClient,
	}
}

// Enabled reports whether repeater URL, API key, and public WebSocket URL are configured.
func (c *Client) Enabled() bool {
	return c != nil && c.cfg.RepeaterURL != "" && c.cfg.APIKey != "" && isValidPublicWSURL(c.cfg.PublicWSURL)
}

// CreateSession provisions a 2-participant token-authenticated relay room in XiaoyuRepeater.
func (c *Client) CreateSession(ctx context.Context) (*Session, error) {
	if !c.Enabled() {
		return nil, model.NewAPIError(http.StatusServiceUnavailable, "BRIDGE_NOT_CONFIGURED", "Mini program file bridge is not configured", nil)
	}
	parsedURL, err := url.Parse(c.cfg.RepeaterURL)
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Host == "" {
		return nil, model.NewAPIError(http.StatusServiceUnavailable, "BRIDGE_NOT_CONFIGURED", "Invalid repeater URL configuration", nil)
	}

	hostToken, err := randomToken(32)
	if err != nil {
		return nil, model.NewAPIError(http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to generate bridge token", nil)
	}
	webToken, err := randomToken(32)
	if err != nil {
		return nil, model.NewAPIError(http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to generate bridge token", nil)
	}
	sessionKey, err := randomToken(32)
	if err != nil {
		return nil, model.NewAPIError(http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to generate session integrity key", nil)
	}

	// Never send sessionKey to XiaoyuRepeater; it stays strictly between Mini Program host and Web.
	payload := map[string]any{
		"name":             "xykcb-miniapp",
		"max_participants": 2,
		"auth_mode":        "token",
		"idle_ttl_seconds": c.cfg.IdleTTLSeconds,
		"metadata": map[string]string{
			"app":     "xykcb",
			"channel": "miniapp-bridge",
		},
		"join_tokens": []map[string]any{
			{
				"token":            hostToken,
				"subject":          "host",
				"max_connections":  1,
				"replace_existing": true,
			},
			{
				"token":            webToken,
				"subject":          "web",
				"max_connections":  1,
				"replace_existing": true,
			},
		},
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, model.NewAPIError(http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to encode repeater request", nil)
	}

	var (
		raw            []byte
		rateLimitStart time.Time
	)
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.RepeaterURL+"/v1/rooms", bytes.NewReader(bodyBytes))
		if err != nil {
			return nil, model.NewAPIError(http.StatusBadGateway, "BRIDGE_UPSTREAM_ERROR", "Failed to build repeater request", nil)
		}
		req.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)
		req.Header.Set("Content-Type", "application/json")

		resp, err := c.http.Do(req)
		if err != nil {
			return nil, model.NewAPIError(http.StatusBadGateway, "BRIDGE_UPSTREAM_ERROR", "Failed to reach repeater service", nil)
		}

		if resp.StatusCode == http.StatusTooManyRequests {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			if rateLimitStart.IsZero() {
				rateLimitStart = time.Now()
			}
			remaining := rateLimitRetryWindow - time.Since(rateLimitStart)
			if remaining <= 0 {
				slog.Warn("repeater rate-limited room creation", "status", resp.StatusCode)
				return nil, model.NewAPIError(http.StatusTooManyRequests, "RATE_LIMITED", "Repeater room creation rate limited", nil)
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
				return nil, model.NewAPIError(http.StatusGatewayTimeout, "BRIDGE_UPSTREAM_ERROR", "Repeater request canceled", ctx.Err())
			case <-timer.C:
			}
			continue
		}

		raw, _ = io.ReadAll(io.LimitReader(resp.Body, maxRepeaterCreateBody))
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
			slog.Warn("repeater rejected room creation", "status", resp.StatusCode)
			return nil, model.NewAPIError(http.StatusBadGateway, "BRIDGE_UPSTREAM_ERROR", "Repeater rejected room creation", nil)
		}
		break
	}

	var parsed struct {
		Room struct {
			ID             string `json:"id"`
			IdleTTLSeconds int    `json:"idle_ttl_seconds"`
		} `json:"room"`
		WSPath string `json:"ws_path"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil || parsed.Room.ID == "" {
		return nil, model.NewAPIError(http.StatusBadGateway, "BRIDGE_UPSTREAM_ERROR", "Invalid repeater room response", nil)
	}

	wsPath := parsed.WSPath
	if wsPath == "" {
		wsPath = "/v1/rooms/" + parsed.Room.ID + "/ws"
	}
	wsURL := c.resolveWSURL(wsPath)
	if wsURL == "" {
		return nil, model.NewAPIError(http.StatusServiceUnavailable, "BRIDGE_NOT_CONFIGURED", "Invalid public WebSocket URL configuration", nil)
	}

	idleTTL := parsed.Room.IdleTTLSeconds
	if idleTTL <= 0 {
		idleTTL = c.cfg.IdleTTLSeconds
	}

	return &Session{
		RoomID:             parsed.Room.ID,
		HostToken:          hostToken,
		WebToken:           webToken,
		CloseToken:         c.signCloseToken(parsed.Room.ID),
		SessionKey:         sessionKey,
		WSURL:              wsURL,
		ExpiresIdleSeconds: idleTTL,
	}, nil
}

// CloseSession verifies closeToken and deletes the relay room in XiaoyuRepeater.
func (c *Client) CloseSession(ctx context.Context, roomID, closeToken string) error {
	if !c.Enabled() {
		return model.NewAPIError(http.StatusServiceUnavailable, "BRIDGE_NOT_CONFIGURED", "Mini program file bridge is not configured", nil)
	}
	roomID = strings.TrimSpace(roomID)
	closeToken = strings.TrimSpace(closeToken)
	if roomID == "" || strings.ContainsAny(roomID, "/?#\\") || closeToken == "" {
		return model.NewAPIError(http.StatusBadRequest, "BAD_REQUEST", "roomId and closeToken are required", nil)
	}
	if !c.verifyCloseToken(roomID, closeToken) {
		return model.NewAPIError(http.StatusForbidden, "INVALID_CLOSE_TOKEN", "Invalid bridge closeToken", nil)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.cfg.RepeaterURL+"/v1/rooms/"+url.PathEscape(roomID), nil)
	if err != nil {
		return model.NewAPIError(http.StatusBadGateway, "BRIDGE_UPSTREAM_ERROR", "Failed to build repeater delete request", nil)
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)

	resp, err := c.http.Do(req)
	if err != nil {
		return model.NewAPIError(http.StatusBadGateway, "BRIDGE_UPSTREAM_ERROR", "Failed to reach repeater service", nil)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxRepeaterCloseDrain))

	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotFound {
		return nil
	}
	return model.NewAPIError(http.StatusBadGateway, "BRIDGE_UPSTREAM_ERROR", "Repeater failed to close room", nil)
}

func isValidPublicWSURL(raw string) bool {
	if raw == "" {
		return false
	}
	pub, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return (strings.EqualFold(pub.Scheme, "ws") || strings.EqualFold(pub.Scheme, "wss")) && pub.Host != ""
}

func (c *Client) resolveWSURL(wsPath string) string {
	if !isValidPublicWSURL(c.cfg.PublicWSURL) {
		return ""
	}
	normalizedPath := "/" + strings.TrimLeft(wsPath, "/")
	return strings.TrimRight(c.cfg.PublicWSURL, "/") + normalizedPath
}

func (c *Client) signCloseToken(roomID string) string {
	mac := hmac.New(sha256.New, c.closeKey)
	mac.Write([]byte("room:" + roomID))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (c *Client) verifyCloseToken(roomID, token string) bool {
	if len(c.closeKey) == 0 {
		return false
	}
	expected := c.signCloseToken(roomID)
	return hmac.Equal([]byte(expected), []byte(token))
}

func randomToken(size int) (string, error) {
	buf := make([]byte, size)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}
