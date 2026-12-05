package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"xykcb-server/internal/model"
)

func TestCreateAndCloseSession(t *testing.T) {
	var createCalls atomic.Int32
	var deleteCalls atomic.Int32
	var lastAuth string
	var gotAuthMode string
	var gotIdleTTL int
	var gotTokensLen int
	var rawCreateBody string

	repeater := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastAuth = r.Header.Get("Authorization")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/rooms":
			createCalls.Add(1)
			rawBytes, readErr := io.ReadAll(r.Body)
			if readErr != nil {
				t.Fatalf("read create body: %v", readErr)
			}
			rawCreateBody = string(rawBytes)
			var body struct {
				AuthMode       string            `json:"auth_mode"`
				IdleTTLSeconds int               `json:"idle_ttl_seconds"`
				Metadata       map[string]string `json:"metadata"`
				JoinTokens     []struct {
					Token           string `json:"token"`
					Subject         string `json:"subject"`
					MaxConnections  int    `json:"max_connections"`
					ReplaceExisting bool   `json:"replace_existing"`
				} `json:"join_tokens"`
			}
			if err := json.Unmarshal(rawBytes, &body); err != nil {
				t.Fatalf("decode create body: %v", err)
			}
			if body.Metadata["app"] != "xykcb" || body.Metadata["channel"] != "miniapp-bridge" {
				t.Fatalf("unexpected repeater metadata: %+v", body.Metadata)
			}
			gotAuthMode = body.AuthMode
			gotIdleTTL = body.IdleTTLSeconds
			gotTokensLen = len(body.JoinTokens)

			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"protocol": 1,
				"room": map[string]any{
					"id":               "r_bridge123",
					"idle_ttl_seconds": body.IdleTTLSeconds,
				},
				"ws_path": "/v1/rooms/r_bridge123/ws",
				"ws_url":  "ws://internal-backend/v1/rooms/r_bridge123/ws",
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/rooms/r_bridge123":
			deleteCalls.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer repeater.Close()

	client := NewClient(Config{
		RepeaterURL:    repeater.URL,
		APIKey:         "xr_test_secret_key",
		PublicWSURL:    "wss://relay.example.com",
		IdleTTLSeconds: 420,
		CloseSecret:    []byte("close-secret-123456"),
	})

	sess, err := client.CreateSession(context.Background())
	if err != nil {
		t.Fatalf("CreateSession failed: %v", err)
	}
	if createCalls.Load() != 1 || lastAuth != "Bearer xr_test_secret_key" {
		t.Fatalf("unexpected repeater call: count=%d auth=%q", createCalls.Load(), lastAuth)
	}
	if gotAuthMode != "token" || gotIdleTTL != 420 || gotTokensLen != 2 {
		t.Fatalf("unexpected room options: mode=%q ttl=%d tokens=%d", gotAuthMode, gotIdleTTL, gotTokensLen)
	}
	if sess.RoomID != "r_bridge123" || sess.WSURL != "wss://relay.example.com/v1/rooms/r_bridge123/ws" {
		t.Fatalf("unexpected session response: %+v", sess)
	}
	if len(sess.HostToken) < 32 || len(sess.WebToken) < 32 || len(sess.SessionKey) < 32 ||
		sess.HostToken == sess.WebToken || sess.SessionKey == sess.HostToken || sess.SessionKey == sess.WebToken ||
		sess.CloseToken == "" {
		t.Fatalf("invalid tokens generated: %+v", sess)
	}
	if strings.Contains(rawCreateBody, sess.SessionKey) || strings.Contains(rawCreateBody, "sessionKey") {
		t.Fatalf("sessionKey leaked in XiaoyuRepeater create room payload: %s", rawCreateBody)
	}

	// Tampered closeToken is rejected before reaching XiaoyuRepeater.
	err = client.CloseSession(context.Background(), sess.RoomID, "tampered")
	var apiErr *model.APIError
	if !errors.As(err, &apiErr) || apiErr.HTTPStatus != http.StatusForbidden || apiErr.Code != "INVALID_CLOSE_TOKEN" {
		t.Fatalf("expected 403 INVALID_CLOSE_TOKEN, got %v", err)
	}
	if deleteCalls.Load() != 0 {
		t.Fatalf("expected 0 delete calls on invalid closeToken, got %d", deleteCalls.Load())
	}

	if err := client.CloseSession(context.Background(), sess.RoomID, sess.CloseToken); err != nil {
		t.Fatalf("CloseSession failed: %v", err)
	}
	if deleteCalls.Load() != 1 {
		t.Fatalf("expected 1 delete call, got %d", deleteCalls.Load())
	}

	// Unconfigured client returns 503 BRIDGE_NOT_CONFIGURED.
	unconfigured := NewClient(Config{})
	if unconfigured.Enabled() {
		t.Fatalf("expected disabled client")
	}
	_, err = unconfigured.CreateSession(context.Background())
	if !errors.As(err, &apiErr) || apiErr.HTTPStatus != http.StatusServiceUnavailable || !strings.Contains(apiErr.Code, "BRIDGE_NOT_CONFIGURED") {
		t.Fatalf("expected 503 BRIDGE_NOT_CONFIGURED, got %v", err)
	}

	// Missing PublicWSURL (even when RepeaterURL and APIKey are set) must be disabled and must not derive WS URL.
	noWSURL := NewClient(Config{
		RepeaterURL: repeater.URL,
		APIKey:      "xr_test_secret_key",
		CloseSecret: []byte("close-secret-123456"),
	})
	if noWSURL.Enabled() {
		t.Fatalf("expected client without PublicWSURL to be disabled")
	}
	callsBefore := createCalls.Load()
	_, err = noWSURL.CreateSession(context.Background())
	if !errors.As(err, &apiErr) || apiErr.HTTPStatus != http.StatusServiceUnavailable || apiErr.Code != "BRIDGE_NOT_CONFIGURED" {
		t.Fatalf("expected 503 BRIDGE_NOT_CONFIGURED when PublicWSURL missing, got %v", err)
	}
	if createCalls.Load() != callsBefore {
		t.Fatalf("expected no upstream call when PublicWSURL missing, got %d", createCalls.Load()-callsBefore)
	}

	// Invalid PublicWSURL scheme must be rejected.
	badWSURL := NewClient(Config{
		RepeaterURL: repeater.URL,
		APIKey:      "xr_test_secret_key",
		PublicWSURL: "https://relay.example.com",
		CloseSecret: []byte("close-secret-123456"),
	})
	if badWSURL.Enabled() {
		t.Fatalf("expected client with non-ws/wss PublicWSURL to be disabled")
	}
	_, err = badWSURL.CreateSession(context.Background())
	if !errors.As(err, &apiErr) || apiErr.HTTPStatus != http.StatusServiceUnavailable || apiErr.Code != "BRIDGE_NOT_CONFIGURED" {
		t.Fatalf("expected 503 BRIDGE_NOT_CONFIGURED when PublicWSURL has invalid scheme, got %v", err)
	}
}

