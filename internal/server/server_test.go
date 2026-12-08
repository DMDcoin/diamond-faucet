package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/DMDcoin/diamond-faucet/internal/chain"
)

const (
	addressA      = "0xd8dA6BF26964aF9D7eEd9e03E53415D37aA96045"
	addressB      = "0x0000000000000000000000000000000000000002"
	senderAddr    = "0x1111111111111111111111111111111111111111"
	ipA           = "192.0.2.1"
	ipB           = "192.0.2.2"
	discordID1    = "123456789012345678"
	discordID2    = "987654321098765432"
	testSymbolDMD = "DMD"
	testCFSecret  = "cf-secret-key"
)

type MockTxBuilder struct {
	mock.Mock
}

func (m *MockTxBuilder) Sender() common.Address {
	args := m.Called()
	return args.Get(0).(common.Address)
}

func (m *MockTxBuilder) Transfer(ctx context.Context, to string, value *big.Int) (common.Hash, error) {
	args := m.Called(ctx, to, value)
	return args.Get(0).(common.Hash), args.Error(1)
}

func (m *MockTxBuilder) BalanceAt(ctx context.Context, address common.Address) (*big.Int, error) {
	args := m.Called(ctx, address)
	return args.Get(0).(*big.Int), args.Error(1)
}

func (m *MockTxBuilder) SenderBalance(ctx context.Context) (*big.Int, error) {
	args := m.Called(ctx)
	return args.Get(0).(*big.Int), args.Error(1)
}

func newDefaultMockBuilder() *MockTxBuilder {
	m := new(MockTxBuilder)
	m.On("Sender").Return(common.HexToAddress(senderAddr)).Maybe()
	return m
}

func setupTestServer(t *testing.T, builder chain.TxBuilder, cfg *Config) *Server {
	t.Helper()
	srv, err := NewServer(builder, cfg)
	require.NoError(t, err)
	t.Cleanup(func() {
		if err := srv.Shutdown(context.Background()); err != nil {
			t.Errorf("shut down test server: %v", err)
		}
	})
	return srv
}

func postClaim(t *testing.T, srv *Server, address, ip string, status int) claimResponse {
	t.Helper()
	body := fmt.Sprintf(`{"address":%q}`, address)
	req := httptest.NewRequest(http.MethodPost, "/api/claim", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = net.JoinHostPort(ip, "1234")
	resp := httptest.NewRecorder()
	srv.server.Handler.ServeHTTP(resp, req)
	require.Equal(t, status, resp.Code, "claim %s from %s: %s", address, ip, resp.Body.String())

	var out claimResponse
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &out))
	return out
}

func TestHandleClaimAndInfo(t *testing.T) {
	mockBuilder := newDefaultMockBuilder()
	expectedAmount := chain.MustParseEther("0.001")
	txHash := common.HexToHash("0xdeadbeef")
	mockBuilder.On("Transfer", mock.Anything, addressA, expectedAmount).Return(txHash, nil).Once()

	srv := setupTestServer(t, mockBuilder, &Config{
		Network:     "DMD Diamond V4 Network",
		Symbol:      "tDMD",
		Payout:      chain.MustParseEther("0.001"),
		ExplorerURL: "https://explorer.bit.diamonds",
		Testnet:     true,
		ENSEnabled:  false,
	})

	claimResp := postClaim(t, srv, addressA, ipA, http.StatusOK)
	require.Equal(t, txHash.Hex(), claimResp.TxHash)
	require.Equal(t, "https://explorer.bit.diamonds/tx/"+txHash.Hex(), claimResp.ExplorerURL)

	// Method check happens before reading body.
	getReq := httptest.NewRequest(http.MethodGet, "/api/claim", nil)
	getRR := httptest.NewRecorder()
	srv.server.Handler.ServeHTTP(getRR, getReq)
	require.Equal(t, http.StatusMethodNotAllowed, getRR.Code)

	// Info check includes testnet, explorer_url, ens_enabled.
	infoReq := httptest.NewRequest(http.MethodGet, "/api/info", nil)
	infoRR := httptest.NewRecorder()
	srv.server.Handler.ServeHTTP(infoRR, infoReq)
	require.Equal(t, http.StatusOK, infoRR.Code)

	var info infoResponse
	require.NoError(t, json.Unmarshal(infoRR.Body.Bytes(), &info))
	require.True(t, info.Testnet)
	require.False(t, info.ENSEnabled)
	require.Equal(t, "https://explorer.bit.diamonds", info.ExplorerURL)
	require.Equal(t, "0.001", info.Payout)

	mockBuilder.AssertExpectations(t)
}

