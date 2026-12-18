package payments

import (
	"crypto/hmac"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	headerSigningSecret = "Paystack-Signature"   // t=<unix>,v1=<key id>:<hex>
	headerSecretKey     = "X-Paystack-Signature" // deprecated: hex HMAC-SHA512 of the raw body
	signatureTolerance  = 300 * time.Second
)

type Scheme string

const (
	SchemeSigningSecret Scheme = "paystack-signature"
	SchemeSecretKey     Scheme = "x-paystack-signature"
)

var (
	ErrNoSignature        = errors.New("no signature header")
	ErrMalformedSignature = errors.New("malformed signature header")
	ErrStaleTimestamp     = errors.New("timestamp outside the tolerance window")
	ErrSignatureMismatch  = errors.New("signature does not match")
	ErrNotConfigured      = errors.New("no secret configured to verify with")
)

var (
	sha512Hex = regexp.MustCompile(`^[0-9a-f]{128}$`)
	digits    = regexp.MustCompile(`^[0-9]+$`)
)

type Verifier struct {
	secretKey      string
	signingSecrets []string
	now            func() time.Time
}

func NewVerifier(secretKey string, signingSecrets []string) *Verifier {
	return &Verifier{secretKey: secretKey, signingSecrets: signingSecrets, now: time.Now}
}

// Verify checks the RAW request body against the signature headers.
//
// Once any signing secret is configured, the new Paystack-Signature header is required
// and the deprecated one is ignored, so a forged request cannot pick the weaker scheme.
// With no signing secret configured, the deprecated header is checked against the secret key.
func (v *Verifier) Verify(body []byte, h http.Header) (Scheme, error) {
	if len(v.signingSecrets) > 0 {
		header := h.Get(headerSigningSecret)
		if header == "" {
			return "", ErrNoSignature
		}
		if err := v.verifySigningSecret(body, header); err != nil {
			return "", err
		}
		return SchemeSigningSecret, nil
	}

	header := h.Get(headerSecretKey)
	if header == "" {
		return "", ErrNoSignature
	}
	if err := v.verifySecretKey(body, header); err != nil {
		return "", err
	}
	return SchemeSecretKey, nil
}

func (v *Verifier) verifySecretKey(body []byte, header string) error {
	if v.secretKey == "" {
		return ErrNotConfigured // fail closed: never verify against an empty key
	}
	got, ok := decodeSHA512(strings.TrimSpace(header))
	if !ok {
		return ErrMalformedSignature
	}
	mac := hmac.New(sha512.New, []byte(v.secretKey))
	mac.Write(body)
	if !hmac.Equal(mac.Sum(nil), got) {
		return ErrSignatureMismatch
	}
	return nil
}

func (v *Verifier) verifySigningSecret(body []byte, header string) error {
	var timestamp string
	var signatures []string

	for _, part := range strings.Split(header, ",") {
		key, value, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		switch key {
		case "t":
			if timestamp != "" || !digits.MatchString(value) {
				return ErrMalformedSignature
			}
			timestamp = value
		case "v1":
			if _, sig, ok := strings.Cut(value, ":"); ok { // "<key id>:<signature>"
				signatures = append(signatures, sig)
			}
		} // unknown fields are ignored: Paystack may add more
	}
	if timestamp == "" || len(signatures) == 0 {
		return ErrMalformedSignature
	}

	signedAt, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return ErrMalformedSignature
	}
	skew := v.now().Unix() - signedAt
	if skew < 0 {
		skew = -skew
	}
	if time.Duration(skew)*time.Second > signatureTolerance {
		return ErrStaleTimestamp // stops an old webhook from being replayed
	}

	for _, secret := range v.signingSecrets {
		mac := hmac.New(sha512.New, []byte(secret)) // the whole secret, "whsec_" included
		mac.Write([]byte(timestamp))                // exactly as written in the header
		mac.Write([]byte("."))
		mac.Write(body)
		expected := mac.Sum(nil)

		for _, sig := range signatures { // one per secret while Paystack rotates
			if got, ok := decodeSHA512(sig); ok && hmac.Equal(expected, got) {
				return nil
			}
		}
	}
	return ErrSignatureMismatch
}

// decodeSHA512 accepts only the exact format Paystack sends: 128 lower-case hex characters.
func decodeSHA512(s string) ([]byte, bool) {
	if !sha512Hex.MatchString(s) {
		return nil, false
	}
	b, err := hex.DecodeString(s)
	return b, err == nil
}
