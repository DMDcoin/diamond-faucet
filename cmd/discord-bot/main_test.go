package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func clearBotTestEnv(t *testing.T) {
	t.Helper()
	keys := []string{
		"DISCORD_BOT_CONFIG", "CONFIG_FILE",
		envDiscordBotToken, envDiscordToken,
		envDiscordBotTokenFile, envDiscordTokenFile,
		"DISCORD_GUILD_ID", "DISCORD_GUILD",
		"DISCORD_CHANNEL_IDS", "DISCORD_CHANNELS",
		"DISCORD_ROLE_IDS", "DISCORD_ROLES",
		"DISCORD_PREFIX",
		envFaucetAPIURL, envFaucetURL, "FAUCET_API_TIMEOUT", "FAUCET_TIMEOUT",
		envBotAPISecret, envBotSecret,
		envBotAPISecretFile, envBotSecretFile,
	}
	for _, k := range keys {
		t.Setenv(k, "")
		require.NoError(t, os.Unsetenv(k))
	}
}

func TestBotConfigDoesNotLeakSecretsInUsageOutput(t *testing.T) {
	clearBotTestEnv(t)

	secrets := map[string]string{
		envDiscordBotToken: "MTIzNDU2_secret_discord_bot_token",
		envBotAPISecret:    "secret_internal_bearer_token_456",
		envFaucetAPIURL:    "https://internal-user:secret_pass@faucet.internal:8080",
	}
	for k, val := range secrets {
		t.Setenv(k, val)
	}

	for _, args := range [][]string{{"-h"}, {"--help"}, {"-bad-flag"}, {"--bad-flag"}} {
		var out bytes.Buffer
		_, err := loadBotConfig(args, &out)
		require.Error(t, err)

		printed := out.String()
		for envName, secretVal := range secrets {
			require.NotContains(t, printed, secretVal, "usage output for %v leaked %s", args, envName)
		}
	}

	// Valid parse resolves environment variables via Viper.
	parsed, err := loadBotConfig(nil, nil)
	require.NoError(t, err)
	require.Equal(t, secrets[envDiscordBotToken], parsed.Discord.Token)
	require.Equal(t, secrets[envBotAPISecret], parsed.Bot.Secret)
	require.Equal(t, secrets[envFaucetAPIURL], parsed.Faucet.URL)
}

func TestBotConfigLoadsDockerSecretFiles(t *testing.T) {
	clearBotTestEnv(t)

	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "discord_bot_token")
	secretFile := filepath.Join(dir, "bot_api_secret")

	require.NoError(t, os.WriteFile(tokenFile, []byte("MTIz_file_discord_token\r\n"), 0600))
	require.NoError(t, os.WriteFile(secretFile, []byte("file_shared_secret\n"), 0600))

	t.Setenv(envDiscordBotTokenFile, tokenFile)
	t.Setenv(envBotAPISecretFile, secretFile)

	parsed, err := loadBotConfig(nil, nil)
	require.NoError(t, err)
	require.Equal(t, "MTIz_file_discord_token", parsed.Discord.Token)
	require.Equal(t, "file_shared_secret", parsed.Bot.Secret)

	// Missing secret file returns an error.
	t.Setenv(envDiscordBotTokenFile, filepath.Join(dir, "missing"))
	_, err = loadBotConfig(nil, nil)
	require.Error(t, err)
}

func TestBotConfigLoadsYAMLAndOverrides(t *testing.T) {
	clearBotTestEnv(t)

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "discord-bot.yaml")
	yamlContent := `
discord:
 token: "yaml_discord_token"
 guild: "1479130451942572095"
 channels:
   - "111"
   - "222"
 roles:
   - "333"
 prefix: "!claim"
faucet:
 url: "http://faucet:8080"
 timeout: "30s"
bot:
 secret: "yaml_bot_secret"
`
	require.NoError(t, os.WriteFile(cfgPath, []byte(yamlContent), 0600))

	cfg, err := loadBotConfig(nil, nil, dir)
	require.NoError(t, err)
	require.Equal(t, "yaml_discord_token", cfg.Discord.Token)
	require.Equal(t, "1479130451942572095", cfg.Discord.Guild)
	require.Equal(t, []string{"111", "222"}, cfg.Discord.Channels)
	require.Equal(t, []string{"333"}, cfg.Discord.Roles)
	require.Equal(t, "!claim", cfg.Discord.Prefix)
	require.Equal(t, "http://faucet:8080", cfg.Faucet.URL)
	require.Equal(t, 30*time.Second, cfg.Faucet.Timeout)

	_, err = loadBotConfig([]string{"--faucet.timeout", "0s"}, nil)
	require.Error(t, err)

	// CLI empty prefix and env comma-separated channels override YAML.
	t.Setenv("DISCORD_CHANNEL_IDS", "999,888")
	overridden, err := loadBotConfig([]string{"--config", cfgPath, "-discord.prefix="}, nil)
	require.NoError(t, err)
	require.Equal(t, "", overridden.Discord.Prefix)
	require.Equal(t, []string{"999", "888"}, overridden.Discord.Channels)
}
