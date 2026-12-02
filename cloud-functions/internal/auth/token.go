package auth

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"xykcb-server/internal/model"
)

const (
	tokenPrefix    = "xykcb1."
	maxTokenLength = 32768
	SessionTTL     = 2 * time.Hour
	ChallengeTTL   = 5 * time.Minute

	typeSession   = "session"
	typeChallenge = "challenge"
)

// SerializedCookie holds an upstream HTTP cookie serialized inside an encrypted token.
type SerializedCookie struct {
	Name   string `json:"n"`
	Value  string `json:"v"`
	Domain string `json:"d,omitempty"`
	Path   string `json:"p,omitempty"`
	Secure bool   `json:"s,omitempty"`
}

// SessionClaims represents an authenticated upstream school session.
type SessionClaims struct {
	Type          string             `json:"typ"`
	School        string             `json:"sch"`
	Account       string             `json:"acc"`
	UpstreamToken string             `json:"tok,omitempty"`
	Cookies       []SerializedCookie `json:"ck,omitempty"`
	IssuedAt      int64              `json:"iat"`
	ExpiresAt     int64              `json:"exp"`
}

// ChallengeClaims binds an interactive captcha request to its pre-login cookies.
type ChallengeClaims struct {
	Type      string             `json:"typ"`
	School    string             `json:"sch"`
	Cookies   []SerializedCookie `json:"ck"`
	IssuedAt  int64              `json:"iat"`
	ExpiresAt int64              `json:"exp"`
}

// Codec seals and unseals stateless AES-256-GCM session and challenge tokens.
type Codec struct {
	aead cipher.AEAD
	now  func() time.Time
}

var (
	defaultOnce  sync.Once
	defaultCodec *Codec
)

// DefaultCodec returns the process-wide token codec configured from XYKCB_SESSION_SECRET.
func DefaultCodec() *Codec {
	defaultOnce.Do(func() {
		secret := strings.TrimSpace(os.Getenv("XYKCB_SESSION_SECRET"))
		var key [32]byte
		if secret == "" {
			if _, err := io.ReadFull(rand.Reader, key[:]); err != nil {
				panic("failed to generate ephemeral session secret: " + err.Error())
			}
			slog.Warn("XYKCB_SESSION_SECRET is not set; using ephemeral key unsuitable for multi-instance Cloud Functions")
		} else {
			key = sha256.Sum256([]byte(secret))
		}
		defaultCodec = mustNewCodec(key[:])
	})
	return defaultCodec
}

// NewCodec creates a deterministic Codec from a secret string (primarily for tests).
func NewCodec(secret string) *Codec {
	key := sha256.Sum256([]byte(secret))
	return mustNewCodec(key[:])
}

// NewCodecWithClock creates a Codec with a custom clock function (for testing TTL expiry).
func NewCodecWithClock(secret string, now func() time.Time) *Codec {
	c := NewCodec(secret)
	if now != nil {
		c.now = now
	}
	return c
}

func mustNewCodec(key []byte) *Codec {
	block, err := aes.NewCipher(key)
	if err != nil {
		panic(err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		panic(err)
	}
	return &Codec{aead: aead, now: time.Now}
}

// SealSession encrypts an upstream school session into an opaque token.
func (c *Codec) SealSession(claims SessionClaims) (string, int64, error) {
	now := c.now()
	exp := now.Add(SessionTTL).Unix()
	claims.Type = typeSession
	claims.IssuedAt = now.Unix()
	claims.ExpiresAt = exp
	tok, err := c.sealJSON(claims)
	return tok, exp, err
}

// OpenSession decrypts and validates a session token.
func (c *Codec) OpenSession(token string) (SessionClaims, error) {
	var claims SessionClaims
	if err := c.openJSON(token, &claims); err != nil {
		return SessionClaims{}, model.NewAPIError(http.StatusUnauthorized, "SESSION_EXPIRED", "Invalid or expired session token", err)
	}
	if claims.Type != typeSession || claims.School == "" || claims.Account == "" {
		return SessionClaims{}, model.NewAPIError(http.StatusUnauthorized, "SESSION_EXPIRED", "Invalid session token payload", nil)
	}
	if c.now().Unix() >= claims.ExpiresAt {
		return SessionClaims{}, model.NewAPIError(http.StatusUnauthorized, "SESSION_EXPIRED", "Session token expired", nil)
	}
	return claims, nil
}

// SealChallenge encrypts a pre-login captcha challenge and its cookies.
func (c *Codec) SealChallenge(school string, cookies []SerializedCookie) (string, int64, error) {
	now := c.now()
	exp := now.Add(ChallengeTTL).Unix()
	claims := ChallengeClaims{
		Type:      typeChallenge,
		School:    school,
		Cookies:   cookies,
		IssuedAt:  now.Unix(),
		ExpiresAt: exp,
	}
	tok, err := c.sealJSON(claims)
	return tok, exp, err
}

// OpenChallenge decrypts and validates a captcha challenge token for a target school.
func (c *Codec) OpenChallenge(token, expectedSchool string) (ChallengeClaims, error) {
	var claims ChallengeClaims
	if err := c.openJSON(token, &claims); err != nil {
		return ChallengeClaims{}, model.NewAPIError(http.StatusUnauthorized, "INVALID_CAPTCHA", "Invalid or expired captcha challenge", err)
	}
	if claims.Type != typeChallenge || claims.School == "" || (expectedSchool != "" && claims.School != expectedSchool) {
		return ChallengeClaims{}, model.NewAPIError(http.StatusUnauthorized, "INVALID_CAPTCHA", "Captcha challenge does not match target school", nil)
	}
	if c.now().Unix() >= claims.ExpiresAt {
		return ChallengeClaims{}, model.NewAPIError(http.StatusUnauthorized, "INVALID_CAPTCHA", "Captcha challenge expired", nil)
	}
	return claims, nil
}

func (c *Codec) sealJSON(v any) (string, error) {
	plain, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, c.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	sealed := c.aead.Seal(nonce, nonce, plain, nil)
	return tokenPrefix + base64.RawURLEncoding.EncodeToString(sealed), nil
}

func (c *Codec) openJSON(token string, out any) error {
	if len(token) > maxTokenLength {
		return errors.New("token exceeds maximum length")
	}
	if !strings.HasPrefix(token, tokenPrefix) {
		return errors.New("missing token prefix")
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(token, tokenPrefix))
	if err != nil {
		return err
	}
	nonceSize := c.aead.NonceSize()
	if len(raw) <= nonceSize {
		return errors.New("ciphertext too short")
	}
	nonce, ciphertext := raw[:nonceSize], raw[nonceSize:]
	plain, err := c.aead.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return err
	}
	return json.Unmarshal(plain, out)
}
