package payments

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/M-b-a-s/ticketing-platform/internal/payments/paymentstest"
)

const (
	testKey = "sk_test_unit_key"
	secretA = "whsec_aaaaaaaaaaaaaaaa"
	secretB = "whsec_bbbbbbbbbbbbbbbb"
)

var (
	body     = []byte(`{"event":"charge.success","data":{"id":302961,"reference":"tkt-abc"}}`)
	signedAt = time.Unix(1_760_270_400, 0)
)

func verifierAt(now time.Time, secretKey string, secrets ...string) *Verifier {
	v := NewVerifier(secretKey, secrets)
	v.now = func() time.Time { return now }
	return v
}

func legacyHeader(sig string) http.Header {
	h := http.Header{}
	if sig != "" {
		h.Set("X-Paystack-Signature", sig)
	}
	return h
}

func newHeader(value string) http.Header {
	h := http.Header{}
	if value != "" {
		h.Set("Paystack-Signature", value)
	}
	return h
}

func TestTheDeprecatedHeaderIsCheckedAgainstTheSecretKey(t *testing.T) {
	v := verifierAt(signedAt, testKey)
	good := paymentstest.Legacy(testKey, body)

	if scheme, err := v.Verify(body, legacyHeader(good)); err != nil || scheme != SchemeSecretKey {
		t.Fatalf("a genuine signature must verify, got %q %v", scheme, err)
	}

	tampered := append([]byte(nil), body...)
	tampered[len(tampered)-3] = 'X'
	cases := []struct {
		name   string
		body   []byte
		header http.Header
		want   error
	}{
		{"wrong key", body, legacyHeader(paymentstest.Legacy("sk_test_other", body)), ErrSignatureMismatch},
		{"tampered body", tampered, legacyHeader(good), ErrSignatureMismatch},
		{"upper-case hex", body, legacyHeader(strings.ToUpper(good)), ErrMalformedSignature},
		{"truncated", body, legacyHeader(good[:100]), ErrMalformedSignature},
		{"not hex", body, legacyHeader(strings.Repeat("z", 128)), ErrMalformedSignature},
		{"absent", body, http.Header{}, ErrNoSignature},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := v.Verify(c.body, c.header); !errors.Is(err, c.want) {
				t.Fatalf("want %v, got %v", c.want, err)
			}
		})
	}
}

func TestAServerWithNoKeyFailsClosed(t *testing.T) {
	v := verifierAt(signedAt, "")

	if _, err := v.Verify(body, legacyHeader(paymentstest.Legacy("", body))); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("a signature made with an empty key must never be accepted, got %v", err)
	}
}