func TestSanitizesInternalTransferErrors(t *testing.T) {
	mockBuilder := newDefaultMockBuilder()
	mockBuilder.On("Transfer", mock.Anything, addressA, mock.Anything).
		Return(common.Hash{}, errors.New("Post https://rpc.internal.local/secret-api-key: dial tcp timeout")).Once()

	srv := setupTestServer(t, mockBuilder, &Config{Payout: chain.MustParseEther("1")})
	resp := postClaim(t, srv, addressA, ipA, http.StatusInternalServerError)
	require.NotContains(t, resp.Message, "secret-api-key")
	require.Equal(t, "Transaction failed, please try again later", resp.Message)
}

func TestClaimCooldownSurvivesRestartAndSharesWithInternalBotAPI(t *testing.T) {
	dataDir := t.TempDir()
	cfg := &Config{
		Interval:  1440,
		DataDir:   dataDir,
		Payout:    chain.MustParseEther("1"),
		Symbol:    testSymbolDMD,
		BotSecret: "super-secret-token",
	}
	now := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)

	builder := newDefaultMockBuilder()
	builder.On("Transfer", mock.Anything, addressA, mock.Anything).Return(common.Hash{1}, nil).Twice()
	builder.On("Transfer", mock.Anything, addressB, mock.Anything).Return(common.Hash{2}, nil).Once()

	first := setupTestServer(t, builder, cfg)
	first.Faucet().Store().SetClock(func() time.Time { return now })
	postClaim(t, first, addressA, ipA, http.StatusOK)
	require.NoError(t, first.Shutdown(context.Background()))

	// Restart 23h later on same SQLite directory.
	now = now.Add(23 * time.Hour)
	second := setupTestServer(t, builder, cfg)
	second.Faucet().Store().SetClock(func() time.Time { return now })

	// Web claim for addressA from a new IP is still blocked with 1h left.
	webBlocked := postClaim(t, second, strings.ToLower(addressA), ipB, http.StatusTooManyRequests)
	require.Contains(t, webBlocked.Message, "1h0m0s")

	// Discord bot claim for addressA is ALSO blocked because address cooldown is shared!
	botBody := fmt.Sprintf(`{"address":%q,"discord_user_id":%q}`, addressA, discordID1)
	botReq := httptest.NewRequest(http.MethodPost, "/api/internal/claim", strings.NewReader(botBody))
	botReq.Header.Set("Authorization", "Bearer super-secret-token")
	botRR := httptest.NewRecorder()
	second.server.Handler.ServeHTTP(botRR, botReq)
	require.Equal(t, http.StatusTooManyRequests, botRR.Code)

	var botErr internalClaimResponse
	require.NoError(t, json.Unmarshal(botRR.Body.Bytes(), &botErr))
	require.Equal(t, "cooldown", botErr.Code)
	require.Equal(t, int64(3600), botErr.RetryAfterSeconds)

	// Discord bot claim for addressB succeeds even though ipA is on cooldown!
	botBodyB := fmt.Sprintf(`{"address":%q,"discord_user_id":%q}`, addressB, discordID2)
	botReqB := httptest.NewRequest(http.MethodPost, "/api/internal/claim", strings.NewReader(botBodyB))
	botReqB.Header.Set("Authorization", "Bearer super-secret-token")
	botRRB := httptest.NewRecorder()
	second.server.Handler.ServeHTTP(botRRB, botReqB)
	require.Equal(t, http.StatusOK, botRRB.Code)

	// Advance 1 more hour -> addressA cooldown expires.
	now = now.Add(time.Hour)
	postClaim(t, second, addressA, ipA, http.StatusOK)
	builder.AssertExpectations(t)
}

