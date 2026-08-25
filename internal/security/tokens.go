package security

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"math/big"
)

// GenerateToken returns a cryptographically random agent token. 32 bytes of
// entropy, URL-safe so it survives being pasted into an env file.
func GenerateToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// GeneratePairingCode returns a random numeric pairing code of the given
// length. It is generated on the server, not by the agent, so its randomness
// does not depend on the machine being paired.
func GeneratePairingCode(digits int) (string, error) {
	if digits <= 0 {
		digits = 6
	}
	code := make([]byte, digits)
	for i := range code {
		n, err := rand.Int(rand.Reader, big.NewInt(10))
		if err != nil {
			return "", fmt.Errorf("generate pairing code: %w", err)
		}
		code[i] = byte('0' + n.Int64())
	}
	return string(code), nil
}

// HashToken derives the value stored in the database. Tokens are never stored
// in plaintext: the pepper comes from ENCRYPTION_KEY, so a leaked database
// alone does not yield working agent credentials.
func HashToken(pepper, token string) string {
	mac := hmac.New(sha256.New, []byte(pepper))
	mac.Write([]byte(token))
	return hex.EncodeToString(mac.Sum(nil))
}

// TokenMatches compares a presented token against a stored hash in constant
// time.
func TokenMatches(pepper, token, storedHash string) bool {
	computed := HashToken(pepper, token)
	return subtle.ConstantTimeCompare([]byte(computed), []byte(storedHash)) == 1
}

// CodeMatches compares pairing codes in constant time.
func CodeMatches(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}