func TestLoadConfigFromEnvDoesNotDerivePublicWSURL(t *testing.T) {
	t.Setenv("XYKCB_REPEATER_URL", "https://repeater.example.com/")
	t.Setenv("XYKCB_REPEATER_API_KEY", "xr_key_123")
	t.Setenv("XYKCB_REPEATER_PUBLIC_WS_URL", "")
	t.Setenv("XYKCB_SESSION_SECRET", "session-secret-123")

	cfg := LoadConfigFromEnv()
	if cfg.PublicWSURL != "" {
		t.Fatalf("expected empty PublicWSURL without derivation, got %q", cfg.PublicWSURL)
	}
	if NewClient(cfg).Enabled() {
		t.Fatalf("expected client loaded without XYKCB_REPEATER_PUBLIC_WS_URL to be disabled")
	}

	t.Setenv("XYKCB_REPEATER_PUBLIC_WS_URL", "wss://ws.repeater.example.com/")
	cfgWithWS := LoadConfigFromEnv()
	if cfgWithWS.PublicWSURL != "wss://ws.repeater.example.com" {
		t.Fatalf("unexpected PublicWSURL: %q", cfgWithWS.PublicWSURL)
	}
	if !NewClient(cfgWithWS).Enabled() {
		t.Fatalf("expected client with explicit PublicWSURL to be enabled")
	}
}

func TestCreateSessionRetriesRateLimit(t *testing.T) {
	t.Cleanup(SetRateLimitRetryForTest(80*time.Millisecond, 10*time.Millisecond))

	var calls atomic.Int32
	repeater := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/rooms" {
			n := calls.Add(1)
			if n <= 2 {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"protocol": 1,
				"room":     map[string]any{"id": "r_retry_ok", "idle_ttl_seconds": 300},
				"ws_path":  "/v1/rooms/r_retry_ok/ws",
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer repeater.Close()

	client := NewClient(Config{
		RepeaterURL: repeater.URL,
		APIKey:      "xr_test_secret_key",
		PublicWSURL: "wss://relay.example.com",
		CloseSecret: []byte("close-secret-123456"),
	})

	sess, err := client.CreateSession(context.Background())
	if err != nil {
		t.Fatalf("expected CreateSession to recover after 429 retries, got %v", err)
	}
	if sess.RoomID != "r_retry_ok" || calls.Load() != 3 {
		t.Fatalf("unexpected recovery result: sess=%+v calls=%d", sess, calls.Load())
	}

	// Persistent 429 returns 429 RATE_LIMITED after window expires.
	alwaysBusy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer alwaysBusy.Close()

	busyClient := NewClient(Config{
		RepeaterURL: alwaysBusy.URL,
		APIKey:      "xr_test_secret_key",
		PublicWSURL: "wss://relay.example.com",
		CloseSecret: []byte("close-secret-123456"),
	})
	_, err = busyClient.CreateSession(context.Background())
	var apiErr *model.APIError
	if !errors.As(err, &apiErr) || apiErr.HTTPStatus != http.StatusTooManyRequests || apiErr.Code != "RATE_LIMITED" {
		t.Fatalf("expected 429 RATE_LIMITED after retry window, got %v", err)
	}
}
