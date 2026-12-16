// Package paystack is the HTTP client for Paystack's API. It implements
// payments.Provider; everything provider-specific lives here.
package paystack

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/M-b-a-s/ticketing-platform/internal/payments"
)

const (
	DefaultBaseURL   = "https://api.paystack.co"
	maxResponseBytes = 1 << 20
)

type Client struct {
	baseURL   string
	secretKey string
	http      *http.Client
}

type Option func(*Client)

func WithBaseURL(u string) Option { return func(c *Client) { c.baseURL = strings.TrimRight(u, "/") } }

func WithHTTPClient(h *http.Client) Option { return func(c *Client) { c.http = h } }

func New(secretKey string, opts ...Option) *Client {
	c := &Client{
		baseURL:   DefaultBaseURL,
		secretKey: secretKey,
		http:      &http.Client{Timeout: 15 * time.Second},
	}
	for _, o := range opts {
		o(c)
	}
	return c
}

var _ payments.Provider = (*Client)(nil)

type initializeBody struct {
	Email       string `json:"email"`
	Amount      int64  `json:"amount"` // an integer in the smallest unit: kobo
	Currency    string `json:"currency,omitempty"`
	Reference   string `json:"reference"`
	CallbackURL string `json:"callback_url,omitempty"`
}

type initializeData struct {
	AuthorizationURL string `json:"authorization_url"`
	AccessCode       string `json:"access_code"`
	Reference        string `json:"reference"`
}

func (c *Client) Initialize(ctx context.Context, req payments.InitializeRequest) (payments.InitializeResult, error) {
	var data initializeData
	err := c.do(ctx, "initialize", http.MethodPost, "/transaction/initialize", initializeBody{
		Email: req.Email, Amount: req.AmountKobo, Currency: req.Currency,
		Reference: req.Reference, CallbackURL: req.CallbackURL,
	}, &data)
	if err != nil {
		return payments.InitializeResult{}, err
	}
	return payments.InitializeResult{
		AuthorizationURL: data.AuthorizationURL, AccessCode: data.AccessCode, Reference: data.Reference,
	}, nil
}

// envelope is the shape of every Paystack answer: {"status":bool,"message":"...","data":{...}}.
type envelope struct {
	Status  bool            `json:"status"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

func (c *Client) do(ctx context.Context, op, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return &payments.ProviderError{Op: op, Message: "could not encode the request"}
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return &payments.ProviderError{Op: op, Message: "could not build the request"}
	}
	req.Header.Set("Authorization", "Bearer "+c.secretKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		// net/http errors name the URL but never the headers, so the key cannot leak here.
		return &payments.ProviderError{Op: op, Message: err.Error(), Temporary: true}
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return &payments.ProviderError{Op: op, Status: resp.StatusCode, Message: "could not read the response", Temporary: true}
	}
	var env envelope
	decodeErr := json.Unmarshal(raw, &env)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := env.Message
		if decodeErr != nil || msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		return &payments.ProviderError{
			Op: op, Status: resp.StatusCode, Message: msg,
			Temporary: resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500,
		}
	}
	if decodeErr != nil {
		return &payments.ProviderError{Op: op, Status: resp.StatusCode, Message: "the response was not valid JSON"}
	}
	if !env.Status {
		return &payments.ProviderError{Op: op, Status: resp.StatusCode, Message: env.Message}
	}
	if err := json.Unmarshal(env.Data, out); err != nil {
		return &payments.ProviderError{Op: op, Status: resp.StatusCode, Message: "the response data had an unexpected shape"}
	}
	return nil
}
