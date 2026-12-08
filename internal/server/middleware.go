package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"
)

const (
	defaultTurnstileVerifyURL       = "https://challenges.cloudflare.com/turnstile/v0/siteverify"
	expectedTurnstileAction         = "claim"
	maxTurnstileTokenLen            = 2048
	maxTurnstileResponseBytes       = 4096
	turnstileVerifyTimeout          = 10 * time.Second
	turnstileDialTimeout            = 3 * time.Second
	turnstileTCPKeepAlive           = 30 * time.Second
	turnstileDualStackFallbackDelay = 150 * time.Millisecond
	turnstileMaxIdleConns           = 8
	turnstileMaxIdleConnsPerHost    = 4
	turnstileIdleConnTimeout        = 30 * time.Second
	turnstileTLSHandshakeTimeout    = 3 * time.Second
	turnstileExpectContinueTimeout  = 1 * time.Second
)

type turnstileVerifier struct {
	siteKey          string
	secret           string
	expectedAction   string
	allowedHostnames map[string]struct{}
	allowedList      []string
	verifyURL        string
	httpClient       *http.Client
}

type turnstileVerifyResponse struct {
	Success    bool     `json:"success"`
	Hostname   string   `json:"hostname,omitempty"`
	Action     string   `json:"action,omitempty"`
	ErrorCodes []string `json:"error-codes,omitempty"`
}

func parseTurnstileHostnames(raw string) (map[string]struct{}, error) {
	allowed := make(map[string]struct{})

	for part := range strings.SplitSeq(raw, ",") {
		host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(part), "."))
		if host == "" {
			continue
		}

		if strings.Contains(host, "://") || strings.ContainsAny(host, "/*:") {
			return nil, fmt.Errorf("invalid turnstile hostname %q: must be a bare hostname without scheme, port, path, or wildcard", part)
		}
		allowed[host] = struct{}{}
	}

	return allowed, nil
}

func newTurnstileVerifier(siteKey, secret string, allowedHostnames map[string]struct{}) *turnstileVerifier {
	hostsCopy := make(map[string]struct{}, len(allowedHostnames))
	list := make([]string, 0, len(allowedHostnames))

	for h := range allowedHostnames {
		hostsCopy[h] = struct{}{}
		list = append(list, h)
	}

	sort.Strings(list)

	return &turnstileVerifier{
		siteKey:          strings.TrimSpace(siteKey),
		secret:           strings.TrimSpace(secret),
		expectedAction:   expectedTurnstileAction,
		allowedHostnames: hostsCopy,
		allowedList:      list,
		verifyURL:        defaultTurnstileVerifyURL,
		httpClient:       newTurnstileHTTPClient(),
	}
}

func newTurnstileHTTPClient() *http.Client {
	dialer := &net.Dialer{
		Timeout:       turnstileDialTimeout,
		KeepAlive:     turnstileTCPKeepAlive,
		FallbackDelay: turnstileDualStackFallbackDelay,
	}

	return &http.Client{
		Timeout: turnstileVerifyTimeout,
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           dialer.DialContext,
			MaxIdleConns:          turnstileMaxIdleConns,
			MaxIdleConnsPerHost:   turnstileMaxIdleConnsPerHost,
			IdleConnTimeout:       turnstileIdleConnTimeout,
			TLSHandshakeTimeout:   turnstileTLSHandshakeTimeout,
			ResponseHeaderTimeout: turnstileVerifyTimeout,
			ExpectContinueTimeout: turnstileExpectContinueTimeout,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (v *turnstileVerifier) Verify(ctx context.Context, token string) bool {
	trimmed := strings.TrimSpace(token)
	if trimmed == "" || len(trimmed) > maxTurnstileTokenLen {
		log.WithField("tokenLen", len(trimmed)).Warn("Turnstile verification rejected: missing or invalid token length")
		return false
	}

	if len(v.allowedHostnames) == 0 {
		log.Warn("Turnstile verification rejected: empty TURNSTILE_HOSTNAMES allowlist")

		return false
	}

	form := url.Values{
		"secret":   {v.secret},
		"response": {trimmed},
	}

	reqCtx, cancel := context.WithTimeout(ctx, turnstileVerifyTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, v.verifyURL, strings.NewReader(form.Encode()))
	if err != nil {
		log.WithError(err).Error("Failed to construct Turnstile siteverify request")
		return false
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := v.httpClient.Do(req)
	if err != nil {
		log.WithError(err).Warn("Turnstile siteverify HTTP call failed")
		return false
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		log.WithField("statusCode", resp.StatusCode).Warn("Turnstile siteverify returned unexpected HTTP status")
		return false
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxTurnstileResponseBytes))
	if err != nil {
		log.WithError(err).Warn("Failed to read Turnstile siteverify response body")
		return false
	}

	var parsed turnstileVerifyResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		log.WithError(err).Warn("Failed to decode Turnstile siteverify JSON response")
		return false
	}

	if !parsed.Success {
		log.WithFields(log.Fields{
			"errorCodes": parsed.ErrorCodes,
			"hostname":   parsed.Hostname,
		}).Warn("Turnstile siteverify rejected token")
		return false
	}

	if parsed.Action != v.expectedAction {
		log.WithFields(log.Fields{
			"gotAction":      parsed.Action,
			"expectedAction": v.expectedAction,
			"hostname":       parsed.Hostname,
		}).Warn("Turnstile verification rejected: action mismatch")
		return false
	}

	hostname := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(parsed.Hostname), "."))
	if _, ok := v.allowedHostnames[hostname]; !ok {
		log.WithFields(log.Fields{
			"gotHostname":      hostname,
			"allowedHostnames": v.allowedList,
		}).Warn("Turnstile verification rejected: hostname not in TURNSTILE_HOSTNAMES")

		return false
	}

	return true
}

func requireBearerAuth(expectedSecret string, next http.HandlerFunc) http.HandlerFunc {
	expectedHash := sha256.Sum256([]byte(expectedSecret))

	return func(w http.ResponseWriter, r *http.Request) {
		authHeader := strings.TrimSpace(r.Header.Get("Authorization"))
		const prefix = "Bearer "
		if len(authHeader) <= len(prefix) || !strings.EqualFold(authHeader[:len(prefix)], prefix) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			_ = renderJSON(w, internalClaimResponse{
				Code:    "unauthorized",
				Message: "missing or invalid bearer token",
			}, http.StatusUnauthorized)

			return
		}

		provided := strings.TrimSpace(authHeader[len(prefix):])
		providedHash := sha256.Sum256([]byte(provided))
		if subtle.ConstantTimeCompare(providedHash[:], expectedHash[:]) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			_ = renderJSON(w, internalClaimResponse{
				Code:    "unauthorized",
				Message: "missing or invalid bearer token",
			}, http.StatusUnauthorized)

			return
		}

		next(w, r)
	}
}
