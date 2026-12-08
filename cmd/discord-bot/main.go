// Command discord-bot runs the key-isolated Discord bot frontend for diamond-faucet.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"

	"github.com/DMDcoin/diamond-faucet/internal/config"
	"github.com/DMDcoin/diamond-faucet/internal/discord"
)

const (
	appVersion = "v1.3.0"

	defaultCommandPrefix   = "!faucet"
	defaultFaucetAPIURL    = "http://localhost:8080"
	defaultSystemConfigDir = "/etc/diamond-faucet"

	flagConfig           = "config"
	flagVersion          = "version"
	flagDiscordToken     = "discord.token"
	flagDiscordTokenFile = "discord.token.file"
	flagBotSecret        = "bot.secret"
	flagBotSecretFile    = "bot.secret.file"

	keyDiscordToken     = "discord.token"
	keyDiscordTokenFile = "discord.token_file"
	keyBotSecret        = "bot.secret"
	keyBotSecretFile    = "bot.secret_file"

	envDiscordBotToken     = "DISCORD_BOT_TOKEN"
	envDiscordToken        = "DISCORD_TOKEN"
	envDiscordBotTokenFile = "DISCORD_BOT_TOKEN_FILE"
	envDiscordTokenFile    = "DISCORD_TOKEN_FILE"
	envFaucetAPIURL        = "FAUCET_API_URL"
	envFaucetURL           = "FAUCET_URL"
	envBotAPISecret        = "BOT_API_SECRET"
	envBotSecret           = "BOT_SECRET"
	envBotAPISecretFile    = "BOT_API_SECRET_FILE"
	envBotSecretFile       = "BOT_SECRET_FILE"
)

type botConfig struct {
	ConfigFile string         `mapstructure:"config"`
	Version    bool           `mapstructure:"version"`
	Discord    discordSection `mapstructure:"discord"`
	Faucet     botFaucetLink  `mapstructure:"faucet"`
	Bot        botAuthConfig  `mapstructure:"bot"`
}

type discordSection struct {
	Token     string   `mapstructure:"token"`
	TokenFile string   `mapstructure:"token_file"`
	Guild     string   `mapstructure:"guild"`
	Channels  []string `mapstructure:"channels"`
	Roles     []string `mapstructure:"roles"`
	Prefix    string   `mapstructure:"prefix"`
}

type botFaucetLink struct {
	URL     string        `mapstructure:"url"`
	Timeout time.Duration `mapstructure:"timeout"`
}

type botAuthConfig struct {
	Secret     string `mapstructure:"secret"`
	SecretFile string `mapstructure:"secret_file"`
}

