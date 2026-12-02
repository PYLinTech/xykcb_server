package auth

import (
	"testing"
	"time"
)

func TestSessionTokenRoundTripAndIsolation(t *testing.T) {
	now := time.Unix(1700000000, 0)
	codec := NewCodec("test-secret-key-32-bytes-minimum")
	codec.now = func() time.Time { return now }

	tok, exp, err := codec.SealSession(SessionClaims{
		School:        "hnit",
		Account:       "20240001",
		UpstreamToken: "upstream-abc",
		Cookies: []SerializedCookie{
			{Name: "JSESSIONID", Value: "xyz", Path: "/"},
		},
	})
	if err != nil {
		t.Fatalf("SealSession failed: %v", err)
	}
	if exp != now.Add(SessionTTL).Unix() {
		t.Fatalf("unexpected expiry: got %d, want %d", exp, now.Add(SessionTTL).Unix())
	}

	claims, err := codec.OpenSession(tok)
	if err != nil {
		t.Fatalf("OpenSession failed: %v", err)
	}
	if claims.School != "hnit" || claims.Account != "20240001" || claims.UpstreamToken != "upstream-abc" {
		t.Fatalf("unexpected claims: %+v", claims)
	}
	if len(claims.Cookies) != 1 || claims.Cookies[0].Value != "xyz" {
		t.Fatalf("unexpected cookies: %+v", claims.Cookies)
	}

	// Challenge tokens must never validate as session tokens.
	chTok, _, err := codec.SealChallenge("usc", []SerializedCookie{{Name: "JSESSIONID", Value: "pre"}})
	if err != nil {
		t.Fatalf("SealChallenge failed: %v", err)
	}
	if _, err := codec.OpenSession(chTok); err == nil {
		t.Fatal("expected challenge token to be rejected as session token")
	}

	// Session tokens must never validate as challenge tokens.
	if _, err := codec.OpenChallenge(tok, "hnit"); err == nil {
		t.Fatal("expected session token to be rejected as challenge token")
	}

	// School mismatch on challenge token must fail.
	if _, err := codec.OpenChallenge(chTok, "hynu"); err == nil {
		t.Fatal("expected challenge token school mismatch to fail")
	}

	// Tampered token must fail.
	tampered := tok[:len(tok)-2] + "aa"
	if _, err := codec.OpenSession(tampered); err == nil {
		t.Fatal("expected tampered token to be rejected")
	}

	// Expired authentic token must fail OpenSession.
	codec.now = func() time.Time { return now.Add(SessionTTL + time.Second) }
	if _, err := codec.OpenSession(tok); err == nil {
		t.Fatal("expected expired token to be rejected")
	}

	// Oversized token must fail cleanly without decoding.
	oversized := tokenPrefix + string(make([]byte, maxTokenLength+1))
	if _, err := codec.OpenSession(oversized); err == nil {
		t.Fatal("expected oversized token to be rejected")
	}
}

func TestNewCodecFromEnvRequiresSecret(t *testing.T) {
	t.Setenv("XYKCB_SESSION_SECRET", "")
	if _, err := NewCodecFromEnv(); err == nil {
		t.Fatal("expected NewCodecFromEnv to fail when XYKCB_SESSION_SECRET is empty")
	}

	t.Setenv("XYKCB_SESSION_SECRET", "   ")
	if _, err := NewCodecFromEnv(); err == nil {
		t.Fatal("expected NewCodecFromEnv to fail when XYKCB_SESSION_SECRET is whitespace")
	}

	t.Setenv("XYKCB_SESSION_SECRET", "explicit-production-secret-123456")
	codec, err := NewCodecFromEnv()
	if err != nil {
		t.Fatalf("expected NewCodecFromEnv to succeed, got: %v", err)
	}
	tok, _, err := codec.SealSession(SessionClaims{School: "hnit", Account: "20240001"})
	if err != nil {
		t.Fatalf("SealSession failed: %v", err)
	}
	if _, err := codec.OpenSession(tok); err != nil {
		t.Fatalf("OpenSession failed: %v", err)
	}
}
