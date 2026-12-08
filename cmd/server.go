// Package cmd wires configuration and lifecycle management for the eth-faucet server.
package cmd

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
	log "github.com/sirupsen/logrus"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"

	"github.com/DMDcoin/diamond-faucet/internal/chain"
	"github.com/DMDcoin/diamond-faucet/internal/config"
	"github.com/DMDcoin/diamond-faucet/internal/server"
)

const (
	appVersion = "v1.3.0"

	defaultHTTPPort        = 8080
	defaultProxyCount      = 0
	defaultFaucetAmount    = "1"
	defaultMaxBalance      = "0"
	defaultCooldownMinutes = 1440
	defaultDataDir         = "faucet-data"
	defaultNetworkName     = "DMD Diamond V4 Network"
	defaultTokenSymbol     = "DMD"
	defaultKeyPassFile     = "password.txt"
	defaultShutdownTimeout = 10 * time.Second
	defaultSystemConfigDir = "/etc/diamond-faucet"

	flagConfig              = "config"
	flagVersion             = "version"
	flagWalletPrivKey       = "wallet.privkey"
	flagWalletPrivKeyFile   = "wallet.privkey.file"
	flagTurnstileSecret     = "turnstile.secret"
	flagTurnstileSecretFile = "turnstile.secret.file"
	flagBotSecret           = "bot.secret"
	flagBotSecretFile       = "bot.secret.file"

	keyWalletPrivKey       = "wallet.privkey"
	keyWalletPrivKeyFile   = "wallet.privkey_file"
	keyTurnstileSecret     = "turnstile.secret"
	keyTurnstileSecretFile = "turnstile.secret_file"
	keyBotSecret           = "bot.secret"
	keyBotSecretFile       = "bot.secret_file"

	envPrivateKey          = "PRIVATE_KEY"
	envWalletPrivKey       = "WALLET_PRIVKEY"
	envPrivateKeyFile      = "PRIVATE_KEY_FILE"
	envWalletPrivKeyFile   = "WALLET_PRIVKEY_FILE"
	envWeb3Provider        = "WEB3_PROVIDER"
	envWalletProvider      = "WALLET_PROVIDER"
	envTurnstileSecret     = "TURNSTILE_SECRET"
	envTurnstileSecretFile = "TURNSTILE_SECRET_FILE"
	envBotAPISecret        = "BOT_API_SECRET"
	envBotSecret           = "BOT_SECRET"
	envBotAPISecretFile    = "BOT_API_SECRET_FILE"
	envBotSecretFile       = "BOT_SECRET_FILE"
)

type serverConfig struct {
	ConfigFile string          `mapstructure:"config"`
	Version    bool            `mapstructure:"version"`
	HTTPPort   int             `mapstructure:"httpport"`
	ProxyCount int             `mapstructure:"proxycount"`
	HTTP       httpSection     `mapstructure:"http"`
	Faucet     faucetSection   `mapstructure:"faucet"`
	Wallet     walletSection   `mapstructure:"wallet"`
	Turnstile  turnstileConfig `mapstructure:"turnstile"`
	Bot        botAuthSection  `mapstructure:"bot"`
}

type httpSection struct {
	ClaimTimeout    time.Duration `mapstructure:"claimtimeout"`
	ShutdownTimeout time.Duration `mapstructure:"shutdowntimeout"`
}

type faucetSection struct {
	Amount        string   `mapstructure:"amount"`
	MaxBalance    string   `mapstructure:"maxbalance"`
	Minutes       int      `mapstructure:"minutes"`
	DataDir       string   `mapstructure:"datadir"`
	Name          string   `mapstructure:"name"`
	Symbol        string   `mapstructure:"symbol"`
	Explorer      string   `mapstructure:"explorer"`
	Testnet       bool     `mapstructure:"testnet"`
	ENS           bool     `mapstructure:"ens"`
	PayoutWei     *big.Int `mapstructure:"-"`
	MaxBalanceWei *big.Int `mapstructure:"-"`
}

type walletSection struct {
	KeyJSON         string        `mapstructure:"keyjson"`
	KeyPass         string        `mapstructure:"keypass"`
	PrivKey         string        `mapstructure:"privkey"`
	PrivKeyFile     string        `mapstructure:"privkey_file"`
	Provider        string        `mapstructure:"provider"`
	ChainID         int64         `mapstructure:"chainid"`
	MaxGasPriceGwei string        `mapstructure:"maxgasprice"`
	RPCTimeout      time.Duration `mapstructure:"rpctimeout"`
	MaxGasPriceWei  *big.Int      `mapstructure:"-"`
}