func TestInternalAPIAuthenticationAndHealthz(t *testing.T) {
	builder := newDefaultMockBuilder()
	builder.On("SenderBalance", mock.Anything).Return(chain.MustParseEther("42.5"), nil)

	srv := setupTestServer(t, builder, &Config{
		Network:   "DMD",
		Symbol:    testSymbolDMD,
		Payout:    chain.MustParseEther("0.001"),
		BotSecret: "correct-secret",
	})

	// Missing bearer token -> 401
	unauth := httptest.NewRequest(http.MethodGet, "/api/internal/status", nil)
	unauthRR := httptest.NewRecorder()
	srv.server.Handler.ServeHTTP(unauthRR, unauth)
	require.Equal(t, http.StatusUnauthorized, unauthRR.Code)

	// Wrong bearer token -> 401
	wrong := httptest.NewRequest(http.MethodGet, "/api/internal/status", nil)
	wrong.Header.Set("Authorization", "Bearer wrong")
	wrongRR := httptest.NewRecorder()
	srv.server.Handler.ServeHTTP(wrongRR, wrong)
	require.Equal(t, http.StatusUnauthorized, wrongRR.Code)

	// Valid bearer token -> 200 with live balance
	valid := httptest.NewRequest(http.MethodGet, "/api/internal/status", nil)
	valid.Header.Set("Authorization", "Bearer correct-secret")
	validRR := httptest.NewRecorder()
	srv.server.Handler.ServeHTTP(validRR, valid)
	require.Equal(t, http.StatusOK, validRR.Code)

	var st internalStatusResponse
	require.NoError(t, json.Unmarshal(validRR.Body.Bytes(), &st))
	require.Equal(t, "42.5", st.Balance)

	// Public /healthz (local readiness) -> 200 without hitting RPC
	healthReq := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	healthRR := httptest.NewRecorder()
	srv.server.Handler.ServeHTTP(healthRR, healthReq)
	require.Equal(t, http.StatusOK, healthRR.Code)

	// Deep /healthz?rpc=1 -> 200 and verifies RPC live
	deepHealthReq := httptest.NewRequest(http.MethodGet, "/healthz?rpc=1", nil)
	deepHealthRR := httptest.NewRecorder()
	srv.server.Handler.ServeHTTP(deepHealthRR, deepHealthReq)
	require.Equal(t, http.StatusOK, deepHealthRR.Code)
}

func TestMismatchedTurnstileConfigFailsStartup(t *testing.T) {
	_, err := NewServer(newDefaultMockBuilder(), &Config{
		Payout:           chain.MustParseEther("1"),
		TurnstileSiteKey: "site-key-only",
	})
	require.Error(t, err)

	// Missing TURNSTILE_HOSTNAMES when Turnstile is enabled -> startup error.
	_, err = NewServer(newDefaultMockBuilder(), &Config{
		Payout:           chain.MustParseEther("1"),
		TurnstileSiteKey: "0x4AAAAAAGkk0_nD6VGJyAlu",
		TurnstileSecret:  testCFSecret,
	})
	require.Error(t, err)

	// Invalid hostname with scheme or wildcard -> startup error.
	_, err = NewServer(newDefaultMockBuilder(), &Config{
		Payout:             chain.MustParseEther("1"),
		TurnstileSiteKey:   "0x4AAAAAAGkk0_nD6VGJyAlu",
		TurnstileSecret:    testCFSecret,
		TurnstileHostnames: "https://faucet.domain.dev",
	})
	require.Error(t, err)
}

