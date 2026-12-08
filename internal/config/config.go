// Package config provides shared Viper and pflag helpers for loading CLI flags,
// environment variables, Docker secret files, and structured configuration files.
package config

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/pflag"
	"github.com/spf13/viper"
)

func NewFlagSet(name string, out io.Writer) *pflag.FlagSet {
	pfs := pflag.NewFlagSet(name, pflag.ContinueOnError)
	if out != nil {
		pfs.SetOutput(out)
	}

	return pfs
}

func ParseFlags(pfs *pflag.FlagSet, args []string) error {
	return pfs.Parse(NormalizeArgs(pfs, args))
}

// NormalizeArgs converts single-dash long flag tokens (-foo, -foo=bar) into
// double-dash tokens (--foo, --foo=bar) for seamless backward compatibility
// with standard-library flag invocations.
func NormalizeArgs(pfs *pflag.FlagSet, args []string) []string {
	if len(args) == 0 {
		return nil
	}

	out := make([]string, 0, len(args))
	skipNext := false

	for i, arg := range args {
		if skipNext {
			out = append(out, arg)
			skipNext = false

			continue
		}

		if arg == "--" {
			out = append(out, args[i:]...)

			break
		}

		normalized := arg
		if strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") && len(arg) > 2 && !isNegativeNumberToken(arg) {
			normalized = "-" + arg
		}

		if strings.HasPrefix(normalized, "--") && len(normalized) > 2 {
			name, _, hasEq := strings.Cut(normalized[2:], "=")
			if !hasEq && pfs != nil {
				if fl := pfs.Lookup(name); fl != nil && fl.Value.Type() != "bool" && fl.NoOptDefVal == "" {
					skipNext = true
				}
			}
		}

		out = append(out, normalized)
	}

	return out
}

func isNegativeNumberToken(s string) bool {
	if len(s) < 2 || s[0] != '-' {
		return false
	}

	c := s[1]

	return (c >= '0' && c <= '9') || c == '.'
}

func BindOption(v *viper.Viper, pfs *pflag.FlagSet, key, flagName string, defaultVal any, envVars ...string) error {
	v.SetDefault(key, defaultVal)

	if len(envVars) > 0 {
		bindArgs := make([]string, 0, 1+len(envVars))
		bindArgs = append(bindArgs, key)
		bindArgs = append(bindArgs, envVars...)
		if err := v.BindEnv(bindArgs...); err != nil {
			return fmt.Errorf("bind env for %q: %w", key, err)
		}
	}

	if flagName != "" && pfs != nil {
		fl := pfs.Lookup(flagName)
		if fl == nil {
			return fmt.Errorf("lookup flag %q for key %q: not registered", flagName, key)
		}

		if err := v.BindPFlag(key, fl); err != nil {
			return fmt.Errorf("bind flag %q to key %q: %w", flagName, key, err)
		}
	}

	return nil
}

func LoadConfigFile(v *viper.Viper, explicitPath, defaultName string, searchPaths ...string) error {
	explicitPath = strings.TrimSpace(explicitPath)
	if explicitPath != "" {
		v.SetConfigFile(explicitPath)
		if err := v.ReadInConfig(); err != nil {
			return fmt.Errorf("read config file %q: %w", explicitPath, err)
		}

		return nil
	}

	if defaultName == "" || len(searchPaths) == 0 {
		return nil
	}

	v.SetConfigName(defaultName)
	added := 0
	for _, p := range searchPaths {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			v.AddConfigPath(trimmed)
			added++
		}
	}

	if added == 0 {
		return nil
	}

	if err := v.ReadInConfig(); err != nil {
		var notFound viper.ConfigFileNotFoundError
		if errors.As(err, &notFound) {
			return nil
		}

		return fmt.Errorf("read config file: %w", err)
	}

	return nil
}

type SecretSpec struct {
	ValueKey      string
	FileKey       string
	ValueFlagName string
	FileFlagName  string
	ValueEnvVars  []string
	FileEnvVars   []string
	FileLabel     string
}

// ResolveSecret resolves a secret with following precedence:
//  1. Explicit CLI value flag (e.g. --wallet.privkey)
//  2. Explicit CLI file flag (e.g. --wallet.privkey.file)
//  3. Non-empty file environment variable (e.g. PRIVATE_KEY_FILE)
//  4. Non-empty value environment variable (e.g. PRIVATE_KEY)
//  5. Config-file file key (e.g. wallet.privkey_file)
//  6. Config-file / default value key (e.g. wallet.privkey)
func ResolveSecret(v *viper.Viper, pfs *pflag.FlagSet, spec SecretSpec) (string, error) {
	if pfs != nil && spec.ValueFlagName != "" {
		if fl := pfs.Lookup(spec.ValueFlagName); fl != nil && fl.Changed {
			return v.GetString(spec.ValueKey), nil
		}
	}

	if pfs != nil && spec.FileFlagName != "" {
		if fl := pfs.Lookup(spec.FileFlagName); fl != nil && fl.Changed {
			path := strings.TrimSpace(v.GetString(spec.FileKey))
			if path != "" {
				return ReadSecretFile(spec.FileLabel, path)
			}
		}
	}

	for _, envName := range spec.FileEnvVars {
		if path := strings.TrimSpace(os.Getenv(envName)); path != "" {
			return ReadSecretFile(envName, path)
		}
	}

	for _, envName := range spec.ValueEnvVars {
		if val, ok := os.LookupEnv(envName); ok && val != "" {
			return val, nil
		}
	}

	if path := strings.TrimSpace(v.GetString(spec.FileKey)); path != "" {
		return ReadSecretFile(spec.FileLabel, path)
	}

	return v.GetString(spec.ValueKey), nil
}

// ReadSecretFile reads a credential file and trims leading/trailing whitespace.
func ReadSecretFile(label, path string) (string, error) {
	trimmedPath := strings.TrimSpace(path)
	raw, err := os.ReadFile(trimmedPath)
	if err != nil {
		return "", fmt.Errorf("read %s (%q): %w", label, trimmedPath, err)
	}

	return strings.TrimSpace(string(raw)), nil
}