type turnstileConfig struct {
	SiteKey    string   `mapstructure:"sitekey"`
	Secret     string   `mapstructure:"secret"`
	SecretFile string   `mapstructure:"secret_file"`
	Hostnames  []string `mapstructure:"hostnames"`
}

type botAuthSection struct {
	Secret     string `mapstructure:"secret"`
	SecretFile string `mapstructure:"secret_file"`
}

func loadServerConfig(args []string, errOut io.Writer, searchPaths ...string) (*serverConfig, error) {
	v := viper.New()
	pfs := config.NewFlagSet("eth-faucet", errOut)

	pfs.String(flagConfig, "", "Path to configuration file (YAML, TOML, or JSON; or set FAUCET_CONFIG / CONFIG_FILE)")
	pfs.Int("httpport", defaultHTTPPort, "Listener port to serve HTTP connection (or set HTTP_PORT)")
	pfs.Int("proxycount", defaultProxyCount, "Count of reverse proxies in front of the server (or set PROXY_COUNT)")
	pfs.Duration("http.claimtimeout", server.DefaultClaimRequestTimeout, "End-to-end timeout for public /api/claim requests (or set HTTP_CLAIM_TIMEOUT)")
	pfs.Duration("http.shutdowntimeout", defaultShutdownTimeout, "Graceful HTTP server shutdown timeout (or set HTTP_SHUTDOWN_TIMEOUT)")
	pfs.Bool(flagVersion, false, "Print version number")

	pfs.String("faucet.amount", defaultFaucetAmount, "Number of tokens to transfer per user request (or set FAUCET_AMOUNT)")
	pfs.String("faucet.maxbalance", defaultMaxBalance, "Maximum recipient wallet balance allowed to claim, 0 disables check (or set FAUCET_MAX_BALANCE)")
	pfs.Int("faucet.minutes", defaultCooldownMinutes, "Number of minutes to wait between funding rounds (or set FAUCET_MINUTES)")
	pfs.String("faucet.datadir", defaultDataDir, "Directory for persistent SQLite cooldown and claim database (or set FAUCET_DATADIR)")
	pfs.String("faucet.name", defaultNetworkName, "Network name to display on the frontend (or set FAUCET_NAME)")
	pfs.String("faucet.symbol", defaultTokenSymbol, "Token symbol to display on the frontend (or set FAUCET_SYMBOL)")
	pfs.String("faucet.explorer", "", "Block explorer base URL for transaction links (or set FAUCET_EXPLORER_URL)")
	pfs.Bool("faucet.testnet", false, "Display testnet faucet badge on the frontend (or set FAUCET_TESTNET)")
	pfs.Bool("faucet.ens", false, "Enable .eth ENS name resolution in the frontend (or set FAUCET_ENS)")

	// All credential and RPC flags keep static non-secret defaults in pflag so
	// usage (-h / --help) and flag errors never print secrets from the environment.
	pfs.String("wallet.keyjson", "", "Keystore file or directory to fund user requests with (or set KEYSTORE)")
	pfs.String("wallet.keypass", defaultKeyPassFile, "Passphrase text file to decrypt keystore (or set KEYSTORE_PASSWORD_FILE)")
	pfs.String(flagWalletPrivKey, "", "Private key hex to fund user requests with (or set PRIVATE_KEY)")
	pfs.String(flagWalletPrivKeyFile, "", "File containing private key hex, e.g. /run/secrets/private_key (or set PRIVATE_KEY_FILE)")
	pfs.String("wallet.provider", "", "Endpoint for JSON-RPC connection (or set WEB3_PROVIDER)")
	pfs.Int64("wallet.chainid", 0, "Explicit chain ID override, 0 queries eth_chainId from RPC (or set CHAIN_ID)")
	pfs.String("wallet.maxgasprice", chain.DefaultMaxGasPriceGwei, "Maximum gas price / EIP-1559 fee cap in Gwei, 0 disables ceiling (or set MAX_GAS_PRICE_GWEI)")
	pfs.Duration("wallet.rpctimeout", chain.DefaultRPCTimeout, "Per-attempt JSON-RPC request timeout (or set RPC_TIMEOUT)")

	pfs.String("turnstile.sitekey", "", "Cloudflare Turnstile sitekey (or set TURNSTILE_SITEKEY)")
	pfs.String(flagTurnstileSecret, "", "Cloudflare Turnstile secret key (or set TURNSTILE_SECRET)")
	pfs.String(flagTurnstileSecretFile, "", "File containing Cloudflare Turnstile secret key (or set TURNSTILE_SECRET_FILE)")
	pfs.String("turnstile.hostnames", "", "Comma-separated approved frontend hostnames for Turnstile siteverify (or set TURNSTILE_HOSTNAMES)")

	pfs.String(flagBotSecret, "", "Shared bearer secret enabling /api/internal/* endpoints for Discord bot (or set BOT_API_SECRET)")
	pfs.String(flagBotSecretFile, "", "File containing shared bearer secret for Discord bot (or set BOT_API_SECRET_FILE)")

	if err := config.ParseFlags(pfs, args); err != nil {
		return nil, err
	}

	if verFlag := pfs.Lookup(flagVersion); verFlag != nil && verFlag.Changed && verFlag.Value.String() == "true" {
		return &serverConfig{Version: true}, nil
	}

	if err := bindServerOptions(v, pfs); err != nil {
		return nil, err
	}

	if err := config.LoadConfigFile(v, v.GetString(flagConfig), "faucet", searchPaths...); err != nil {
		return nil, err
	}

	cfg := &serverConfig{}
	if err := v.Unmarshal(cfg); err != nil {
		return nil, fmt.Errorf("decode server configuration: %w", err)
	}

	if err := parseServerAmounts(cfg); err != nil {
		return nil, err
	}
	if err := validateServerTimeouts(cfg); err != nil {
		return nil, err
	}

	var err error
	cfg.Wallet.PrivKey, err = config.ResolveSecret(v, pfs, config.SecretSpec{
		ValueKey:      keyWalletPrivKey,
		FileKey:       keyWalletPrivKeyFile,
		ValueFlagName: flagWalletPrivKey,
		FileFlagName:  flagWalletPrivKeyFile,
		ValueEnvVars:  []string{envPrivateKey, envWalletPrivKey},
		FileEnvVars:   []string{envPrivateKeyFile, envWalletPrivKeyFile},
		FileLabel:     envPrivateKeyFile,
	})
	if err != nil {
		return nil, err
	}

	cfg.Turnstile.Secret, err = config.ResolveSecret(v, pfs, config.SecretSpec{
		ValueKey:      keyTurnstileSecret,
		FileKey:       keyTurnstileSecretFile,
		ValueFlagName: flagTurnstileSecret,
		FileFlagName:  flagTurnstileSecretFile,
		ValueEnvVars:  []string{envTurnstileSecret},
		FileEnvVars:   []string{envTurnstileSecretFile},
		FileLabel:     envTurnstileSecretFile,
	})
	if err != nil {
		return nil, err
	}

	cfg.Bot.Secret, err = config.ResolveSecret(v, pfs, config.SecretSpec{
		ValueKey:      keyBotSecret,
		FileKey:       keyBotSecretFile,
		ValueFlagName: flagBotSecret,
		FileFlagName:  flagBotSecretFile,
		ValueEnvVars:  []string{envBotAPISecret, envBotSecret},
		FileEnvVars:   []string{envBotAPISecretFile, envBotSecretFile},
		FileLabel:     envBotAPISecretFile,
	})
	if err != nil {
		return nil, err
	}

	return cfg, nil
}

