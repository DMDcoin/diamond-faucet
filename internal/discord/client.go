package discord

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	// DefaultBackendTimeout bounds HTTP requests from the Discord bot to the faucet backend.
	DefaultBackendTimeout   = 25 * time.Second
	maxBackendResponseBytes = 8192
)

type BackendError struct {
	StatusCode        int
	Code              string
	Message           string
	RetryAfterSeconds int64
}

func (e *BackendError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("faucet backend returned HTTP %d", e.StatusCode)
}

type ClaimResponse struct {
	Code              string `json:"code,omitempty"`
	Message           string `json:"msg"`
	Address           string `json:"address,omitempty"`
	TxHash            string `json:"tx_hash,omitempty"`
	ExplorerURL       string `json:"explorer_url,omitempty"`
	Amount            string `json:"amount,omitempty"`
	Symbol            string `json:"symbol,omitempty"`
	RetryAfterSeconds int64  `json:"retry_after_seconds,omitempty"`
}

type StatusResponse struct {
	Account         string `json:"account"`
	Network         string `json:"network"`
	Symbol          string `json:"symbol"`
	Payout          string `json:"payout"`
	CooldownMinutes int    `json:"cooldown_minutes"`
	ExplorerURL     string `json:"explorer_url,omitempty"`
	Testnet         bool   `json:"testnet"`
	Balance         string `json:"balance"`
	BalanceWei      string `json:"balance_wei"`
	TotalClaims     int64  `json:"total_claims"`
}

type FaucetClient struct {
	baseURL    string
	secret     string
	httpClient *http.Client
}

func NewFaucetClient(baseURL, secret string) *FaucetClient {
	return NewFaucetClientWithTimeout(baseURL, secret, DefaultBackendTimeout)
}

func NewFaucetClientWithTimeout(baseURL, secret string, timeout time.Duration) *FaucetClient {
	if timeout <= 0 {
		timeout = DefaultBackendTimeout
	}
	return &FaucetClient{
		baseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		secret:  strings.TrimSpace(secret),
		httpClient: &http.Client{
			Timeout: timeout,
		},
	}
}

func (c *FaucetClient) Claim(ctx context.Context, discordUserID, address string) (*ClaimResponse, error) {
	payload, err := json.Marshal(map[string]string{
		"address":         strings.TrimSpace(address),
		"discord_user_id": strings.TrimSpace(discordUserID),
	})
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/api/internal/claim", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.secret)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("contact faucet backend: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBackendResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("read faucet response: %w", err)
	}

	var parsed ClaimResponse
	_ = json.Unmarshal(body, &parsed)

	if resp.StatusCode != http.StatusOK {
		return nil, &BackendError{
			StatusCode:        resp.StatusCode,
			Code:              parsed.Code,
			Message:           parsed.Message,
			RetryAfterSeconds: parsed.RetryAfterSeconds,
		}
	}
	return &parsed, nil
}

func (c *FaucetClient) Status(ctx context.Context) (*StatusResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/api/internal/status", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.secret)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("contact faucet backend: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBackendResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("read status response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		var errPayload ClaimResponse
		_ = json.Unmarshal(body, &errPayload)
		return nil, &BackendError{
			StatusCode: resp.StatusCode,
			Code:       errPayload.Code,
			Message:    errPayload.Message,
		}
	}

	var out StatusResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("decode status response: %w", err)
	}
	return &out, nil
}
