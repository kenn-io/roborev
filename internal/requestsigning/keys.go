package requestsigning

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"runtime"

	"go.kenn.io/kit/secretref"

	"go.kenn.io/roborev/internal/secretfile"
)

// ReadKey reads a 64-byte hex secret from exactly one private file or named env.
func ReadKey(id, file, environment string) (Key, error) {
	if (file == "") == (environment == "") {
		return Key{}, errors.New("signing key requires exactly one secret_file or secret_env")
	}
	var raw string
	if file != "" {
		secret, err := secretfile.Resolve(file)
		if err != nil {
			return Key{}, fmt.Errorf("signing secret_file: %w", err)
		}
		raw = secret.Value
	} else {
		raw = os.Getenv(environment)
	}
	raw = stringTrim(raw)
	if len(raw) != 128 {
		return Key{}, errors.New("signing secret must contain 128 lowercase hex characters")
	}
	secret, err := hex.DecodeString(raw)
	k := Key{ID: id, Secret: secret}
	if err != nil || hex.EncodeToString(secret) != raw || k.Validate() != nil {
		return Key{}, errors.New("signing secret must contain 128 lowercase hex characters")
	}
	return k, nil
}

func stringTrim(raw string) string {
	// Permit the single terminal newline produced by common secret generators.
	if len(raw) > 0 && raw[len(raw)-1] == '\n' {
		return raw[:len(raw)-1]
	}
	return raw
}

// GenerateKey writes a new secret file without ever putting the secret on stdout.
func GenerateKey(path string) error {
	if runtime.GOOS == "windows" {
		return errors.New("private signing files require POSIX owner-only permissions")
	}
	if err := secretfile.CheckPath(path); err != nil {
		return fmt.Errorf("signing secret_file: %w", err)
	}
	var generated string
	secret, err := secretref.EnsureFile(path, func() (string, error) {
		k := make([]byte, 64)
		if _, err := rand.Read(k); err != nil {
			return "", err
		}
		generated = hex.EncodeToString(k)
		return generated, nil
	})
	// EnsureFile returns an existing secret instead of failing, so only a
	// value generated here counts as a new file.
	if generated == "" || (err == nil && secret.Value != generated) {
		return errors.Join(errors.New("key generation requires a new secret file"), err)
	}
	return err
}