func bindServerOptions(v *viper.Viper, pfs *pflag.FlagSet) error {
	bindings := []struct {
		key      string
		flagName string
		defVal   any
		envs     []string
	}{
		{flagConfig, flagConfig, "", []string{"FAUCET_CONFIG", "CONFIG_FILE"}},
		{flagVersion, flagVersion, false, nil},
		{"httpport", "httpport", defaultHTTPPort, []string{"HTTP_PORT"}},
		{"proxycount", "proxycount", defaultProxyCount, []string{"PROXY_COUNT"}},
		{"http.claimtimeout", "http.claimtimeout", server.DefaultClaimRequestTimeout, []string{"HTTP_CLAIM_TIMEOUT"}},
		{"http.shutdowntimeout", "http.shutdowntimeout", defaultShutdownTimeout, []string{"HTTP_SHUTDOWN_TIMEOUT"}},

		{"faucet.amount", "faucet.amount", defaultFaucetAmount, []string{"FAUCET_AMOUNT"}},
		{"faucet.maxbalance", "faucet.maxbalance", defaultMaxBalance, []string{"FAUCET_MAX_BALANCE"}},
		{"faucet.minutes", "faucet.minutes", defaultCooldownMinutes, []string{"FAUCET_MINUTES"}},
		{"faucet.datadir", "faucet.datadir", defaultDataDir, []string{"FAUCET_DATADIR"}},
		{"faucet.name", "faucet.name", defaultNetworkName, []string{"FAUCET_NAME"}},
		{"faucet.symbol", "faucet.symbol", defaultTokenSymbol, []string{"FAUCET_SYMBOL"}},
		{"faucet.explorer", "faucet.explorer", "", []string{"FAUCET_EXPLORER_URL", "FAUCET_EXPLORER"}},
		{"faucet.testnet", "faucet.testnet", false, []string{"FAUCET_TESTNET"}},
		{"faucet.ens", "faucet.ens", false, []string{"FAUCET_ENS"}},

		{"wallet.keyjson", "wallet.keyjson", "", []string{"KEYSTORE", "WALLET_KEYJSON"}},
		{"wallet.keypass", "wallet.keypass", defaultKeyPassFile, []string{"KEYSTORE_PASSWORD_FILE", "WALLET_KEYPASS"}},
		{keyWalletPrivKey, flagWalletPrivKey, "", []string{envPrivateKey, envWalletPrivKey}},
		{keyWalletPrivKeyFile, flagWalletPrivKeyFile, "", []string{envPrivateKeyFile, envWalletPrivKeyFile}},
		{"wallet.provider", "wallet.provider", "", []string{envWeb3Provider, envWalletProvider}},
		{"wallet.chainid", "wallet.chainid", int64(0), []string{"CHAIN_ID", "WALLET_CHAINID"}},
		{"wallet.maxgasprice", "wallet.maxgasprice", chain.DefaultMaxGasPriceGwei, []string{"MAX_GAS_PRICE_GWEI", "WALLET_MAXGASPRICE"}},
		{"wallet.rpctimeout", "wallet.rpctimeout", chain.DefaultRPCTimeout, []string{"RPC_TIMEOUT", "WALLET_RPCTIMEOUT"}},

		{"turnstile.sitekey", "turnstile.sitekey", "", []string{"TURNSTILE_SITEKEY"}},
		{keyTurnstileSecret, flagTurnstileSecret, "", []string{envTurnstileSecret}},
		{keyTurnstileSecretFile, flagTurnstileSecretFile, "", []string{envTurnstileSecretFile}},
		{"turnstile.hostnames", "turnstile.hostnames", []string(nil), []string{"TURNSTILE_HOSTNAMES"}},

		{keyBotSecret, flagBotSecret, "", []string{envBotAPISecret, envBotSecret}},
		{keyBotSecretFile, flagBotSecretFile, "", []string{envBotAPISecretFile, envBotSecretFile}},
	}

	for _, b := range bindings {
		if err := config.BindOption(v, pfs, b.key, b.flagName, b.defVal, b.envs...); err != nil {
			return err
		}
	}
	return nil
}

