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
	"net/http"
	"os"
	"strings"
	"sync"

	"xykcb-server/internal/model"
)

const (
	credentialPrefix      = "xykcb-cred1."
	credentialAlgorithm   = "RSA-OAEP-256"
	maxCredentialLength   = 4096
	minRSAKeyBits         = 2048
	maxCredentialKeyParts = 8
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

// NewCredentialCipherFromEnv creates a CredentialCipher strictly from XYKCB_CREDENTIAL_PRIVATE_KEY
// or contiguous split parts XYKCB_CREDENTIAL_PRIVATE_KEY_1..XYKCB_CREDENTIAL_PRIVATE_KEY_8.
func NewCredentialCipherFromEnv() (*CredentialCipher, error) {
	single := strings.TrimSpace(os.Getenv("XYKCB_CREDENTIAL_PRIVATE_KEY"))
	parts := make([]string, maxCredentialKeyParts+1)
	lastSet := 0
	for i := 1; i <= maxCredentialKeyParts; i++ {
		val := strings.TrimSpace(os.Getenv(fmt.Sprintf("XYKCB_CREDENTIAL_PRIVATE_KEY_%d", i)))
		parts[i] = val
		if val != "" {
			lastSet = i
		}
	}

	if single != "" && lastSet > 0 {
		return nil, errors.New("cannot set both XYKCB_CREDENTIAL_PRIVATE_KEY and XYKCB_CREDENTIAL_PRIVATE_KEY_1..N")
	}
	if single == "" && lastSet == 0 {
		return nil, errors.New("XYKCB_CREDENTIAL_PRIVATE_KEY (or XYKCB_CREDENTIAL_PRIVATE_KEY_1..N) environment variable is required")
	}

	raw := single
	if raw == "" {
		var sb strings.Builder
		for i := 1; i <= lastSet; i++ {
			if parts[i] == "" {
				return nil, fmt.Errorf("missing XYKCB_CREDENTIAL_PRIVATE_KEY_%d before XYKCB_CREDENTIAL_PRIVATE_KEY_%d", i, lastSet)
			}
			sb.WriteString(parts[i])
		}
		raw = sb.String()
	}

	cipher, err := NewCredentialCipherFromPEM(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid XYKCB_CREDENTIAL_PRIVATE_KEY: %w", err)
	}
	return cipher, nil
}

// DefaultCredentialCipher returns the process-wide CredentialCipher strictly configured from XYKCB_CREDENTIAL_PRIVATE_KEY
// or XYKCB_CREDENTIAL_PRIVATE_KEY_1..N.
func DefaultCredentialCipher() *CredentialCipher {
	defaultCredentialOnce.Do(func() {
		cipher, err := NewCredentialCipherFromEnv()
		if err != nil {
			panic(err)
		}
		defaultCredentialCipher = cipher
	})
	return defaultCredentialCipher
}

func parseRSAPrivateKeyDER(der []byte) (*rsa.PrivateKey, error) {
	if parsed, err := x509.ParsePKCS8PrivateKey(der); err == nil {
		k, ok := parsed.(*rsa.PrivateKey)
		if !ok {
			return nil, errors.New("PKCS#8 key is not an RSA private key")
		}
		return k, nil
	}
	if k, err := x509.ParsePKCS1PrivateKey(der); err == nil {
		return k, nil
	}
	return nil, errors.New("failed to parse PKCS#8 or PKCS#1 DER RSA private key")
}

// NewCredentialCipherFromPEM parses a PKCS#8 or PKCS#1 RSA private key from raw PEM, escaped-newline PEM, base64-encoded PEM, or base64-encoded DER.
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
		if !strings.Contains(trimmed, "-----BEGIN ") {
			compact := strings.Map(func(r rune) rune {
				if r == ' ' || r == '\t' || r == '\r' || r == '\n' {
					return -1
				}
				return r
			}, trimmed)
			decoded, err := base64.StdEncoding.DecodeString(compact)
			if err != nil {
				decoded, err = base64.RawStdEncoding.DecodeString(compact)
			}
			if err == nil {
				if rsaPriv, derErr := parseRSAPrivateKeyDER(decoded); derErr == nil {
					return NewCredentialCipher(rsaPriv)
				}
			}
		}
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
		k, err := parseRSAPrivateKeyDER(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("unsupported PEM block type %q", block.Type)
		}
		rsaPriv = k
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
