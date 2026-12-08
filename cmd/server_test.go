package cmd

import (
	"bytes"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/DMDcoin/diamond-faucet/internal/chain"
)

const (
	cliFlagFaucetAmount = "--faucet.amount"
	cliFlagMaxGasPrice  = "--wallet.maxgasprice"
)

func clearServerTestEnv(t *testing.T) {
	t.Helper()
	keys := []string{
		"FAUCET_CONFIG", "CONFIG_FILE",
		"HTTP_PORT", "PROXY_COUNT", "HTTP_CLAIM_TIMEOUT", "HTTP_SHUTDOWN_TIMEOUT",
		"FAUCET_AMOUNT", "FAUCET_MAX_BALANCE", "FAUCET_MINUTES",
		"FAUCET_DATADIR", "FAUCET_NAME", "FAUCET_SYMBOL",
		"FAUCET_EXPLORER_URL", "FAUCET_EXPLORER", "FAUCET_TESTNET", "FAUCET_ENS",
		"KEYSTORE", "WALLET_KEYJSON", "KEYSTORE_PASSWORD_FILE", "WALLET_KEYPASS",
		envPrivateKey, envWalletPrivKey, envPrivateKeyFile, envWalletPrivKeyFile,
		envWeb3Provider, envWalletProvider, "CHAIN_ID", "WALLET_CHAINID",
		"MAX_GAS_PRICE_GWEI", "WALLET_MAXGASPRICE", "RPC_TIMEOUT", "WALLET_RPCTIMEOUT",
		"TURNSTILE_SITEKEY", envTurnstileSecret, envTurnstileSecretFile, "TURNSTILE_HOSTNAMES",
		envBotAPISecret, envBotSecret, envBotAPISecretFile, envBotSecretFile,
	}
	for _, k := range keys {
		t.Setenv(k, "")
		require.NoError(t, os.Unsetenv(k))
	}
}

func TestServerConfigDoesNotLeakSecretsInUsageOutput(t *testing.T) {
	clearServerTestEnv(t)

	secrets := map[string]string{
		envPrivateKey:      "0xdeadbeef_super_secret_private_key",
		envWeb3Provider:    "https://rpc.example.com/v3/secret_rpc_token",
		envTurnstileSecret: "0x4AAAAAA_secret_turnstile_key",
		envBotAPISecret:    "secret_internal_bearer_token_123",
	}
	for k, val := range secrets {
		t.Setenv(k, val)
	}

	for _, args := range [][]string{{"-h"}, {"--help"}, {"-unknown-typo-flag"}, {"--unknown-typo-flag"}} {
		var out bytes.Buffer
		_, err := loadServerConfig(args, &out)
		require.Error(t, err)

		printed := out.String()
		for envName, secretVal := range secrets {
			require.NotContains(t, printed, secretVal, "usage output for %v leaked %s", args, envName)
		}
	}

	// Valid parse resolves environment variables via Viper when CLI flags are omitted.
	var out bytes.Buffer
	parsed, err := loadServerConfig(nil, &out)
	require.NoError(t, err)
	require.Equal(t, secrets[envPrivateKey], parsed.Wallet.PrivKey)
	require.Equal(t, secrets[envWeb3Provider], parsed.Wallet.Provider)
	require.Equal(t, secrets[envTurnstileSecret], parsed.Turnstile.Secret)
	require.Equal(t, secrets[envBotAPISecret], parsed.Bot.Secret)
	require.Equal(t, "100", parsed.Wallet.MaxGasPriceGwei)
	require.Equal(t, chain.MustParseGwei("100"), parsed.Wallet.MaxGasPriceWei)
	require.Equal(t, chain.MustParseEther("1"), parsed.Faucet.PayoutWei)
	require.Nil(t, parsed.Faucet.MaxBalanceWei)

	// Both legacy single-dash and POSIX double-dash CLI flags override environment variables.
	overridden, err := loadServerConfig([]string{
		"-wallet.privkey", "0xoverride",
		cliFlagMaxGasPrice, "25.5",
		cliFlagFaucetAmount, "0.123456789123456789",
	}, &out)
	require.NoError(t, err)
	require.Equal(t, "0xoverride", overridden.Wallet.PrivKey)
	require.Equal(t, "25.5", overridden.Wallet.MaxGasPriceGwei)
	require.Equal(t, big.NewInt(25_500_000_000), overridden.Wallet.MaxGasPriceWei)
	require.Equal(t, big.NewInt(123_456_789_123_456_789), overridden.Faucet.PayoutWei)
}

func TestServerConfigValidatesDecimalAmounts(t *testing.T) {
	clearServerTestEnv(t)

	badCases := [][]string{
		{cliFlagFaucetAmount, "0"},
		{cliFlagFaucetAmount, "-1"},
		{cliFlagFaucetAmount, "0.0000000000000000001"},
		{"--faucet.maxbalance", "-0.5"},
		{cliFlagMaxGasPrice, "-5"},
		{cliFlagMaxGasPrice, "not-a-number"},
		{"--wallet.rpctimeout", "0s"},
		{"--http.claimtimeout", "-5s"},
		{"--http.shutdowntimeout", "0s"},
	}
	for _, args := range badCases {
		_, err := loadServerConfig(args, nil)
		require.Error(t, err, "expected error for %v", args)
	}

	// Setting maxgasprice to 0 disables the ceiling (MaxGasPriceWei == nil), while custom timeouts parse cleanly.
	disabledCap, err := loadServerConfig([]string{
		cliFlagMaxGasPrice, "0",
		"--wallet.rpctimeout", "20s",
		"--http.claimtimeout", "45s",
		"--http.shutdowntimeout", "15s",
	}, nil)
	require.NoError(t, err)
	require.Nil(t, disabledCap.Wallet.MaxGasPriceWei)
	require.Equal(t, 20*time.Second, disabledCap.Wallet.RPCTimeout)
	require.Equal(t, 45*time.Second, disabledCap.HTTP.ClaimTimeout)
	require.Equal(t, 15*time.Second, disabledCap.HTTP.ShutdownTimeout)
}