// Execute loads server configuration and runs the HTTP faucet service until interrupted.
func Execute() {
	cfg, err := loadServerConfig(os.Args[1:], os.Stderr, ".", defaultSystemConfigDir)
	if err != nil {
		if errors.Is(err, pflag.ErrHelp) {
			os.Exit(0)
		}
		log.WithError(err).Fatal("Failed to load server configuration")
	}
	if cfg.Version {
		fmt.Println(appVersion)
		os.Exit(0)
	}

	if strings.TrimSpace(cfg.Wallet.Provider) == "" {
		log.Fatal("missing RPC provider: set --wallet.provider, WEB3_PROVIDER, or wallet.provider in config file")
	}

	privateKey, err := getPrivateKeyFromFlags(cfg.Wallet.PrivKey, cfg.Wallet.KeyJSON, cfg.Wallet.KeyPass)
	if err != nil {
		log.WithError(err).Fatal("Failed to load funding wallet key")
	}

	var chainID *big.Int
	if cfg.Wallet.ChainID > 0 {
		chainID = big.NewInt(cfg.Wallet.ChainID)
	}

	txBuilder, err := chain.NewTxBuilder(
		cfg.Wallet.Provider,
		privateKey,
		chainID,
		chain.WithMaxGasPrice(cfg.Wallet.MaxGasPriceWei),
		chain.WithRPCTimeout(cfg.Wallet.RPCTimeout),
	)
	if err != nil {
		log.WithError(err).Fatal("Cannot initialize blockchain transaction builder")
	}

	srvCfg := &server.Config{
		Network:            cfg.Faucet.Name,
		Symbol:             cfg.Faucet.Symbol,
		HTTPPort:           cfg.HTTPPort,
		Interval:           cfg.Faucet.Minutes,
		DataDir:            cfg.Faucet.DataDir,
		Payout:             cfg.Faucet.PayoutWei,
		MaxBalance:         cfg.Faucet.MaxBalanceWei,
		ProxyCount:         cfg.ProxyCount,
		ClaimTimeout:       cfg.HTTP.ClaimTimeout,
		TurnstileSiteKey:   cfg.Turnstile.SiteKey,
		TurnstileSecret:    cfg.Turnstile.Secret,
		TurnstileHostnames: strings.Join(cfg.Turnstile.Hostnames, ","),
		ExplorerURL:        cfg.Faucet.Explorer,
		Testnet:            cfg.Faucet.Testnet,
		ENSEnabled:         cfg.Faucet.ENS,
		BotSecret:          cfg.Bot.Secret,
	}

	srv, err := server.NewServer(txBuilder, srvCfg)
	if err != nil {
		log.WithError(err).Fatal("Failed to initialize faucet server")
	}

	go srv.Run()

	c := make(chan os.Signal, 1)
	signal.Notify(c, os.Interrupt, syscall.SIGTERM)
	<-c

	log.Info("Shutting down server...")
	ctx, cancel := context.WithTimeout(context.Background(), cfg.HTTP.ShutdownTimeout)
	defer cancel()

	if err := srv.Shutdown(ctx); err != nil {
		log.WithError(err).Error("Server forced to shutdown")
	} else {
		log.Info("Server exited")
	}
}