func TestTheSigningSecretScheme(t *testing.T) {
	signer := paymentstest.Signer{KeyID: "whk_1", Secret: secretA}
	header := paymentstest.Header(signedAt.Unix(), body, signer)

	t.Run("a genuine webhook verifies", func(t *testing.T) {
		if scheme, err := verifierAt(signedAt, testKey, secretA).Verify(body, newHeader(header)); err != nil || scheme != SchemeSigningSecret {
			t.Fatalf("got %q %v", scheme, err)
		}
	})

	t.Run("the timestamp window is 300 seconds either way", func(t *testing.T) {
		cases := []struct {
			offset time.Duration
			want   error
		}{
			{0, nil}, {299 * time.Second, nil}, {300 * time.Second, nil},
			{301 * time.Second, ErrStaleTimestamp},
			{-299 * time.Second, nil}, {-301 * time.Second, ErrStaleTimestamp}, // a timestamp from the future
		}
		for _, c := range cases {
			_, err := verifierAt(signedAt.Add(c.offset), testKey, secretA).Verify(body, newHeader(header))
			if !errors.Is(err, c.want) && !(c.want == nil && err == nil) {
				t.Errorf("offset %v: want %v, got %v", c.offset, c.want, err)
			}
		}
	})

	tampered := append([]byte(nil), body...)
	tampered[len(tampered)-3] = 'X'
	otherSecret := paymentstest.Header(signedAt.Unix(), body, paymentstest.Signer{KeyID: "whk_9", Secret: secretB})
	bodyOnlyKeyedWithTheSecret := "t=" + "1760270400" + ",v1=whk_1:" + paymentstest.Legacy(secretA, body) // proves the timestamp is bound in

	cases := []struct {
		name   string
		body   []byte
		header string
		want   error
	}{
		{"signed with another secret", body, otherSecret, ErrSignatureMismatch},
		{"tampered body", tampered, header, ErrSignatureMismatch},
		{"body-only signature with a timestamp added", body, bodyOnlyKeyedWithTheSecret, ErrSignatureMismatch},
		{"no timestamp", body, "v1=whk_1:" + strings.Repeat("a", 128), ErrMalformedSignature},
		{"a non-numeric timestamp", body, "t=abc,v1=whk_1:" + strings.Repeat("a", 128), ErrMalformedSignature},
		{"two timestamps", body, header + ",t=1760270401", ErrMalformedSignature},
		{"no signature", body, "t=1760270400", ErrMalformedSignature},
		{"a signature with no key id", body, "t=1760270400,v1=" + strings.Repeat("a", 128), ErrMalformedSignature},
		{"a signature that is not hex", body, "t=1760270400,v1=whk_1:short", ErrSignatureMismatch},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := verifierAt(signedAt, testKey, secretA).Verify(c.body, newHeader(c.header)); !errors.Is(err, c.want) {
				t.Fatalf("want %v, got %v", c.want, err)
			}
		})
	}

	t.Run("unknown fields are ignored", func(t *testing.T) {
		withExtras := header + ",v0=ignored,extra=1"
		if _, err := verifierAt(signedAt, testKey, secretA).Verify(body, newHeader(withExtras)); err != nil {
			t.Fatalf("Paystack may add fields, got %v", err)
		}
	})
}

func TestRotatingTheSigningSecret(t *testing.T) {
	both := paymentstest.Header(signedAt.Unix(), body,
		paymentstest.Signer{KeyID: "whk_old", Secret: secretB}, // the secret we have already retired
		paymentstest.Signer{KeyID: "whk_new", Secret: secretA})
	onlyOld := paymentstest.Header(signedAt.Unix(), body, paymentstest.Signer{KeyID: "whk_old", Secret: secretB})

	if _, err := verifierAt(signedAt, testKey, secretA).Verify(body, newHeader(both)); err != nil {
		t.Fatalf("either of two v1 entries may match, got %v", err)
	}
	if _, err := verifierAt(signedAt, testKey, secretA, secretB).Verify(body, newHeader(onlyOld)); err != nil {
		t.Fatalf("while two secrets are configured, either may sign, got %v", err)
	}
	if _, err := verifierAt(signedAt, testKey, secretA).Verify(body, newHeader(onlyOld)); !errors.Is(err, ErrSignatureMismatch) {
		t.Fatalf("a secret we no longer hold must not verify, got %v", err)
	}
}

func TestOnceASigningSecretIsConfiguredTheDeprecatedHeaderIsNotAccepted(t *testing.T) {
	v := verifierAt(signedAt, testKey, secretA)
	genuineButLegacy := legacyHeader(paymentstest.Legacy(testKey, body))

	if _, err := v.Verify(body, genuineButLegacy); !errors.Is(err, ErrNoSignature) {
		t.Fatalf("a downgrade to the weaker scheme must be refused, got %v", err)
	}

	// and a bad new header is not rescued by a good legacy one
	h := genuineButLegacy
	h.Set("Paystack-Signature", paymentstest.Header(signedAt.Unix(), []byte("something else"), paymentstest.Signer{KeyID: "k", Secret: secretA}))
	if _, err := v.Verify(body, h); !errors.Is(err, ErrSignatureMismatch) {
		t.Fatalf("want a mismatch with no fallback, got %v", err)
	}
}