func TestServerConfigLoadsDockerSecretFiles(t *testing.T) {
	clearServerTestEnv(t)

	dir := t.TempDir()
	privFile := filepath.Join(dir, "private_key")
	tsFile := filepath.Join(dir, "turnstile_secret")
	botFile := filepath.Join(dir, "bot_api_secret")

	require.NoError(t, os.WriteFile(privFile, []byte("0xfile_private_key\r\n"), 0600))
	require.NoError(t, os.WriteFile(tsFile, []byte("0x4AAA_file_turnstile_secret\n"), 0600))
	require.NoError(t, os.WriteFile(botFile, []byte("file_bot_secret\n"), 0600))

	t.Setenv(envPrivateKey, "0xignored_env_key")
	t.Setenv(envPrivateKeyFile, privFile)
	t.Setenv(envTurnstileSecretFile, tsFile)
	t.Setenv(envBotAPISecretFile, botFile)

	parsed, err := loadServerConfig(nil, nil)
	require.NoError(t, err)
	require.Equal(t, "0xfile_private_key", parsed.Wallet.PrivKey)
	require.Equal(t, "0x4AAA_file_turnstile_secret", parsed.Turnstile.Secret)
	require.Equal(t, "file_bot_secret", parsed.Bot.Secret)

	// Explicit CLI flag still overrides *_FILE env var.
	cliOverride, err := loadServerConfig([]string{"--wallet.privkey", "0xcli_wins"}, nil)
	require.NoError(t, err)
	require.Equal(t, "0xcli_wins", cliOverride.Wallet.PrivKey)

	// Missing *_FILE path fails cleanly instead of silently ignoring.
	t.Setenv(envPrivateKeyFile, filepath.Join(dir, "nonexistent"))
	_, err = loadServerConfig(nil, nil)
	require.Error(t, err)
}

func TestServerConfigLoadsYAMLAndPrecedence(t *testing.T) {
	clearServerTestEnv(t)

	dir := t.TempDir()
	secretFile := filepath.Join(dir, "yaml_privkey")
	require.NoError(t, os.WriteFile(secretFile, []byte("0xyaml_file_key\n"), 0600))

	cfgPath := filepath.Join(dir, "faucet.yaml")
	yamlContent := `
httpport: 9090
proxycount: 2
faucet:
  amount: "0.25"
  maxbalance: 5
  minutes: 720
  name: "Custom DMD Testnet"
  symbol: "tDMD"
  testnet: true
wallet:
  provider: "https://rpc.from.yaml"
  privkey_file: "` + secretFile + `"
  chainid: 27772
  maxgasprice: "50"
turnstile:
  sitekey: "0xsitekey"
  hostnames:
    - "faucet.bit.diamonds"
    - "localhost"
`
	require.NoError(t, os.WriteFile(cfgPath, []byte(yamlContent), 0600))

	// Auto-discovers faucet.yaml in searchPaths; empty env vars (like docker-compose ${CHAIN_ID:-}) fall back to YAML/defaults.
	t.Setenv("CHAIN_ID", "")
	cfg, err := loadServerConfig(nil, nil, dir)
	require.NoError(t, err)
	require.Equal(t, 9090, cfg.HTTPPort)
	require.Equal(t, 2, cfg.ProxyCount)
	require.Equal(t, "0.25", cfg.Faucet.Amount)
	require.Equal(t, chain.MustParseEther("0.25"), cfg.Faucet.PayoutWei)
	require.Equal(t, chain.MustParseEther("5"), cfg.Faucet.MaxBalanceWei)
	require.Equal(t, int64(27772), cfg.Wallet.ChainID)
	require.Equal(t, "https://rpc.from.yaml", cfg.Wallet.Provider)
	require.Equal(t, "0xyaml_file_key", cfg.Wallet.PrivKey)
	require.Equal(t, chain.MustParseGwei("50"), cfg.Wallet.MaxGasPriceWei)
	require.Equal(t, []string{"faucet.bit.diamonds", "localhost"}, cfg.Turnstile.Hostnames)

	// Env overrides YAML, and CLI overrides Env.
	t.Setenv("FAUCET_AMOUNT", "0.75")
	t.Setenv("HTTP_PORT", "9191")
	t.Setenv(envPrivateKey, "0xenv_beats_yaml_file")

	layered, err := loadServerConfig([]string{"-config", cfgPath, "-httpport", "9292"}, nil)
	require.NoError(t, err)
	require.Equal(t, 9292, layered.HTTPPort)
	require.Equal(t, chain.MustParseEther("0.75"), layered.Faucet.PayoutWei)
	require.Equal(t, "0xenv_beats_yaml_file", layered.Wallet.PrivKey)
}