func getPrivateKeyFromFlags(privKey, keyJSON, keyPass string) (*ecdsa.PrivateKey, error) {
	if privKey != "" {
		hexkey := strings.TrimSpace(privKey)
		if chain.Has0xPrefix(hexkey) {
			hexkey = hexkey[2:]
		}
		return crypto.HexToECDSA(hexkey)
	} else if keyJSON == "" {
		return nil, errors.New("missing private key or keystore")
	}

	keyfile, err := chain.ResolveKeyfilePath(keyJSON)
	if err != nil {
		return nil, err
	}
	password, err := os.ReadFile(keyPass)
	if err != nil {
		return nil, err
	}

	return chain.DecryptKeyfile(keyfile, strings.TrimRight(string(password), "\r\n"))
}

func parseServerAmounts(cfg *serverConfig) error {
	payoutWei, err := chain.ParseEther(cfg.Faucet.Amount)
	if err != nil {
		return fmt.Errorf("parse faucet.amount (%q): %w", cfg.Faucet.Amount, err)
	}
	if payoutWei.Sign() <= 0 {
		return fmt.Errorf("faucet.amount must be positive: %q", cfg.Faucet.Amount)
	}
	cfg.Faucet.PayoutWei = payoutWei

	if rawMaxBal := strings.TrimSpace(cfg.Faucet.MaxBalance); rawMaxBal != "" {
		maxBalWei, err := chain.ParseEther(rawMaxBal)
		if err != nil {
			return fmt.Errorf("parse faucet.maxbalance (%q): %w", cfg.Faucet.MaxBalance, err)
		}
		if maxBalWei.Sign() < 0 {
			return fmt.Errorf("faucet.maxbalance cannot be negative: %q", cfg.Faucet.MaxBalance)
		}
		if maxBalWei.Sign() > 0 {
			cfg.Faucet.MaxBalanceWei = maxBalWei
		}
	}

	if rawMaxGas := strings.TrimSpace(cfg.Wallet.MaxGasPriceGwei); rawMaxGas != "" {
		maxGasWei, err := chain.ParseGwei(rawMaxGas)
		if err != nil {
			return fmt.Errorf("parse wallet.maxgasprice (%q): %w", cfg.Wallet.MaxGasPriceGwei, err)
		}
		if maxGasWei.Sign() < 0 {
			return fmt.Errorf("wallet.maxgasprice cannot be negative: %q", cfg.Wallet.MaxGasPriceGwei)
		}
		if maxGasWei.Sign() > 0 {
			cfg.Wallet.MaxGasPriceWei = maxGasWei
		}
	}

	return nil
}

func validateServerTimeouts(cfg *serverConfig) error {
	if cfg.Wallet.RPCTimeout <= 0 {
		return fmt.Errorf("wallet.rpctimeout must be positive: %s", cfg.Wallet.RPCTimeout)
	}
	if cfg.HTTP.ClaimTimeout <= 0 {
		return fmt.Errorf("http.claimtimeout must be positive: %s", cfg.HTTP.ClaimTimeout)
	}
	if cfg.HTTP.ShutdownTimeout <= 0 {
		return fmt.Errorf("http.shutdowntimeout must be positive: %s", cfg.HTTP.ShutdownTimeout)
	}
	return nil
}
