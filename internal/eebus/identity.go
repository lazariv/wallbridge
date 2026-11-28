package eebus

import (
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"

	"github.com/enbility/ship-go/cert"
)

// CreateIdentity makes a new EEBus identity in dir: a self-signed certificate (eebus-cert.pem) and its
// private key (eebus-key.pem, mode 600), the same kind evcc creates. It returns the SKI, which the grid
// operator needs to pair the Steuerbox with this bridge. Existing files are never overwritten: a new
// key means a new SKI and a new registration.
func CreateIdentity(dir string) (string, error) {
	certPath, keyPath := filepath.Join(dir, "eebus-cert.pem"), filepath.Join(dir, "eebus-key.pem")
	for _, p := range []string{certPath, keyPath} {
		if _, err := os.Stat(p); err == nil {
			return "", fmt.Errorf("%s exists: not overwritten", p)
		}
	}
	c, err := cert.CreateCertificate("wallbridge", "wallbridge", "DE", "wallbridge")
	if err != nil {
		return "", err
	}
	leaf, err := x509.ParseCertificate(c.Certificate[0])
	if err != nil {
		return "", err
	}
	ski, err := cert.SkiFromCertificate(leaf)
	if err != nil {
		return "", err
	}
	key, ok := c.PrivateKey.(*ecdsa.PrivateKey)
	if !ok {
		return "", fmt.Errorf("unexpected key type %T", c.PrivateKey)
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	if err := writeNew(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		return "", err
	}
	if err := writeNew(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Certificate[0]}), 0o644); err != nil {
		_ = os.Remove(keyPath)
		return "", err
	}
	return ski, nil
}

func writeNew(path string, b []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
