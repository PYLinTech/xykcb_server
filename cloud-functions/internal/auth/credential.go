package auth

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"

	"xykcb-server/internal/model"
)

const (
	credentialPrefix    = "xykcb-cred1."
	credentialAlgorithm = "RSA-OAEP-256"
	maxCredentialLength = 4096
	minRSAKeyBits       = 2048
)

// CredentialPayload is the JSON plaintext sealed inside an RSA-OAEP-256 encrypted credential.
type CredentialPayload struct {
	Version  int    `json:"v"`
	School   string `json:"sch"`
	Account  string `json:"acc"`
	Password string `json:"pwd"`
}

// CredentialCipher holds the server's RSA private key used to decrypt login credentials sent by clients.
type CredentialCipher struct {
	privateKey   *rsa.PrivateKey
	keyID        string
	publicKeyPEM string
}

var (
	defaultCredentialOnce   sync.Once
	defaultCredentialCipher *CredentialCipher
)

// DefaultCredentialCipher returns the process-wide CredentialCipher configured from XYKCB_CREDENTIAL_PRIVATE_KEY.
func DefaultCredentialCipher() *CredentialCipher {
	defaultCredentialOnce.Do(func() {
		raw := strings.TrimSpace(os.Getenv("XYKCB_CREDENTIAL_PRIVATE_KEY"))
		if raw == "" {
			slog.Warn("XYKCB_CREDENTIAL_PRIVATE_KEY is not set; using ephemeral RSA-2048 key unsuitable for multi-instance Cloud Functions")
			defaultCredentialCipher = NewEphemeralCredentialCipher()
			return
		}
		cipher, err := NewCredentialCipherFromPEM(raw)
		if err != nil {
			slog.Error("invalid XYKCB_CREDENTIAL_PRIVATE_KEY; falling back to ephemeral RSA-2048 key", "error", err)
			defaultCredentialCipher = NewEphemeralCredentialCipher()
			return
		}
		defaultCredentialCipher = cipher
	})
	return defaultCredentialCipher
}

// NewEphemeralCredentialCipher generates a fresh 2048-bit RSA keypair (for dev/tests or unconfigured processes).
func NewEphemeralCredentialCipher() *CredentialCipher {
	priv, err := rsa.GenerateKey(rand.Reader, minRSAKeyBits)
	if err != nil {
		panic("failed to generate ephemeral RSA key: " + err.Error())
	}
	c, err := NewCredentialCipher(priv)
	if err != nil {
		panic(err)
	}
	return c
}

// NewCredentialCipherFromPEM parses a PKCS#8 or PKCS#1 RSA private key from raw PEM, escaped-newline PEM, or base64-encoded PEM.
func NewCredentialCipherFromPEM(raw string) (*CredentialCipher, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("empty private key")
	}

	var candidates []string
	if strings.Contains(trimmed, "-----BEGIN ") {
		candidates = append(candidates, strings.ReplaceAll(trimmed, `\n`, "\n"))
	} else {
		if decoded, err := base64.StdEncoding.DecodeString(trimmed); err == nil {
			candidates = append(candidates, string(decoded))
		}
		candidates = append(candidates, strings.ReplaceAll(trimmed, `\n`, "\n"))
	}

	var block *pem.Block
	for _, cand := range candidates {
		b, _ := pem.Decode([]byte(cand))
		if b != nil {
			block = b
			break
		}
	}
	if block == nil {
		return nil, errors.New("failed to decode PEM private key")
	}

	var rsaPriv *rsa.PrivateKey
	switch block.Type {
	case "PRIVATE KEY":
		parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, err
		}
		k, ok := parsed.(*rsa.PrivateKey)
		if !ok {
			return nil, errors.New("PKCS#8 key is not an RSA private key")
		}
		rsaPriv = k
	case "RSA PRIVATE KEY":
		k, err := x509.ParsePKCS1PrivateKey(block.Bytes)
		if err != nil {
			return nil, err
		}
		rsaPriv = k
	default:
		if parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
			if k, ok := parsed.(*rsa.PrivateKey); ok {
				rsaPriv = k
			}
		} else if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
			rsaPriv = k
		}
		if rsaPriv == nil {
			return nil, fmt.Errorf("unsupported PEM block type %q", block.Type)
		}
	}

	return NewCredentialCipher(rsaPriv)
}

// NewCredentialCipher constructs a CredentialCipher from an RSA private key (>= 2048 bits).
func NewCredentialCipher(priv *rsa.PrivateKey) (*CredentialCipher, error) {
	if priv == nil {
		return nil, errors.New("nil RSA private key")
	}
	if priv.N.BitLen() < minRSAKeyBits {
		return nil, fmt.Errorf("RSA key must be at least %d bits", minRSAKeyBits)
	}
	spkiDER, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(spkiDER)
	keyID := hex.EncodeToString(sum[:8])
	pubPEM := string(pem.EncodeToMemory(&pem.Block{
		Type:  "PUBLIC KEY",
		Bytes: spkiDER,
	}))
	return &CredentialCipher{
		privateKey:   priv,
		keyID:        keyID,
		publicKeyPEM: pubPEM,
	}, nil
}

