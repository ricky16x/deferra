package hmacauth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

var (
	ErrMissingHeaders   = errors.New("hmacauth: missing required authentication headers")
	ErrInvalidSignature = errors.New("hmacauth: signature verification failed")
	ErrTimestampExpired = errors.New("hmacauth: timestamp older than 5 minutes or in future")
	ErrInvalidTimestamp = errors.New("hmacauth: invalid timestamp format")
)

const (
	HeaderMerchantID = "X-Merchant-Id"
	HeaderTimestamp  = "X-Timestamp"
	HeaderNonce      = "X-Nonce"
	HeaderSignature  = "X-Signature"
)

// ComputeBodyHash returns lowercase hex SHA-256 of the request body bytes.
func ComputeBodyHash(body []byte) string {
	h := sha256.Sum256(body)
	return hex.EncodeToString(h[:])
}

// BuildStringToSign constructs the canonical string to sign per Spec Section 6:
// method + "\n" + path + "\n" + timestamp + "\n" + nonce + "\n" + sha256_hex(body)
func BuildStringToSign(method, path, timestamp, nonce string, body []byte) string {
	bodyHex := ComputeBodyHash(body)
	return fmt.Sprintf("%s\n%s\n%s\n%s\n%s", strings.ToUpper(method), path, timestamp, nonce, bodyHex)
}

// Sign computes the hex HMAC-SHA256 signature for a request.
func Sign(secret, method, path, timestamp, nonce string, body []byte) string {
	stringToSign := BuildStringToSign(method, path, timestamp, nonce, body)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(stringToSign))
	return hex.EncodeToString(mac.Sum(nil))
}

// ParseTimestamp attempts to parse the X-Timestamp header value as unix timestamp (seconds or milliseconds) or RFC3339.
func ParseTimestamp(tsStr string) (time.Time, error) {
	tsStr = strings.TrimSpace(tsStr)
	if tsStr == "" {
		return time.Time{}, ErrInvalidTimestamp
	}

	// Try integer unix timestamp
	if n, err := strconv.ParseInt(tsStr, 10, 64); err == nil {
		if n > 1e11 {
			// Milliseconds
			return time.UnixMilli(n).UTC(), nil
		}
		// Seconds
		return time.Unix(n, 0).UTC(), nil
	}

	// Try RFC3339
	if t, err := time.Parse(time.RFC3339, tsStr); err == nil {
		return t.UTC(), nil
	}

	return time.Time{}, ErrInvalidTimestamp
}

// VerifySignature validates that:
// 1. Timestamp is within 5 minutes of now
// 2. Computed HMAC matches provided signature using constant-time comparison
func VerifySignature(secret, method, path, timestampStr, nonce, providedSignature string, body []byte, now time.Time) error {
	if secret == "" || method == "" || path == "" || timestampStr == "" || nonce == "" || providedSignature == "" {
		return ErrMissingHeaders
	}

	ts, err := ParseTimestamp(timestampStr)
	if err != nil {
		return err
	}

	diff := math.Abs(now.Sub(ts).Seconds())
	if diff > 300 { // 5 minutes
		return ErrTimestampExpired
	}

	expectedSig := Sign(secret, method, path, timestampStr, nonce, body)
	if !hmac.Equal([]byte(strings.ToLower(providedSignature)), []byte(strings.ToLower(expectedSig))) {
		return ErrInvalidSignature
	}

	return nil
}