func loadBotConfig(args []string, errOut io.Writer, searchPaths ...string) (*botConfig, error) {
	v := viper.New()
	pfs := config.NewFlagSet("discord-bot", errOut)

	// Register secret-bearing flags with static non-secret defaults so CLI usage
	// and invalid-flag diagnostics never serialize environment credentials to stderr.
	pfs.String(flagConfig, "", "Path to configuration file (YAML, TOML, or JSON; or set DISCORD_BOT_CONFIG / CONFIG_FILE)")
	pfs.Bool(flagVersion, false, "Print version number")
	pfs.String(flagDiscordToken, "", "Discord bot token (or set DISCORD_BOT_TOKEN)")
	pfs.String(flagDiscordTokenFile, "", "File containing Discord bot token, e.g. /run/secrets/discord_bot_token (or set DISCORD_BOT_TOKEN_FILE)")
	pfs.String("discord.guild", "", "Discord guild ID for instant slash command registration, empty registers globally (or set DISCORD_GUILD_ID)")
	pfs.String("discord.channels", "", "Comma-separated allowed Discord channel IDs (or set DISCORD_CHANNEL_IDS)")
	pfs.String("discord.roles", "", "Comma-separated required Discord role IDs (or set DISCORD_ROLE_IDS)")
	pfs.String("discord.prefix", defaultCommandPrefix, "Text command prefix, set DISCORD_PREFIX=none or --discord.prefix=\"\" to disable")
	pfs.String("faucet.url", defaultFaucetAPIURL, "Base URL of the faucet backend (or set FAUCET_API_URL)")
	pfs.Duration("faucet.timeout", discord.DefaultBackendTimeout, "Timeout for HTTP requests to the faucet backend (or set FAUCET_API_TIMEOUT)")
	pfs.String(flagBotSecret, "", "Shared bearer secret matching faucet --bot.secret (or set BOT_API_SECRET)")
	pfs.String(flagBotSecretFile, "", "File containing shared bearer secret (or set BOT_API_SECRET_FILE)")

	if err := config.ParseFlags(pfs, args); err != nil {
		return nil, err
	}

	if verFlag := pfs.Lookup(flagVersion); verFlag != nil && verFlag.Changed && verFlag.Value.String() == "true" {
		return &botConfig{Version: true}, nil
	}

	if err := bindBotOptions(v, pfs); err != nil {
		return nil, err
	}

	if err := config.LoadConfigFile(v, v.GetString(flagConfig), "discord-bot", searchPaths...); err != nil {
		return nil, err
	}

	cfg := &botConfig{}
	if err := v.Unmarshal(cfg); err != nil {
		return nil, fmt.Errorf("decode Discord bot configuration: %w", err)
	}
	if cfg.Faucet.Timeout <= 0 {
		return nil, fmt.Errorf("faucet.timeout must be positive: %s", cfg.Faucet.Timeout)
	}

	var err error
	cfg.Discord.Token, err = config.ResolveSecret(v, pfs, config.SecretSpec{
		ValueKey:      keyDiscordToken,
		FileKey:       keyDiscordTokenFile,
		ValueFlagName: flagDiscordToken,
		FileFlagName:  flagDiscordTokenFile,
		ValueEnvVars:  []string{envDiscordBotToken, envDiscordToken},
		FileEnvVars:   []string{envDiscordBotTokenFile, envDiscordTokenFile},
		FileLabel:     envDiscordBotTokenFile,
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

func bindBotOptions(v *viper.Viper, pfs *pflag.FlagSet) error {
	bindings := []struct {
		key      string
		flagName string
		defVal   any
		envs     []string
	}{
		{flagConfig, flagConfig, "", []string{"DISCORD_BOT_CONFIG", "CONFIG_FILE"}},
		{flagVersion, flagVersion, false, nil},
		{keyDiscordToken, flagDiscordToken, "", []string{envDiscordBotToken, envDiscordToken}},
		{keyDiscordTokenFile, flagDiscordTokenFile, "", []string{envDiscordBotTokenFile, envDiscordTokenFile}},
		{"discord.guild", "discord.guild", "", []string{"DISCORD_GUILD_ID", "DISCORD_GUILD"}},
		{"discord.channels", "discord.channels", []string(nil), []string{"DISCORD_CHANNEL_IDS", "DISCORD_CHANNELS"}},
		{"discord.roles", "discord.roles", []string(nil), []string{"DISCORD_ROLE_IDS", "DISCORD_ROLES"}},
		{"discord.prefix", "discord.prefix", defaultCommandPrefix, []string{"DISCORD_PREFIX"}},
		{"faucet.url", "faucet.url", defaultFaucetAPIURL, []string{envFaucetAPIURL, envFaucetURL}},
		{"faucet.timeout", "faucet.timeout", discord.DefaultBackendTimeout, []string{"FAUCET_API_TIMEOUT", "FAUCET_TIMEOUT"}},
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

func main() {
	cfg, err := loadBotConfig(os.Args[1:], os.Stderr, ".", defaultSystemConfigDir)
	if err != nil {
		if errors.Is(err, pflag.ErrHelp) {
			return
		}
		log.WithError(err).Fatal("Failed to load Discord bot configuration")
	}
	if cfg.Version {
		fmt.Println(appVersion)
		return
	}

	prefix := strings.TrimSpace(cfg.Discord.Prefix)
	if strings.EqualFold(prefix, "none") || strings.EqualFold(prefix, "disabled") {
		prefix = ""
	}

	bot, err := discord.NewBot(discord.Config{
		Token:          cfg.Discord.Token,
		GuildID:        cfg.Discord.Guild,
		ChannelIDs:     cfg.Discord.Channels,
		RoleIDs:        cfg.Discord.Roles,
		Prefix:         prefix,
		FaucetURL:      cfg.Faucet.URL,
		BotSecret:      cfg.Bot.Secret,
		RequestTimeout: cfg.Faucet.Timeout,
	})
	if err != nil {
		log.WithError(err).Fatal("Invalid Discord bot configuration")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := bot.Start(ctx); err != nil {
		log.WithError(err).Fatal("Failed to start Discord bot")
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	<-sigCh

	log.Info("Shutting down Discord bot...")
	if err := bot.Close(); err != nil {
		log.WithError(err).Error("Error while closing Discord session")
	}
}
