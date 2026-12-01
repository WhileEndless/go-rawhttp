// Package clientcert loads the optional client identity and trusted roots used by the TLS transports.
package clientcert

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"slices"
)

// load prefers a complete in-memory pair over a complete file pair.
func load(certPEM, keyPEM []byte, certFile, keyFile string) (*tls.Certificate, error) {
	var cert tls.Certificate
	var err error
	switch {
	case len(certPEM) > 0 && len(keyPEM) > 0:
		cert, err = tls.X509KeyPair(certPEM, keyPEM)
	case certFile != "" && keyFile != "":
		cert, err = tls.LoadX509KeyPair(certFile, keyFile)
	case len(certPEM) == 0 && len(keyPEM) == 0 && certFile == "" && keyFile == "":
		return nil, nil
	default:
		return nil, errors.New("client TLS identity requires both certificate and key as PEM data or as file paths")
	}
	if err != nil {
		return nil, fmt.Errorf("loading client TLS identity: %w", err)
	}
	return &cert, nil
}

// rootPool uses an explicit trust store first. Without configured roots, nil
// preserves the system trust store selected by crypto/tls.
func rootPool(cfg *tls.Config, bundles [][]byte) (*x509.CertPool, error) {
	if cfg != nil && cfg.RootCAs != nil {
		return cfg.RootCAs, nil
	}
	if len(bundles) == 0 {
		return nil, nil
	}
	roots := x509.NewCertPool()
	for i, bundle := range bundles {
		if !roots.AppendCertsFromPEM(bundle) {
			return nil, fmt.Errorf("invalid custom CA at index %d", i)
		}
	}
	return roots, nil
}

type Options struct {
	Bundles                [][]byte
	CertPEM, KeyPEM        []byte
	CertFile, KeyFile      string
	MinVersion, MaxVersion uint16
	CipherSuites           []uint16
	Renegotiation          tls.RenegotiationSupport
}

// Prepare clones the caller's TLS configuration and loads the origin trust
// roots and optional client identity before the transport opens a socket.
func Prepare(base *tls.Config, opts Options) (*tls.Config, error) {
	cfg := new(tls.Config)
	if base != nil {
		cfg = base.Clone()
	}
	if cfg.MinVersion == 0 {
		cfg.MinVersion = opts.MinVersion
		if cfg.MinVersion == 0 {
			cfg.MinVersion = tls.VersionTLS12
		}
	}
	if cfg.MaxVersion == 0 {
		cfg.MaxVersion = opts.MaxVersion
	}
	if cfg.MaxVersion != 0 && cfg.MaxVersion < cfg.MinVersion {
		return nil, fmt.Errorf("TLS minimum version %#x exceeds maximum %#x", cfg.MinVersion, cfg.MaxVersion)
	}
	if cfg.CipherSuites == nil {
		cfg.CipherSuites = opts.CipherSuites
	}
	if cfg.Renegotiation == 0 {
		cfg.Renegotiation = opts.Renegotiation
	}
	roots, err := rootPool(base, opts.Bundles)
	if err != nil {
		return nil, err
	}
	cert, err := load(opts.CertPEM, opts.KeyPEM, opts.CertFile, opts.KeyFile)
	if err != nil {
		return nil, err
	}
	cfg.RootCAs = roots
	if cert != nil {
		// Clone shares the backing array of Certificates with the caller.
		cfg.Certificates = append(slices.Clip(cfg.Certificates), *cert)
	}
	return cfg, nil
}
