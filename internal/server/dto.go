package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
)

type claimRequest struct {
	Address string `json:"address"`
}

type claimResponse struct {
	Message     string `json:"msg"`
	TxHash      string `json:"tx_hash,omitempty"`
	ExplorerURL string `json:"explorer_url,omitempty"`
}

type infoResponse struct {
	Account          string `json:"account"`
	Network          string `json:"network"`
	Payout           string `json:"payout"`
	Symbol           string `json:"symbol"`
	CooldownMinutes  int    `json:"cooldown_minutes"`
	ExplorerURL      string `json:"explorer_url,omitempty"`
	Testnet          bool   `json:"testnet"`
	ENSEnabled       bool   `json:"ens_enabled"`
	TurnstileSiteKey string `json:"turnstile_sitekey,omitempty"`
}

type healthResponse struct {
	Status  string `json:"status"`
	Account string `json:"account,omitempty"`
	Balance string `json:"balance,omitempty"`
	Symbol  string `json:"symbol,omitempty"`
}

type internalClaimRequest struct {
	Address       string `json:"address"`
	DiscordUserID string `json:"discord_user_id"`
}

type internalClaimResponse struct {
	Code              string `json:"code,omitempty"`
	Message           string `json:"msg"`
	Address           string `json:"address,omitempty"`
	TxHash            string `json:"tx_hash,omitempty"`
	ExplorerURL       string `json:"explorer_url,omitempty"`
	Amount            string `json:"amount,omitempty"`
	Symbol            string `json:"symbol,omitempty"`
	RetryAfterSeconds int64  `json:"retry_after_seconds,omitempty"`
}

type internalStatusResponse struct {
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

type malformedRequest struct {
	status  int
	message string
}

func (mr *malformedRequest) Error() string {
	return mr.message
}

const (
	maxBodySize            = 1024
	defaultHTTPPortStr     = "80"
	defaultHTTPSPortStr    = "443"
	minDiscordSnowflakeLen = 17
	maxDiscordSnowflakeLen = 20
	errCrossOriginRejected = "Cross-origin claim requests are not allowed"
)

func validatePublicClaimRequest(r *http.Request) error {
	if sfs := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))); sfs != "" {
		if sfs != "same-origin" && sfs != "none" {
			return &malformedRequest{
				status:  http.StatusForbidden,
				message: errCrossOriginRejected,
			}
		}
	}

	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return &malformedRequest{
				status:  http.StatusForbidden,
				message: errCrossOriginRejected,
			}
		}
		if canonicalOriginHost(u.Scheme, u.Host) != canonicalOriginHost(u.Scheme, r.Host) {
			return &malformedRequest{
				status:  http.StatusForbidden,
				message: errCrossOriginRejected,
			}
		}
	}

	mediaType, _, err := mime.ParseMediaType(strings.TrimSpace(r.Header.Get("Content-Type")))
	if err != nil || !strings.EqualFold(mediaType, "application/json") {
		return &malformedRequest{
			status:  http.StatusUnsupportedMediaType,
			message: "Content-Type header must be application/json",
		}
	}
	return nil
}

func canonicalOriginHost(scheme, hostport string) string {
	trimmed := strings.TrimSpace(hostport)
	host, port, err := net.SplitHostPort(trimmed)
	if err != nil {
		return strings.ToLower(trimmed)
	}
	if (strings.EqualFold(scheme, "http") && port == defaultHTTPPortStr) || (strings.EqualFold(scheme, "https") && port == defaultHTTPSPortStr) {
		return strings.ToLower(host)
	}
	return strings.ToLower(net.JoinHostPort(host, port))
}

func decodeJSONBody(r *http.Request, dst any) error {
	if r.Body == nil {
		return &malformedRequest{status: http.StatusBadRequest, message: "Request body is empty"}
	}
	defer r.Body.Close()

	body, err := io.ReadAll(io.LimitReader(r.Body, maxBodySize+1))
	if err != nil {
		return &malformedRequest{status: http.StatusBadRequest, message: "Unable to read request body"}
	}
	if len(body) > maxBodySize {
		return &malformedRequest{
			status:  http.StatusRequestEntityTooLarge,
			message: fmt.Sprintf("Request body must not be larger than %d bytes", maxBodySize),
		}
	}

	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()

	if err := dec.Decode(dst); err != nil {
		var syntaxError *json.SyntaxError
		var unmarshalTypeError *json.UnmarshalTypeError

		switch {
		case errors.As(err, &syntaxError):
			msg := fmt.Sprintf("Request body contains badly-formed JSON (at position %d)", syntaxError.Offset)
			return &malformedRequest{status: http.StatusBadRequest, message: msg}
		case errors.Is(err, io.ErrUnexpectedEOF):
			return &malformedRequest{status: http.StatusBadRequest, message: "Request body contains badly-formed JSON"}
		case errors.As(err, &unmarshalTypeError):
			msg := fmt.Sprintf("Request body contains an invalid value for the %q field (at position %d)", unmarshalTypeError.Field, unmarshalTypeError.Offset)
			return &malformedRequest{status: http.StatusBadRequest, message: msg}
		case strings.HasPrefix(err.Error(), "json: unknown field "):
			fieldName := strings.TrimPrefix(err.Error(), "json: unknown field ")
			msg := fmt.Sprintf("Request body contains unknown field %s", fieldName)
			return &malformedRequest{status: http.StatusBadRequest, message: msg}
		case errors.Is(err, io.EOF):
			return &malformedRequest{status: http.StatusBadRequest, message: "Request body must not be empty"}
		default:
			return err
		}
	}

	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return &malformedRequest{status: http.StatusBadRequest, message: "Request body must only contain a single JSON object"}
	}

	return nil
}

func renderJSON(w http.ResponseWriter, v any, code int) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	return json.NewEncoder(w).Encode(v)
}

func isValidSnowflake(id string) bool {
	if len(id) < minDiscordSnowflakeLen || len(id) > maxDiscordSnowflakeLen {
		return false
	}

	for i := 0; i < len(id); i++ {
		if id[i] < '0' || id[i] > '9' {
			return false
		}
	}

	return true
}
