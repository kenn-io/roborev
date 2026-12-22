package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"
	"go.kenn.io/kit/secretref"

	"go.kenn.io/roborev/internal/auth"
	"go.kenn.io/roborev/internal/secretfile"
)

// ValidateAuthKey checks the shared key format without including the key in
// errors. Empty keys preserve unauthenticated local-daemon behavior.
func ValidateAuthKey(key string) error {
	return auth.ValidateKey(key)
}

const authKeyEnv = "ROBOREV_AUTH_KEY"

func validateAuthKeyPathShape(path string) error {
	if !filepath.IsAbs(path) && !strings.HasPrefix(path, "~/") {
		return errors.New("must be an absolute path or start with ~/")
	}
	return nil
}

func validateAuthKeyPath(path string) error {
	if err := validateAuthKeyPathShape(path); err != nil {
		return err
	}
	return secretfile.CheckPath(path)
}

func (c *Config) authKeyConfigured() bool {
	_, valueSet := os.LookupEnv(authKeyEnv)
	_, fileSet := os.LookupEnv(authKeyEnv + "_FILE")
	return c.AuthKey != "" || c.AuthKeyFile != "" || valueSet || fileSet
}

// ValidateAuthKeySource checks whichever configured setting supplies the key.
// With neither set, the key comes from the daemon's environment.
func (c *Config) ValidateAuthKeySource() error {
	if c.AuthKey == "" && c.AuthKeyFile == "" {
		return nil
	}
	_, err := resolveAuthKey(c.AuthKey, c.AuthKeyFile)
	return err
}

// ResolveAuthKey pins the daemon's startup credential outside the serialized
// settings. Config loaders and writers never need to read the secret.
func (c *Config) ResolveAuthKey() error {
	key, err := resolveAuthKey(c.AuthKey, c.AuthKeyFile)
	if err != nil {
		return err
	}
	c.resolvedAuthKey = key
	return nil
}

// EffectiveAuthKey returns the startup key, or the configured inline key.
func (c *Config) EffectiveAuthKey() string {
	if c.resolvedAuthKey != "" {
		return c.resolvedAuthKey
	}
	return c.AuthKey
}

// Select the source before resolving it. Lower-priority settings, including
// conflicting environment variables, must not affect a configured key.
func authKeyRef(inline, file string) (secretref.Ref, error) {
	switch {
	case inline != "":
		return secretref.Literal(inline), nil
	case file != "":
		return secretref.Ref{File: file}, nil
	default:
		return secretref.FromEnv(authKeyEnv)
	}
}

func resolveAuthKey(inline, file string) (string, error) {
	ref, err := authKeyRef(inline, file)
	if err != nil || ref.IsZero() {
		return "", err
	}

	source, key := "", ref.Value
	switch {
	case ref.File != "":
		source = "auth_key_file"
		if file == "" {
			source = authKeyEnv + "_FILE"
		}
		if err := validateAuthKeyPathShape(ref.File); err != nil {
			return "", fmt.Errorf("%s: %w", source, err)
		}
		// Keep the original path for the trusted walker, including any "..".
		key, err = secretfile.ReadOwnerOnly(ref.File)
		if err != nil {
			return "", fmt.Errorf("%s: %w", source, err)
		}
		if key == "" {
			return "", fmt.Errorf("%s: file is empty", source)
		}
	case ref.Env != "":
		source = ref.Env
		secret, err := ref.Resolve()
		if err != nil {
			return "", err
		}
		key = secret.Value
	}
	if err := ValidateAuthKey(key); err != nil {
		if source != "" {
			return "", fmt.Errorf("%s: %w", source, err)
		}
		return "", err
	}
	return key, nil
}

// ClientAuth is the credential and transport security a client uses to
// contact the daemon.
type ClientAuth struct {
	Key string
	TLS DaemonTLSConfig
}

// LoadGlobalClientAuth reads only native daemon credentials and [daemon_tls].
// Clients can contact a running daemon even when another setting has a
// semantic error. Malformed TOML and invalid credentials still fail.
func LoadGlobalClientAuth() (ClientAuth, error) {
	var values struct {
		AuthKey     string          `toml:"auth_key"`
		AuthKeyFile string          `toml:"auth_key_file"`
		DaemonTLS   DaemonTLSConfig `toml:"daemon_tls"`
	}
	path := GlobalConfigPath()
	if _, err := toml.DecodeFile(path, &values); err != nil && !errors.Is(err, os.ErrNotExist) {
		return ClientAuth{}, safeGlobalConfigError(path, err)
	}
	if err := values.DaemonTLS.Validate(); err != nil {
		return ClientAuth{}, err
	}
	key, err := resolveAuthKey(values.AuthKey, values.AuthKeyFile)
	if err != nil {
		return ClientAuth{}, err
	}
	return ClientAuth{Key: key, TLS: values.DaemonTLS}, nil
}

// safeGlobalConfigError prevents a TOML parser's source snippets from exposing
// credentials in CLI errors and daemon reload logs. Non-parser errors retain
// their existing diagnostics (including legacy-config migration guidance).
func safeGlobalConfigError(path string, err error) error {
	if parseErr, ok := errors.AsType[toml.ParseError](err); ok {
		location := fmt.Sprintf("invalid global config TOML in %s at line %d", path, parseErr.Position.Line)
		// Only print recognized config keys, never arbitrary parser input.
		if IsGlobalKey(parseErr.LastKey) {
			location += fmt.Sprintf(" (last key %q)", parseErr.LastKey)
		}
		return errors.New(location)
	}
	return err
}
