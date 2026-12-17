package config

import (
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAuthKeyFileClient(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	path := filepath.Join(t.TempDir(), "auth.key")
	key := strings.Repeat("a", 64)
	writeSecretFixture(t, path, key+"\n")
	require.NoError(t, os.WriteFile(GlobalConfigPath(), fmt.Appendf(nil, "auth_key_file = %q\n", path), 0o600))

	client, err := LoadGlobalClientAuth()
	require.NoError(t, err)
	assert.Equal(t, key, client.Key)
}

func TestAuthKeySources(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	path := filepath.Join(dir, "auth.key")
	inline, fileKey, envKey := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
	writeSecretFixture(t, path, fileKey+"\r\n")
	file := fmt.Sprintf("auth_key_file = %q", path)
	for _, tc := range []struct {
		name, config, env, envFile, want string
	}{
		{"no source", "", "", "", ""},
		{"empty inline", `auth_key = ""`, "", "", ""},
		{"inline wins", fmt.Sprintf("auth_key = %q\nauth_key_file = 'relative'", inline), envKey, path, inline},
		{"empty inline uses file", "auth_key = \"\"\n" + file, envKey, "", fileKey},
		{"file wins over conflicting env", file, envKey, path, fileKey},
		{"home file", `auth_key_file = "~/auth.key"`, "", "", fileKey},
		{"env without config", "", envKey, "", envKey},
		{"env file without config", "", "", path, fileKey},
		{"env with config", `auth_key = ""`, envKey, "", envKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
			if tc.config != "" {
				require.NoError(t, os.WriteFile(GlobalConfigPath(), []byte(tc.config), 0o600))
			}
			if tc.env != "" {
				t.Setenv("ROBOREV_AUTH_KEY", tc.env)
			}
			if tc.envFile != "" {
				t.Setenv("ROBOREV_AUTH_KEY_FILE", tc.envFile)
			}
			client, err := LoadGlobalClientAuth()
			require.NoError(t, err)
			assert.Equal(t, tc.want, client.Key)
			cfg, err := LoadGlobalFrom(GlobalConfigPath())
			require.NoError(t, err)
			require.NoError(t, cfg.ResolveAuthKey())
			assert.Equal(t, tc.want, cfg.EffectiveAuthKey())
		})
	}
}

func TestAuthKeySourceErrors(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "private-missing")
	empty := filepath.Join(dir, "private-empty")
	bad := filepath.Join(dir, "private-invalid")
	writeSecretFixture(t, empty, "\n")
	writeSecretFixture(t, bad, "secret-never-print")
	file := func(path string) string { return fmt.Sprintf("auth_key_file = %q", path) }
	fallback := strings.Repeat("a", 64)
	for _, tc := range []struct {
		name, config string
		env, envFile *string
		want         string
	}{
		{"invalid inline", `auth_key = "secret-never-print"`, &fallback, nil, "auth_key"},
		{"missing file", file(missing), &fallback, nil, "auth_key_file"},
		{"empty file", file(empty), &fallback, nil, "auth_key_file"},
		{"bad file key", file(bad), &fallback, nil, "auth_key_file"},
		{"relative file", file("private-relative"), &fallback, nil, "auth_key_file"},
		{"no key table", `auth_key = { value = "secret-never-print" }`, &fallback, nil, "auth_key"},
		{"wrong type", `auth_key_file = ["secret-never-print"]`, &fallback, nil, "auth_key_file"},
		{"env conflict", "", &fallback, &missing, "ROBOREV_AUTH_KEY and ROBOREV_AUTH_KEY_FILE cannot both be set"},
		{"empty env conflict", "", new(""), new(""), "ROBOREV_AUTH_KEY and ROBOREV_AUTH_KEY_FILE cannot both be set"},
		{"empty env", "", new(""), nil, "ROBOREV_AUTH_KEY"},
		{"invalid env", "", new("secret-never-print"), nil, "ROBOREV_AUTH_KEY"},
		{"empty env file selector", "", nil, new(""), "ROBOREV_AUTH_KEY_FILE"},
		{"relative env file", "", nil, new("private-relative"), "ROBOREV_AUTH_KEY_FILE"},
		{"empty env file", "", nil, &empty, "ROBOREV_AUTH_KEY_FILE"},
		{"bad env file key", "", nil, &bad, "ROBOREV_AUTH_KEY_FILE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
			require.NoError(t, os.WriteFile(GlobalConfigPath(), []byte(tc.config), 0o600))
			if tc.env != nil {
				t.Setenv("ROBOREV_AUTH_KEY", *tc.env)
			}
			if tc.envFile != nil {
				t.Setenv("ROBOREV_AUTH_KEY_FILE", *tc.envFile)
			}
			check := func(err error) {
				t.Helper()
				require.ErrorContains(t, err, tc.want)
				a := assert.New(t)
				a.NotContains(err.Error(), "secret-never-print")
				a.NotContains(err.Error(), fallback)
				a.NotContains(err.Error(), dir)
				a.NotContains(err.Error(), "private-")
			}
			client, err := LoadGlobalClientAuth()
			check(err)
			assert.Empty(t, client.Key)
			cfg, err := LoadGlobalFrom(GlobalConfigPath())
			if err == nil {
				err = cfg.ResolveAuthKey()
			}
			check(err)
		})
	}
}

