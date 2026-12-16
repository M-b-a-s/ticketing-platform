package payments

import (
	"crypto/rand"
	"encoding/base32"
	"strings"
	"time"
)

const (
	MinHoldWhilePaying = 10 * time.Minute // a buyer who starts paying keeps at least this much hold...
	MaxHold            = 20 * time.Minute // ...but an order is never held longer than this after creation
	StaleAttemptAfter  = 60 * time.Second // an attempt with no checkout link after this long is dead

	maxFailureReasonLen = 200
)

// Order statuses (they match the orders_status_valid CHECK constraint).
const (
	orderPending   = "pending"
	orderPaid      = "paid"
	orderFulfilled = "fulfilled"
	orderExpired   = "expired"
)

var referenceEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// NewReference returns a unique payment reference such as "tkt-3f7k2m9q4xw1c8dn5b6h".
// Lowercase letters, digits and a hyphen only, so any provider accepts it.
func NewReference() string {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return "tkt-" + strings.ToLower(referenceEncoding.EncodeToString(b))
}
