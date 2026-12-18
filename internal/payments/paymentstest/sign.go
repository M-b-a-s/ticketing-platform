// Package paymentstest signs webhook payloads the way Paystack does, for tests.
package paymentstest

import (
	"crypto/hmac"
	"crypto/sha512"
	"encoding/hex"
	"fmt"
	"strings"
)

// Legacy is the value of the deprecated X-Paystack-Signature header: a hex HMAC-SHA512
// of the raw body, keyed with the secret key.
func Legacy(secretKey string, body []byte) string {
	mac := hmac.New(sha512.New, []byte(secretKey))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

// Signer is one signing secret and the id Paystack gives it ("whk_...").
type Signer struct{ KeyID, Secret string }

// Header builds a Paystack-Signature value: t=<unix>,v1=<key id>:<hex HMAC-SHA512 of "t.body">,
// with one v1 entry per signer (two while a secret is being rotated).
func Header(unix int64, body []byte, signers ...Signer) string {
	parts := []string{fmt.Sprintf("t=%d", unix)}
	for _, s := range signers {
		mac := hmac.New(sha512.New, []byte(s.Secret))
		fmt.Fprintf(mac, "%d.", unix)
		mac.Write(body)
		parts = append(parts, fmt.Sprintf("v1=%s:%s", s.KeyID, hex.EncodeToString(mac.Sum(nil))))
	}
	return strings.Join(parts, ",")
}
