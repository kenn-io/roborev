package daemon

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"go.kenn.io/kit/secretref"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/secretfile"
)

// serverTLSConfig requires every TCP client to present a certificate signed
// by the configured CA.
func serverTLSConfig(c config.DaemonTLSConfig) (*tls.Config, error) {
	if c.CertFile == "" || c.KeyFile == "" {
		return nil, errors.New("daemon_tls.cert_file and key_file are required for the daemon")
	}
	certificate, err := loadKeyPair("daemon_tls.cert_file", c.CertFile, "daemon_tls.key_file", c.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("load daemon_tls server certificate: %w", err)
	}
	pool, err := loadCAPool(c.CAFile)
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		Certificates: []tls.Certificate{certificate},
		// Clients without a certificate may still reach the liveness routes;
		// withAPIAuthentication requires a verified certificate elsewhere.
		ClientAuth: tls.VerifyClientCertIfGiven,
		ClientCAs:  pool,
		MinVersion: tls.VersionTLS12,
	}, nil
}

// clientTLSConfig trusts only the configured CA and presents the client
// certificate.
func clientTLSConfig(c config.DaemonTLSConfig) (*tls.Config, error) {
	certificate, err := loadKeyPair("daemon_tls.client_cert_file", c.ClientCertFile,
		"daemon_tls.client_key_file", c.ClientKeyFile)
	if err != nil {
		return nil, fmt.Errorf("load daemon_tls client certificate: %w", err)
	}
	pool, err := loadCAPool(c.CAFile)
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		Certificates: []tls.Certificate{certificate},
		RootCAs:      pool,
		MinVersion:   tls.VersionTLS12,
	}, nil
}

// loadKeyPair loads a certificate and its private key, which must be a private
// secret file. Errors name the setting and never the path or contents.
func loadKeyPair(certSetting, certFile, keySetting, keyFile string) (tls.Certificate, error) {
	certPEM, err := os.ReadFile(certFile)
	if err != nil {
		if pathErr, ok := errors.AsType[*fs.PathError](err); ok {
			err = pathErr.Err
		}
		return tls.Certificate{}, fmt.Errorf("%s: %w", certSetting, err)
	}
	key, err := secretfile.Resolve(keyFile)
	if err != nil {
		reason := "file cannot be read"
		if source, ok := errors.AsType[*secretref.SourceError](err); ok {
			reason = source.Reason
		}
		return tls.Certificate{}, fmt.Errorf("%s: %s", keySetting, reason)
	}
	certificate, err := tls.X509KeyPair(certPEM, []byte(key.Value))
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("%s and %s: %w", certSetting, keySetting, err)
	}
	return certificate, nil
}

func loadCAPool(path string) (*x509.CertPool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read daemon_tls.ca_file: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(data) {
		return nil, errors.New("daemon_tls.ca_file contains no PEM certificates")
	}
	return pool, nil
}

// CheckTLSFiles loads the certificate files [daemon_tls] names, so a missing
// or mismatched file is reported before the daemon or a command fails on it.
func CheckTLSFiles(c config.DaemonTLSConfig) error {
	if !c.Enabled() {
		return nil
	}
	if _, err := clientTLSConfig(c); err != nil {
		return err
	}
	if c.CertFile != "" {
		if _, err := serverTLSConfig(c); err != nil {
			return err
		}
	}
	return nil
}