func TestTurnstileVerificationFlow(t *testing.T) {
	const testSiteKey = "0x4AAAAAAGkk0_nD6VGJyAlu"
	const allowedHost = "faucet.domain.dev"

	verifyCalls := 0
	redeemed := make(map[string]bool)
	cfServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		verifyCalls++
		require.Equal(t, http.MethodPost, r.Method)
		require.Equal(t, "application/x-www-form-urlencoded", r.Header.Get("Content-Type"))
		require.NoError(t, r.ParseForm())
		require.Equal(t, "cf-secret-key", r.FormValue("secret"))
		respToken := r.FormValue("response")

		w.Header().Set("Content-Type", "application/json")
		switch respToken {
		case "valid-turnstile-token":
			if redeemed[respToken] {
				_ = json.NewEncoder(w).Encode(turnstileVerifyResponse{
					Success:    false,
					ErrorCodes: []string{"timeout-or-duplicate"},
				})
				return
			}
			redeemed[respToken] = true
			_ = json.NewEncoder(w).Encode(turnstileVerifyResponse{
				Success:  true,
				Action:   "claim",
				Hostname: allowedHost,
			})
		case "wrong-action-token":
			_ = json.NewEncoder(w).Encode(turnstileVerifyResponse{
				Success:  true,
				Action:   "login",
				Hostname: allowedHost,
			})
		case "wrong-hostname-token":
			_ = json.NewEncoder(w).Encode(turnstileVerifyResponse{
				Success:  true,
				Action:   "claim",
				Hostname: "other.domain.dev",
			})
		default:
			_ = json.NewEncoder(w).Encode(turnstileVerifyResponse{
				Success:    false,
				ErrorCodes: []string{"invalid-input-response"},
			})
		}
	}))
	defer cfServer.Close()

	builder := newDefaultMockBuilder()
	txHash := common.HexToHash("0x777777")
	builder.On("BalanceAt", mock.Anything, common.HexToAddress(addressA)).Return(big.NewInt(0), nil).Times(4)
	builder.On("BalanceAt", mock.Anything, common.HexToAddress(addressB)).Return(big.NewInt(0), nil).Once()
	builder.On("Transfer", mock.Anything, addressA, mock.Anything).Return(txHash, nil).Once()

	srv := setupTestServer(t, builder, &Config{
		Payout:             chain.MustParseEther("0.001"),
		MaxBalance:         chain.MustParseEther("1"),
		Interval:           1440,
		DataDir:            t.TempDir(),
		TurnstileSiteKey:   testSiteKey,
		TurnstileSecret:    testCFSecret,
		TurnstileHostnames: allowedHost,
	})
	srv.turnstile.verifyURL = cfServer.URL

	// 1. /api/info exposes turnstile_sitekey.
	infoReq := httptest.NewRequest(http.MethodGet, "/api/info", nil)
	infoRR := httptest.NewRecorder()
	srv.server.Handler.ServeHTTP(infoRR, infoReq)
	require.Equal(t, http.StatusOK, infoRR.Code)
	var info infoResponse
	require.NoError(t, json.Unmarshal(infoRR.Body.Bytes(), &info))
	require.Equal(t, testSiteKey, info.TurnstileSiteKey)

	// 2. Invalid address fails precheck BEFORE calling Cloudflare siteverify (preserves single-use token).
	badAddrReq := httptest.NewRequest(http.MethodPost, "/api/claim", strings.NewReader(`{"address":"not-an-address"}`))
	badAddrReq.Header.Set("Content-Type", "application/json")
	badAddrReq.Header.Set("cf-turnstile-response", "valid-turnstile-token")
	badAddrReq.RemoteAddr = net.JoinHostPort(ipA, "1234")
	badAddrRR := httptest.NewRecorder()
	srv.server.Handler.ServeHTTP(badAddrRR, badAddrReq)
	require.Equal(t, http.StatusBadRequest, badAddrRR.Code)
	require.Equal(t, 0, verifyCalls)

	// 3. Invalid Turnstile token -> 400.
	badTokenReq := httptest.NewRequest(http.MethodPost, "/api/claim", strings.NewReader(fmt.Sprintf(`{"address":%q}`, addressA)))
	badTokenReq.Header.Set("Content-Type", "application/json")
	badTokenReq.Header.Set("cf-turnstile-response", "bad-token")
	badTokenReq.RemoteAddr = net.JoinHostPort(ipA, "1234")
	badTokenRR := httptest.NewRecorder()
	srv.server.Handler.ServeHTTP(badTokenRR, badTokenReq)
	require.Equal(t, http.StatusBadRequest, badTokenRR.Code)

	// 4. Mismatched action -> 400.
	wrongActionReq := httptest.NewRequest(http.MethodPost, "/api/claim", strings.NewReader(fmt.Sprintf(`{"address":%q}`, addressA)))
	wrongActionReq.Header.Set("Content-Type", "application/json")
	wrongActionReq.Header.Set("cf-turnstile-response", "wrong-action-token")
	wrongActionReq.RemoteAddr = net.JoinHostPort(ipA, "1234")
	wrongActionRR := httptest.NewRecorder()
	srv.server.Handler.ServeHTTP(wrongActionRR, wrongActionReq)
	require.Equal(t, http.StatusBadRequest, wrongActionRR.Code)

	// 5. Mismatched hostname -> 400.
	wrongHostReq := httptest.NewRequest(http.MethodPost, "/api/claim", strings.NewReader(fmt.Sprintf(`{"address":%q}`, addressA)))
	wrongHostReq.Header.Set("Content-Type", "application/json")
	wrongHostReq.Header.Set("cf-turnstile-response", "wrong-hostname-token")
	wrongHostReq.RemoteAddr = net.JoinHostPort(ipA, "1234")
	wrongHostRR := httptest.NewRecorder()
	srv.server.Handler.ServeHTTP(wrongHostRR, wrongHostReq)
	require.Equal(t, http.StatusBadRequest, wrongHostRR.Code)

	// 6. Valid Turnstile token with matching action & hostname -> 200 OK (and skips duplicate BalanceAt inside Claim).
	goodReq := httptest.NewRequest(http.MethodPost, "/api/claim", strings.NewReader(fmt.Sprintf(`{"address":%q}`, addressA)))
	goodReq.Header.Set("Content-Type", "application/json")
	goodReq.Header.Set("cf-turnstile-response", "valid-turnstile-token")
	goodReq.RemoteAddr = net.JoinHostPort(ipA, "1234")
	goodRR := httptest.NewRecorder()
	srv.server.Handler.ServeHTTP(goodRR, goodReq)
	require.Equal(t, http.StatusOK, goodRR.Code)

	// 7. Replaying the redeemed single-use token from a fresh IP & wallet -> 400 rejected.
	replayReq := httptest.NewRequest(http.MethodPost, "/api/claim", strings.NewReader(fmt.Sprintf(`{"address":%q}`, addressB)))
	replayReq.Header.Set("Content-Type", "application/json")
	replayReq.Header.Set("cf-turnstile-response", "valid-turnstile-token")
	replayReq.RemoteAddr = net.JoinHostPort(ipB, "1234")
	replayRR := httptest.NewRecorder()
	srv.server.Handler.ServeHTTP(replayRR, replayReq)
	require.Equal(t, http.StatusBadRequest, replayRR.Code)
	require.Equal(t, 5, verifyCalls)

	builder.AssertExpectations(t)
}

