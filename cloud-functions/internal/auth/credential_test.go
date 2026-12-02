package auth

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"net/http"
	"strings"
	"testing"
)

func newTestCredentialCipher(t *testing.T) *CredentialCipher {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, minRSAKeyBits)
	if err != nil {
		t.Fatalf("generate test RSA key: %v", err)
	}
	c, err := NewCredentialCipher(priv)
	if err != nil {
		t.Fatalf("construct test CredentialCipher: %v", err)
	}
	return c
}

func TestCredentialCipherRoundTripAndErrors(t *testing.T) {
	cipher := newTestCredentialCipher(t)
	pub := cipher.PublicKey()
	if pub.Algorithm != "RSA-OAEP-256" || pub.KeyID == "" || !strings.Contains(pub.PublicKey, "BEGIN PUBLIC KEY") {
		t.Fatalf("unexpected public key metadata: %+v", pub)
	}

	tok, err := EncryptWithPublicKeyPEM(pub.PublicKey, pub.KeyID, "hnit", "20240001", `pass"123!`)
	if err != nil {
		t.Fatalf("EncryptWithPublicKeyPEM failed: %v", err)
	}
	if !strings.HasPrefix(tok, credentialPrefix) || strings.Contains(tok, `pass"123!`) {
		t.Fatalf("unexpected credential token format: %s", tok)
	}

	payload, err := cipher.DecryptPayload(tok)
	if err != nil {
		t.Fatalf("DecryptPayload failed: %v", err)
	}
	if payload.School != "hnit" || payload.Account != "20240001" || payload.Password != `pass"123!` {
		t.Fatalf("unexpected DecryptPayload result: %+v", payload)
	}
	if err := cipher.ValidateFormatAndKeyID(tok); err != nil {
		t.Fatalf("ValidateFormatAndKeyID valid token failed: %v", err)
	}

	pwd, err := cipher.Decrypt(tok, "hnit", "20240001")
	if err != nil {
		t.Fatalf("Decrypt failed: %v", err)
	}
	if pwd != `pass"123!` {
		t.Fatalf("decrypted password mismatch: got %q", pwd)
	}

	// Bound school/account mismatch -> 400 BAD_REQUEST
	if _, err := cipher.Decrypt(tok, "usc", "20240001"); err == nil || !strings.Contains(err.Error(), "BAD_REQUEST") {
		t.Fatalf("expected BAD_REQUEST on school mismatch, got %v", err)
	}
	if _, err := cipher.Decrypt(tok, "hnit", "99999999"); err == nil || !strings.Contains(err.Error(), "BAD_REQUEST") {
		t.Fatalf("expected BAD_REQUEST on account mismatch, got %v", err)
	}

	// Wrong keyID / key rotation -> 401 CREDENTIAL_KEY_EXPIRED
	otherCipher := newTestCredentialCipher(t)
	otherTok, err := otherCipher.Encrypt("hnit", "20240001", `pass"123!`)
	if err != nil {
		t.Fatalf("otherCipher.Encrypt failed: %v", err)
	}
	if _, err := cipher.Decrypt(otherTok, "hnit", "20240001"); err == nil || !strings.Contains(err.Error(), "CREDENTIAL_KEY_EXPIRED") {
		t.Fatalf("expected CREDENTIAL_KEY_EXPIRED on rotated key, got %v", err)
	}
	if err := cipher.ValidateFormatAndKeyID(otherTok); err == nil || !strings.Contains(err.Error(), "CREDENTIAL_KEY_EXPIRED") {
		t.Fatalf("expected ValidateFormatAndKeyID CREDENTIAL_KEY_EXPIRED on rotated key, got %v", err)
	}

	// Tampered ciphertext under same keyID -> 401 CREDENTIAL_KEY_EXPIRED
	tampered := tok[:len(tok)-4] + "AAAA"
	if _, err := cipher.Decrypt(tampered, "hnit", "20240001"); err == nil {
		t.Fatal("expected tampered ciphertext to fail")
	}

	// Malformed / oversized tokens -> 400 BAD_REQUEST
	for _, bad := range []string{
		"plaintext",
		credentialPrefix + strings.Repeat("a", maxCredentialLength+1),
		credentialPrefix + pub.KeyID + ".!!!invalid-base64!!!",
	} {
		if _, err := cipher.Decrypt(bad, "hnit", "20240001"); err == nil || !strings.Contains(err.Error(), "BAD_REQUEST") {
			t.Fatalf("expected BAD_REQUEST in Decrypt for %q, got %v", bad, err)
		}
		if err := cipher.ValidateFormatAndKeyID(bad); err == nil || !strings.Contains(err.Error(), "BAD_REQUEST") {
			t.Fatalf("expected BAD_REQUEST in ValidateFormatAndKeyID for %q, got %v", bad, err)
		}
	}
	if _, err := cipher.Encrypt("hnit", "20240001", ""); err != nil {
		t.Fatalf("Encrypt empty pwd failed: %v", err)
	}
	emptyTok, _ := cipher.Encrypt("hnit", "20240001", "")
	if _, err := cipher.Decrypt(emptyTok, "hnit", "20240001"); err == nil || !strings.Contains(err.Error(), "BAD_REQUEST") {
		t.Fatalf("expected BAD_REQUEST on empty password, got %v", err)
	}
}

