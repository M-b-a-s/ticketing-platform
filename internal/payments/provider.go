// Package payments starts and settles payments for orders. The payment provider
// (Paystack) is reached only through the Provider interface, so the tests never
// need the network.
package payments

import (
	"context"
	"fmt"
)

type InitializeRequest struct {
	Email       string
	AmountKobo  int64
	Currency    string
	Reference   string
	CallbackURL string // optional; overrides the dashboard's callback URL
}

type InitializeResult struct {
	AuthorizationURL string
	AccessCode       string
	Reference        string
}

type Provider interface {
	Initialize(ctx context.Context, req InitializeRequest) (InitializeResult, error)
}

// ProviderError is a call the provider could not complete or refused.
type ProviderError struct {
	Op        string
	Status    int // HTTP status, 0 if the call never got an answer
	Message   string
	Temporary bool // network trouble, timeouts, 429 and 5xx: worth retrying later
}

func (e *ProviderError) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("payment provider %s: HTTP %d: %s", e.Op, e.Status, e.Message)
	}
	return fmt.Sprintf("payment provider %s: %s", e.Op, e.Message)
}