func TestPublicClaimCSRFAndMediaTypeProtection(t *testing.T) {
	builder := newDefaultMockBuilder()
	txHash := common.HexToHash("0x123456")
	builder.On("Transfer", mock.Anything, addressA, mock.Anything).Return(txHash, nil).Once()

	srv := setupTestServer(t, builder, &Config{
		Payout:   chain.MustParseEther("0.001"),
		Interval: 1440,
		DataDir:  t.TempDir(),
	})

	body := fmt.Sprintf(`{"address":%q}`, addressA)

	// 1. Browser-safelisted text/plain POST (CSRF simple request) -> 415 without touching Transfer or reserving IP.
	csrfTextReq := httptest.NewRequest(http.MethodPost, "/api/claim", strings.NewReader(body))
	csrfTextReq.Header.Set("Content-Type", "text/plain;charset=UTF-8")
	csrfTextReq.RemoteAddr = net.JoinHostPort(ipA, "1234")
	csrfTextRR := httptest.NewRecorder()
	srv.server.Handler.ServeHTTP(csrfTextRR, csrfTextReq)
	require.Equal(t, http.StatusUnsupportedMediaType, csrfTextRR.Code)

	// 2. Missing Content-Type -> 415.
	noCTReq := httptest.NewRequest(http.MethodPost, "/api/claim", strings.NewReader(body))
	noCTReq.RemoteAddr = net.JoinHostPort(ipA, "1234")
	noCTRR := httptest.NewRecorder()
	srv.server.Handler.ServeHTTP(noCTRR, noCTReq)
	require.Equal(t, http.StatusUnsupportedMediaType, noCTRR.Code)

	// 3. Cross-origin Origin header -> 403.
	badOriginReq := httptest.NewRequest(http.MethodPost, "http://faucet.bit.diamonds/api/claim", strings.NewReader(body))
	badOriginReq.Header.Set("Content-Type", "application/json")
	badOriginReq.Header.Set("Origin", "https://evil.example")
	badOriginReq.RemoteAddr = net.JoinHostPort(ipA, "1234")
	badOriginRR := httptest.NewRecorder()
	srv.server.Handler.ServeHTTP(badOriginRR, badOriginReq)
	require.Equal(t, http.StatusForbidden, badOriginRR.Code)

	// 4. Sec-Fetch-Site: cross-site -> 403.
	sfsReq := httptest.NewRequest(http.MethodPost, "http://faucet.bit.diamonds/api/claim", strings.NewReader(body))
	sfsReq.Header.Set("Content-Type", "application/json")
	sfsReq.Header.Set("Sec-Fetch-Site", "cross-site")
	sfsReq.RemoteAddr = net.JoinHostPort(ipA, "1234")
	sfsRR := httptest.NewRecorder()
	srv.server.Handler.ServeHTTP(sfsRR, sfsReq)
	require.Equal(t, http.StatusForbidden, sfsRR.Code)

	// 5. Legitimate same-origin browser JSON POST -> 200 OK (and proves IP was not burned by rejected attempts).
	goodReq := httptest.NewRequest(http.MethodPost, "http://faucet.bit.diamonds/api/claim", strings.NewReader(body))
	goodReq.Header.Set("Content-Type", "application/json; charset=utf-8")
	goodReq.Header.Set("Origin", "https://faucet.bit.diamonds")
	goodReq.Header.Set("Sec-Fetch-Site", "same-origin")
	goodReq.RemoteAddr = net.JoinHostPort(ipA, "1234")
	goodRR := httptest.NewRecorder()
	srv.server.Handler.ServeHTTP(goodRR, goodReq)
	require.Equal(t, http.StatusOK, goodRR.Code)

	builder.AssertExpectations(t)
}