// PublicKey returns the SPKI public key metadata safe to share with clients.
func (c *CredentialCipher) PublicKey() model.AuthPublicKeyResponse {
	return model.AuthPublicKeyResponse{
		KeyID:     c.keyID,
		Algorithm: credentialAlgorithm,
		PublicKey: c.publicKeyPEM,
	}
}

// KeyID returns the short SHA-256 fingerprint of the current SPKI public key.
func (c *CredentialCipher) KeyID() string {
	return c.keyID
}

// Encrypt seals school, account, and password with RSA-OAEP-256 into an opaque client credential token.
func (c *CredentialCipher) Encrypt(school, account, password string) (string, error) {
	return EncryptWithPublicKeyPEM(c.publicKeyPEM, c.keyID, school, account, password)
}

// EncryptWithPublicKeyPEM seals credentials using a SPKI PEM public key fetched from GET /api/v1/auth/public-key.
func EncryptWithPublicKeyPEM(publicKeyPEM, keyID, school, account, password string) (string, error) {
	block, _ := pem.Decode([]byte(publicKeyPEM))
	if block == nil {
		return "", errors.New("invalid SPKI public key PEM")
	}
	parsedPub, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return "", err
	}
	rsaPub, ok := parsedPub.(*rsa.PublicKey)
	if !ok {
		return "", errors.New("public key is not RSA")
	}
	payload := CredentialPayload{
		Version:  1,
		School:   strings.TrimSpace(school),
		Account:  strings.TrimSpace(account),
		Password: password,
	}
	plain, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	cipherBytes, err := rsa.EncryptOAEP(sha256.New(), rand.Reader, rsaPub, plain, nil)
	if err != nil {
		return "", err
	}
	return credentialPrefix + keyID + "." + base64.RawURLEncoding.EncodeToString(cipherBytes), nil
}

func (c *CredentialCipher) parseCredentialToken(token string) ([]byte, error) {
	if len(token) > maxCredentialLength {
		return nil, model.NewAPIError(http.StatusBadRequest, "BAD_REQUEST", "Encrypted credential exceeds maximum length", nil)
	}
	if !strings.HasPrefix(token, credentialPrefix) {
		return nil, model.NewAPIError(http.StatusBadRequest, "BAD_REQUEST", "Invalid encrypted credential format", nil)
	}
	rest := strings.TrimPrefix(token, credentialPrefix)
	parts := strings.SplitN(rest, ".", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return nil, model.NewAPIError(http.StatusBadRequest, "BAD_REQUEST", "Invalid encrypted credential structure", nil)
	}
	keyID, encoded := parts[0], parts[1]
	if keyID != c.keyID {
		return nil, model.NewAPIError(http.StatusUnauthorized, "CREDENTIAL_KEY_EXPIRED", "Credential encryption key has rotated; please sign in again", nil)
	}

	cipherBytes, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return nil, model.NewAPIError(http.StatusBadRequest, "BAD_REQUEST", "Invalid encrypted credential encoding", err)
	}
	return cipherBytes, nil
}

// ValidateFormatAndKeyID checks credential token structure, keyID, and base64url encoding without RSA decryption.
func (c *CredentialCipher) ValidateFormatAndKeyID(token string) error {
	_, err := c.parseCredentialToken(token)
	return err
}

// DecryptPayload unseals an encrypted credential token without enforcing expected school/account.
func (c *CredentialCipher) DecryptPayload(token string) (CredentialPayload, error) {
	cipherBytes, err := c.parseCredentialToken(token)
	if err != nil {
		return CredentialPayload{}, err
	}

	plain, err := rsa.DecryptOAEP(sha256.New(), rand.Reader, c.privateKey, cipherBytes, nil)
	if err != nil {
		return CredentialPayload{}, model.NewAPIError(http.StatusUnauthorized, "CREDENTIAL_KEY_EXPIRED", "Failed to decrypt credential with current server key", err)
	}
	defer zeroBytes(plain)

	var payload CredentialPayload
	if err := json.Unmarshal(plain, &payload); err != nil {
		return CredentialPayload{}, model.NewAPIError(http.StatusBadRequest, "BAD_REQUEST", "Malformed credential payload", err)
	}
	if payload.Version != 1 {
		return CredentialPayload{}, model.NewAPIError(http.StatusBadRequest, "BAD_REQUEST", "Unsupported credential version", nil)
	}
	payload.School = strings.TrimSpace(payload.School)
	payload.Account = strings.TrimSpace(payload.Account)
	if payload.School == "" || payload.Account == "" || payload.Password == "" {
		return CredentialPayload{}, model.NewAPIError(http.StatusBadRequest, "BAD_REQUEST", "Credential school, account, or password is empty", nil)
	}
	return payload, nil
}

// Decrypt unseals an encrypted credential token and verifies that school and account match the request.
func (c *CredentialCipher) Decrypt(token, expectedSchool, expectedAccount string) (string, error) {
	payload, err := c.DecryptPayload(token)
	if err != nil {
		return "", err
	}
	if !strings.EqualFold(payload.School, strings.TrimSpace(expectedSchool)) ||
		payload.Account != strings.TrimSpace(expectedAccount) {
		return "", model.NewAPIError(http.StatusBadRequest, "BAD_REQUEST", "Encrypted credential does not match target school or account", nil)
	}
	return payload.Password, nil
}

func zeroBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
	_ = io.Discard
}
