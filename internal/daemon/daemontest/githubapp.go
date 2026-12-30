package daemontest

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	AppID          = 12345
	InstallationID = 67890
)

// sharedTestKey generates one 2048-bit RSA key for the entire test
// binary. Key generation is ~0.5-1s per call, and most tests only
// need a valid key — not a unique one.
var (
	sharedKey     *rsa.PrivateKey
	sharedKeyPEM  string
	sharedKeyErr  error
	sharedKeyOnce sync.Once
)

func RSAKey(t *testing.T) (*rsa.PrivateKey, string) {
	t.Helper()
	sharedKeyOnce.Do(func() {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			sharedKeyErr = err
			return
		}
		pemBytes := pem.EncodeToMemory(&pem.Block{
			Type:  "RSA PRIVATE KEY",
			Bytes: x509.MarshalPKCS1PrivateKey(key),
		})
		sharedKey = key
		sharedKeyPEM = string(pemBytes)
	})
	require.NoError(t, sharedKeyErr, "generate test key")
	return sharedKey, sharedKeyPEM
}
