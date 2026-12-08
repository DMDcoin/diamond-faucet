package discord

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParsePrefixCommand(t *testing.T) {
	act, arg := ParsePrefixCommand("!faucet 0xd8dA6BF26964aF9D7eEd9e03E53415D37aA96045", "!faucet")
	require.Equal(t, PrefixClaim, act)
	require.Equal(t, "0xd8dA6BF26964aF9D7eEd9e03E53415D37aA96045", arg)

	act, _ = ParsePrefixCommand("!FAUCET info", "!faucet")
	require.Equal(t, PrefixInfo, act)

	act, _ = ParsePrefixCommand("!faucet", "!faucet")
	require.Equal(t, PrefixHelp, act)

	// Must not match prefix substrings without whitespace boundary.
	act, _ = ParsePrefixCommand("!faucetbot 0x123", "!faucet")
	require.Equal(t, PrefixNone, act)

	// Disabled prefix returns PrefixNone.
	act, _ = ParsePrefixCommand("!faucet 0x123", "")
	require.Equal(t, PrefixNone, act)
}

func TestAccessPolicyChannelAndRoleRestrictions(t *testing.T) {
	const reqRoleA = "roleA"
	policy := NewAccessPolicy([]string{"111, 222"}, []string{reqRoleA, "roleB"})

	// Direct message denied when server restrictions exist.
	ok, reason := policy.CheckAccess("", "111", []string{reqRoleA})
	require.False(t, ok)
	require.Contains(t, reason, "Discord server")

	// Wrong channel denied with channel mentions.
	ok, reason = policy.CheckAccess("guild1", "999", []string{reqRoleA})
	require.False(t, ok)
	require.Contains(t, reason, "<#111>")

	// Missing required role denied with role mentions.
	ok, reason = policy.CheckAccess("guild1", "222", []string{"otherRole"})
	require.False(t, ok)
	require.Contains(t, reason, "<@&roleA>")

	// Matching channel + at least one required role allowed.
	ok, _ = policy.CheckAccess("guild1", "222", []string{"otherRole", "roleB"})
	require.True(t, ok)
}

func TestFaucetClientClaimAndStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(ClaimResponse{Code: "unauthorized", Message: "unauthorized"})
			return
		}
		switch r.URL.Path {
		case "/api/internal/claim":
			var body map[string]string
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			if body["discord_user_id"] == "cooldown-user" {
				w.WriteHeader(http.StatusTooManyRequests)
				_ = json.NewEncoder(w).Encode(ClaimResponse{
					Code:              "cooldown",
					Message:           "rate limited",
					RetryAfterSeconds: 1800,
				})
				return
			}
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(ClaimResponse{
				Address:     body["address"],
				TxHash:      "0xabc",
				ExplorerURL: "https://explorer.example/tx/0xabc",
				Amount:      "0.001",
				Symbol:      "DMD",
			})
		case "/api/internal/status":
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(StatusResponse{
				Network:         "DMD Testnet",
				Symbol:          "tDMD",
				Payout:          "0.001",
				CooldownMinutes: 1440,
				Testnet:         true,
				Balance:         "50",
			})
		}
	}))
	defer srv.Close()

	client := NewFaucetClient(srv.URL, "test-secret")

	res, err := client.Claim(context.Background(), "123456789012345678", "0xd8dA6BF26964aF9D7eEd9e03E53415D37aA96045")
	require.NoError(t, err)
	require.Equal(t, "0xabc", res.TxHash)

	_, err = client.Claim(context.Background(), "cooldown-user", "0xd8dA6BF26964aF9D7eEd9e03E53415D37aA96045")
	require.Error(t, err)
	require.Contains(t, formatBackendError(err), "30m0s")

	st, err := client.Status(context.Background())
	require.NoError(t, err)
	require.True(t, st.Testnet)
	require.Equal(t, "50", st.Balance)
}
