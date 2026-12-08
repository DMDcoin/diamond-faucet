package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

func TestNormalizeArgsSupportsSingleAndDoubleDashFlags(t *testing.T) {
	pfs := NewFlagSet("test", nil)
	pfs.Int("httpport", 8080, "")
	pfs.String("wallet.maxgasprice", "100", "")
	pfs.String("faucet.name", "", "")
	pfs.Bool("faucet.testnet", false, "")

	got := NormalizeArgs(pfs, []string{
		"-httpport", "9090",
		"-faucet.testnet",
		"-wallet.maxgasprice", "-5",
		"-faucet.name", "-custom-dashed-name",
		"--", "-literal-arg",
	})

	require.Equal(t, []string{
		"--httpport", "9090",
		"--faucet.testnet",
		"--wallet.maxgasprice", "-5",
		"--faucet.name", "-custom-dashed-name",
		"--", "-literal-arg",
	}, got)
}

func TestLoadConfigFileOptionalAndExplicit(t *testing.T) {
	dir := t.TempDir()

	badExplicit := filepath.Join(dir, "missing.yaml")
	require.Error(t, LoadConfigFile(viper.New(), badExplicit, "faucet", dir))
	require.NoError(t, LoadConfigFile(viper.New(), "", "faucet", dir))

	// Malformed optional config file surfaces a parse error.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "faucet.yaml"), []byte("httpport: [unclosed"), 0600))
	require.Error(t, LoadConfigFile(viper.New(), "", "faucet", dir))
}