func TestMultiHeaderXFFAndCooldownTxHashRecovery(t *testing.T) {
	builder := newDefaultMockBuilder()
	txHash := common.HexToHash("0xcafebabe")
	builder.On("Transfer", mock.Anything, addressA, mock.Anything).Return(txHash, nil).Once()

	srv := setupTestServer(t, builder, &Config{
		Payout:      chain.MustParseEther("0.001"),
		Interval:    1440,
		ProxyCount:  1,
		DataDir:     t.TempDir(),
		ExplorerURL: "https://explorer.bit.diamonds",
	})

	const proxyPeer = "10.0.0.2:8080"

	// Client sends spoofed X-Forwarded-For header line 1; trusted reverse proxy appends real ipA as line 2.
	req1 := httptest.NewRequest(http.MethodPost, "/api/claim", strings.NewReader(fmt.Sprintf(`{"address":%q}`, addressA)))
	req1.Header.Set("Content-Type", "application/json")
	req1.Header.Add("X-Forwarded-For", "198.51.100.10")
	req1.Header.Add("X-Forwarded-For", ipA)
	req1.RemoteAddr = proxyPeer
	rr1 := httptest.NewRecorder()
	srv.server.Handler.ServeHTTP(rr1, req1)
	require.Equal(t, http.StatusOK, rr1.Code)

	// Rotating the spoofed first X-Forwarded-For header for a fresh wallet addressB still hits ipA's cooldown!
	req2 := httptest.NewRequest(http.MethodPost, "/api/claim", strings.NewReader(fmt.Sprintf(`{"address":%q}`, addressB)))
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Add("X-Forwarded-For", "203.0.113.99")
	req2.Header.Add("X-Forwarded-For", ipA)
	req2.RemoteAddr = proxyPeer
	rr2 := httptest.NewRecorder()
	srv.server.Handler.ServeHTTP(rr2, req2)
	require.Equal(t, http.StatusTooManyRequests, rr2.Code)

	// Original claimant (ipA + addressA) retrying after a dropped response recovers tx_hash in the 429 body.
	req3 := httptest.NewRequest(http.MethodPost, "/api/claim", strings.NewReader(fmt.Sprintf(`{"address":%q}`, addressA)))
	req3.Header.Set("Content-Type", "application/json")
	req3.Header.Add("X-Forwarded-For", ipA)
	req3.RemoteAddr = proxyPeer
	rr3 := httptest.NewRecorder()
	srv.server.Handler.ServeHTTP(rr3, req3)
	require.Equal(t, http.StatusTooManyRequests, rr3.Code)

	var retryResp claimResponse
	require.NoError(t, json.Unmarshal(rr3.Body.Bytes(), &retryResp))
	require.Equal(t, txHash.Hex(), retryResp.TxHash)
	require.Equal(t, "https://explorer.bit.diamonds/tx/"+txHash.Hex(), retryResp.ExplorerURL)

	builder.AssertExpectations(t)
}
