package main

// The internal CA's keys and certificates. The root signs the intermediate
// and nothing else. Both are limited to the CA's own domain by a name
// constraint, so a stolen key can't be used against any other site.

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"time"
)

const (
	rootYears         = 10
	intermediateYears = 2
	// A certificate the CA signs lives 90 days (hosts/ca/default.nix), so
	// the intermediate has to be replaced well before its own end.
	intermediateRenewBefore = 120 * 24 * time.Hour
)

type caKeys struct {
	rootCert, intCert *x509.Certificate
	rootKey, intKey   *ecdsa.PrivateKey
}

func newSerial() (*big.Int, error) {
	return rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
}

func keyID(k *ecdsa.PrivateKey) ([]byte, error) {
	p, err := k.PublicKey.ECDH()
	if err != nil {
		return nil, err
	}
	sum := sha1.Sum(p.Bytes()) // an identifier (RFC 5280), not a signature
	return sum[:], nil
}

// caTemplate: what root and intermediate have in common.
func caTemplate(name, domain string, now time.Time, years int) (*x509.Certificate, error) {
	n, err := newSerial()
	if err != nil {
		return nil, err
	}
	_, all4, _ := net.ParseCIDR("0.0.0.0/0")
	_, all6, _ := net.ParseCIDR("::/0")
	return &x509.Certificate{
		SerialNumber: n,
		// Nothing identifying: the certificate is public.
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.AddDate(years, 0, 0),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		// Names under the domain only. A constraint on names says nothing
		// about addresses, so those are ruled out as well.
		PermittedDNSDomainsCritical: true,
		PermittedDNSDomains:         []string{domain},
		ExcludedIPRanges:            []*net.IPNet{all4, all6},
	}, nil
}

// newRoot makes a root key and its certificate.
func newRoot(domain string, now time.Time) (*ecdsa.PrivateKey, *x509.Certificate, error) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	t, err := caTemplate("Homelab Root CA", domain, now, rootYears)
	if err != nil {
		return nil, nil, err
	}
	t.MaxPathLen = 1
	if t.SubjectKeyId, err = keyID(k); err != nil {
		return nil, nil, err
	}
	der, err := x509.CreateCertificate(rand.Reader, t, t, &k.PublicKey, k)
	if err != nil {
		return nil, nil, err
	}
	c, err := x509.ParseCertificate(der)
	return k, c, err
}

// newIntermediate makes an intermediate key, signed by the root.
func newIntermediate(domain string, now time.Time, rootKey *ecdsa.PrivateKey, root *x509.Certificate) (*ecdsa.PrivateKey, *x509.Certificate, error) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	t, err := caTemplate("Homelab Intermediate CA", domain, now, intermediateYears)
	if err != nil {
		return nil, nil, err
	}
	if t.NotAfter.After(root.NotAfter) {
		t.NotAfter = root.NotAfter
	}
	t.MaxPathLenZero = true // it signs services, no further CAs
	if t.SubjectKeyId, err = keyID(k); err != nil {
		return nil, nil, err
	}
	der, err := x509.CreateCertificate(rand.Reader, t, root, &k.PublicKey, rootKey)
	if err != nil {
		return nil, nil, err
	}
	c, err := x509.ParseCertificate(der)
	return k, c, err
}

func newCAKeys(domain string, now time.Time) (*caKeys, error) {
	var k caKeys
	var err error
	if k.rootKey, k.rootCert, err = newRoot(domain, now); err != nil {
		return nil, err
	}
	if k.intKey, k.intCert, err = newIntermediate(domain, now, k.rootKey, k.rootCert); err != nil {
		return nil, err
	}
	return &k, nil
}

func certPEM(c *x509.Certificate) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})
}

func parseCertPEM(b []byte) (*x509.Certificate, error) {
	p, rest := pem.Decode(b)
	if p == nil || p.Type != "CERTIFICATE" || len(rest) > 0 {
		return nil, errors.New("not a single PEM certificate")
	}
	return x509.ParseCertificate(p.Bytes)
}

// encodeKey: a private key as base64 of its PEM, on one line, because a
// secret's value can't hold line breaks.
func encodeKey(k *ecdsa.PrivateKey) (string, error) {
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		return "", err
	}
	defer wipe(der)
	b := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	defer wipe(b)
	return base64.StdEncoding.EncodeToString(b), nil
}

// decodeKey reads encodeKey's output. Errors never quote the value.
func decodeKey(s string) (*ecdsa.PrivateKey, error) {
	b, err := base64.StdEncoding.DecodeString(s)
	defer wipe(b)
	if err != nil {
		return nil, errors.New("the stored key is not base64")
	}
	p, _ := pem.Decode(b)
	if p == nil {
		return nil, errors.New("the stored key is not a PEM key")
	}
	k, err := x509.ParsePKCS8PrivateKey(p.Bytes)
	if err != nil {
		return nil, errors.New("the stored key can't be read")
	}
	ek, ok := k.(*ecdsa.PrivateKey)
	if !ok {
		return nil, errors.New("the stored key is of another kind than nixlxc makes")
	}
	return ek, nil
}

// sha256Of: a certificate's fingerprint, as devices show it.
func sha256Of(c *x509.Certificate) string {
	s := sha256.Sum256(c.Raw)
	return fpString(s[:])
}

// checkCA: the two public certificates belong together and to the domain.
func checkCA(root, inter *x509.Certificate, domain string, now time.Time) error {
	if len(root.PermittedDNSDomains) != 1 || root.PermittedDNSDomains[0] != domain {
		return fmt.Errorf("the root certificate is for %v, but the domain is %s", root.PermittedDNSDomains, domain)
	}
	if err := root.CheckSignatureFrom(root); err != nil {
		return errors.New("the root certificate is damaged")
	}
	if err := inter.CheckSignatureFrom(root); err != nil {
		return errors.New("the intermediate certificate was not signed by this root")
	}
	if now.After(root.NotAfter) {
		return errors.New("the root certificate has expired")
	}
	if now.After(inter.NotAfter) {
		return errors.New("the intermediate certificate has expired")
	}
	return nil
}

// storeKey saves a key as the only field of the template's item and checks
// that it reads back.
func storeKey(p *PassSession, t *Template, k *ecdsa.PrivateKey) error {
	v, err := encodeKey(k)
	if err != nil {
		return err
	}
	cur, err := auditItem(p, t)
	if err != nil {
		return err
	}
	if cur.state == stDuplicate {
		return fmt.Errorf("several items in Proton Pass are called %s. Delete the extras first; nothing was changed", t.Ref())
	}
	return storeItem(p, cur, map[string]string{t.Fields[0].Name: v})
}