func TestAuthKeySourceNotPersisted(t *testing.T) {
	for _, source := range []string{"file", "env"} {
		t.Run(source, func(t *testing.T) {
			t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
			key := strings.Repeat("b", 64)
			path := filepath.Join(t.TempDir(), "auth.key")
			contents := "[web]\npublic_origin = 'https://reviews.example.com'\n"
			if source == "file" {
				contents = fmt.Sprintf("auth_key_file = %q\n", path) + contents
			} else {
				t.Setenv("ROBOREV_AUTH_KEY", key)
			}
			require.NoError(t, os.WriteFile(GlobalConfigPath(), []byte(contents), 0o600))
			cfg, err := LoadGlobalFrom(GlobalConfigPath())
			require.NoError(t, err, "loading config must not open the key file")
			a := assert.New(t)
			a.Empty(cfg.EffectiveAuthKey())
			require.NoError(t, SaveGlobalTo(GlobalConfigPath(), cfg))
			if source == "file" {
				writeSecretFixture(t, path, key)
			}
			require.NoError(t, cfg.ResolveAuthKey())
			a.Equal(key, cfg.EffectiveAuthKey())
			a.Empty(cfg.AuthKey)
			for _, entry := range ListConfigKeys(cfg) {
				a.NotContains(entry.Value, key)
			}
			encoded, err := json.Marshal(cfg)
			require.NoError(t, err)
			a.NotContains(string(encoded), key)
			require.NoError(t, SaveGlobalTo(GlobalConfigPath(), cfg))
			saved, err := os.ReadFile(GlobalConfigPath())
			require.NoError(t, err)
			a.NotContains(string(saved), key)
			reloaded, err := LoadGlobalFrom(GlobalConfigPath())
			require.NoError(t, err)
			a.Equal(cfg.AuthKeyFile, reloaded.AuthKeyFile)
			a.Empty(reloaded.AuthKey)
		})
	}
}

func TestAuthKeyConfig(t *testing.T) {
	a := assert.New(t)
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, []byte(`auth_key = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"`), 0o600))
	cfg, err := LoadGlobalFrom(path)
	require.NoError(t, err)
	value, err := GetConfigValue(cfg, "auth_key")
	require.NoError(t, err)
	a.Equal("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", value)
	a.True(IsSensitiveKey("auth_key"))
	a.True(IsGlobalKey("auth_key"))
	_, err = GetConfigValue(&RepoConfig{}, "auth_key")
	require.Error(t, err)
	data, err := json.Marshal(cfg)
	require.NoError(t, err)
	a.NotContains(string(data), "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	require.NoError(t, SaveGlobalTo(path, cfg))
	saved, err := LoadGlobalFrom(path)
	require.NoError(t, err)
	a.Equal("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", saved.AuthKey)
}

func TestAuthKeyInvalidConfig(t *testing.T) {
	for _, value := range []string{
		`"a"`, `"password"`, `"bad key"`, `"bad\nkey"`, `"bad:key"`, `"nonascii-é"`, `"=bad"`, `"bad=key"`,
		`"` + strings.Repeat("a", 62) + `"`,
		`"` + strings.Repeat("a", 66) + `"`,
		`"` + strings.Repeat("A", 64) + `"`,
		`"` + strings.Repeat("g", 64) + `"`,
	} {
		t.Run(value, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			require.NoError(t, os.WriteFile(path, []byte("auth_key = "+value), 0o600))
			_, err := LoadGlobalFrom(path)
			require.EqualError(t, err, "config: auth_key must contain 64 lowercase hex characters; generate a key with openssl rand -hex 32")
		})
	}
}

func TestAuthKeyMalformedConfigDoesNotExposeSecret(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, []byte("auth_key = secret-never-print"), 0o600))
	_, err := LoadGlobalFrom(path)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "secret-never-print")
	assert.Contains(t, err.Error(), `last key "auth_key"`)
}

func TestDaemonTLSConfigRejectsPartialSettings(t *testing.T) {
	// '{pki}name' becomes a TOML string holding an absolute path for the host
	// OS. The directory name has an apostrophe so quoting is exercised.
	pkiPath := regexp.MustCompile(`'\{pki\}([^']*)'`)
	for _, tc := range []struct {
		name    string
		section string
		wantErr string
	}{
		{name: "client only", section: `ca_file = '{pki}ca.pem'
client_cert_file = '{pki}client.pem'
client_key_file = '{pki}client-key.pem'`},
		{name: "certificate without CA", section: `client_cert_file = '{pki}client.pem'`, wantErr: "ca_file is required"},
		{name: "CA without client certificate", section: `ca_file = '{pki}ca.pem'`, wantErr: "client_cert_file and client_key_file are required"},
		{name: "server certificate without key", section: `ca_file = '{pki}ca.pem'
cert_file = '{pki}daemon.pem'
client_cert_file = '{pki}client.pem'
client_key_file = '{pki}client-key.pem'`, wantErr: "cert_file and key_file must be set together"},
		{name: "key files under home", section: `ca_file = '{pki}ca.pem'
cert_file = '{pki}daemon.pem'
key_file = '~/daemon-key.pem'
client_cert_file = '{pki}client.pem'
client_key_file = '~/client-key.pem'`},
		{name: "relative path", section: `ca_file = 'ca.pem'`, wantErr: "ca_file must be an absolute path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
			pki := filepath.Join(t.TempDir(), "user's pki")
			section := pkiPath.ReplaceAllStringFunc(tc.section, func(match string) string {
				encoded, ok := encodeTOMLOverrideValue(filepath.Join(pki, pkiPath.FindStringSubmatch(match)[1]))
				require.True(t, ok)
				return encoded
			})
			contents := "[daemon_tls]\n" + section + "\n"
			require.NoError(t, os.WriteFile(GlobalConfigPath(), []byte(contents), 0o600))
			_, err := LoadGlobalClientAuth()
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}