func TestCredentialCipherPEMFormats(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, minRSAKeyBits)
	if err != nil {
		t.Fatal(err)
	}

	pkcs8DER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	pkcs8PEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8DER}))
	pkcs1DER := x509.MarshalPKCS1PrivateKey(priv)
	pkcs1PEM := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: pkcs1DER}))
	escapedPEM := strings.ReplaceAll(pkcs8PEM, "\n", `\n`)
	b64PEM := base64.StdEncoding.EncodeToString([]byte(pkcs8PEM))
	b64PKCS8DER := base64.StdEncoding.EncodeToString(pkcs8DER)
	b64PKCS1DER := base64.StdEncoding.EncodeToString(pkcs1DER)

	var keyIDs []string
	for _, raw := range []string{pkcs8PEM, pkcs1PEM, escapedPEM, b64PEM, b64PKCS8DER, b64PKCS1DER} {
		c, err := NewCredentialCipherFromPEM(raw)
		if err != nil {
			t.Fatalf("NewCredentialCipherFromPEM failed: %v", err)
		}
		keyIDs = append(keyIDs, c.KeyID())
	}
	for i := 1; i < len(keyIDs); i++ {
		if keyIDs[i] != keyIDs[0] {
			t.Fatalf("keyID mismatch across PEM formats: %v", keyIDs)
		}
	}

	// Cross-decrypt between PKCS#8 and PKCS#1 parsed instances
	c1, _ := NewCredentialCipherFromPEM(pkcs8PEM)
	c2, _ := NewCredentialCipherFromPEM(pkcs1PEM)
	ct, err := c1.Encrypt("hynu", "202401", "secret")
	if err != nil {
		t.Fatal(err)
	}
	plain, err := c2.Decrypt(ct, "hynu", "202401")
	if err != nil || plain != "secret" {
		t.Fatalf("cross-format decrypt failed: plain=%q err=%v (status=%d)", plain, err, http.StatusOK)
	}

	// Reject < 2048-bit key
	small, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewCredentialCipher(small); err == nil {
		t.Fatal("expected < 2048-bit RSA key to be rejected")
	}
}

func TestNewCredentialCipherFromEnvStrict(t *testing.T) {
	t.Setenv("XYKCB_CREDENTIAL_PRIVATE_KEY", "")
	for _, k := range []string{
		"XYKCB_CREDENTIAL_PRIVATE_KEY_1",
		"XYKCB_CREDENTIAL_PRIVATE_KEY_2",
		"XYKCB_CREDENTIAL_PRIVATE_KEY_3",
		"XYKCB_CREDENTIAL_PRIVATE_KEY_4",
	} {
		t.Setenv(k, "")
	}
	if _, err := NewCredentialCipherFromEnv(); err == nil {
		t.Fatal("expected NewCredentialCipherFromEnv to fail when env var is missing")
	}

	t.Setenv("XYKCB_CREDENTIAL_PRIVATE_KEY", "not-a-pem-key")
	if _, err := NewCredentialCipherFromEnv(); err == nil {
		t.Fatal("expected NewCredentialCipherFromEnv to fail on invalid PEM")
	}

	priv, err := rsa.GenerateKey(rand.Reader, minRSAKeyBits)
	if err != nil {
		t.Fatal(err)
	}
	pkcs8DER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	pemStr := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8DER}))
	derB64 := base64.StdEncoding.EncodeToString(pkcs8DER)

	t.Setenv("XYKCB_CREDENTIAL_PRIVATE_KEY", pemStr)
	cPEM, err := NewCredentialCipherFromEnv()
	if err != nil {
		t.Fatalf("expected raw PEM env to succeed, got: %v", err)
	}

	t.Setenv("XYKCB_CREDENTIAL_PRIVATE_KEY", base64.StdEncoding.EncodeToString([]byte(pemStr)))
	cB64, err := NewCredentialCipherFromEnv()
	if err != nil {
		t.Fatalf("expected base64 PEM env to succeed, got: %v", err)
	}
	if cPEM.KeyID() != cB64.KeyID() {
		t.Fatalf("expected matching keyID across PEM and base64 PEM: %s vs %s", cPEM.KeyID(), cB64.KeyID())
	}

	// Conflict when both single and split env vars are set
	t.Setenv("XYKCB_CREDENTIAL_PRIVATE_KEY_1", derB64[:800])
	if _, err := NewCredentialCipherFromEnv(); err == nil {
		t.Fatal("expected conflict error when both single and _1 are set")
	}

	// Split raw PKCS#8 DER base64 across _1 + _2 (each <= 800 chars, under EdgeOne 1000-char limit)
	t.Setenv("XYKCB_CREDENTIAL_PRIVATE_KEY", "")
	t.Setenv("XYKCB_CREDENTIAL_PRIVATE_KEY_1", derB64[:800])
	t.Setenv("XYKCB_CREDENTIAL_PRIVATE_KEY_2", derB64[800:])
	cSplit, err := NewCredentialCipherFromEnv()
	if err != nil {
		t.Fatalf("expected split PKCS#8 DER base64 env vars to succeed, got: %v", err)
	}
	if cSplit.KeyID() != cPEM.KeyID() {
		t.Fatalf("expected matching keyID across split DER and full PEM: %s vs %s", cSplit.KeyID(), cPEM.KeyID())
	}

	// Gap (_2 set without _1) must fail
	t.Setenv("XYKCB_CREDENTIAL_PRIVATE_KEY_1", "")
	if _, err := NewCredentialCipherFromEnv(); err == nil {
		t.Fatal("expected error when XYKCB_CREDENTIAL_PRIVATE_KEY_1 is missing before _2")
	}
}
