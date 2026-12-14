// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package keysigner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
)

var (
	ErrDeviceCertSelector    = errors.New("device certificate lookup requires a nonblank issuer CN or SAN")
	ErrDeviceCertNotFound    = errors.New("no matching device certificate")
	ErrDeviceCertUnsupported = errors.New("system device certificate lookup is supported on macOS and Windows")
)

// DeviceCertSelector matches the issuing CA's CN and the leaf's subject alternative name.
// Multiple common names are alternatives. Each supplied condition must match.
type DeviceCertSelector struct {
	CommonNames []string `json:"commonNames"`
	CertSAN     string   `json:"certSAN"`
}

func (s DeviceCertSelector) matches(cert *x509.Certificate) bool {
	if cert.IsCA || (len(s.CommonNames) != 0 && !slices.Contains(s.CommonNames, cert.Issuer.CommonName)) {
		return false
	}
	if s.CertSAN == "" || slices.Contains(cert.DNSNames, s.CertSAN) || slices.Contains(cert.EmailAddresses, s.CertSAN) {
		return true
	}
	for _, uri := range cert.URIs {
		if uri.String() == s.CertSAN {
			return true
		}
	}
	if ip := net.ParseIP(s.CertSAN); ip != nil {
		return slices.ContainsFunc(cert.IPAddresses, ip.Equal)
	}
	return false
}

type deviceCertScan struct {
	selector   DeviceCertSelector
	proof      *deviceCertProof
	publicOnly bool
	exactDER   []byte
	issuers    []*x509.Certificate
	seen       map[[sha256.Size]byte]bool
	certs      []*x509.Certificate
	failures   []error
}

func (s *deviceCertScan) signed() bool {
	return s.proof != nil && s.proof.compact != ""
}

func deviceCertAlgorithm(cert *x509.Certificate) (string, error) {
	alg, err := AlgForKey(cert.PublicKey)
	if err != nil {
		return "", err
	}
	if alg != AlgES256 && alg != AlgRS256 {
		return "", fmt.Errorf("%w: device certificate uses %s", ErrUnsupportedAlgorithm, alg)
	}
	return alg, nil
}

// consider receives owned DER. The platform accesses a private-key handle only
// after filtering, and releases it before returning from useKey.
func (s *deviceCertScan) consider(der []byte, useKey func(*x509.Certificate) error) {
	if s.signed() || (s.exactDER != nil && !bytes.Equal(s.exactDER, der)) {
		return
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		s.failures = append(s.failures, fmt.Errorf("parse system certificate: %w", err))
		return
	}
	if s.publicOnly && cert.IsCA {
		s.issuers = append(s.issuers, cert)
		return
	}
	// A CA-only store can contribute issuers but never signing identities.
	if useKey == nil || !s.selector.matches(cert) {
		return
	}
	id := sha256.Sum256(der)
	if s.seen[id] {
		return
	}
	// Apply the same algorithm requirements to probes and signing inventory,
	// before opening a private key or committing a device login to this provider.
	if _, err := deviceCertAlgorithm(cert); err != nil {
		s.failures = append(s.failures, fmt.Errorf("%w: %w", ErrDeviceCertSigning, err))
		return
	}
	if !s.publicOnly {
		if err := useKey(cert); err != nil {
			s.failures = append(s.failures, err)
			return
		}
	}
	s.seen[id] = true
	s.certs = append(s.certs, cert)
}

// ReadDeviceCertificates returns matches with a supported signing algorithm and
// a private-key handle. A partial scan returns both its matches and errors.
func ReadDeviceCertificates(ctx context.Context, selector DeviceCertSelector) ([]*x509.Certificate, error) {
	scan := deviceCertScan{selector: selector}
	err := scan.run(ctx)
	return scan.certs, err
}

func (s *deviceCertScan) run(ctx context.Context) error {
	selector := s.selector
	if (len(selector.CommonNames) == 0 && selector.CertSAN == "") ||
		(selector.CertSAN != "" && strings.TrimSpace(selector.CertSAN) == "") ||
		slices.ContainsFunc(selector.CommonNames, func(s string) bool { return strings.TrimSpace(s) == "" }) {
		return ErrDeviceCertSelector
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.seen = make(map[[sha256.Size]byte]bool)
	err := scanDeviceCertificates(ctx, s)
	if ctxErr := ctx.Err(); ctxErr != nil {
		s.certs = nil
		return ctxErr
	}
	if err = errors.Join(append(s.failures, err)...); err == nil && len(s.certs) == 0 {
		err = ErrDeviceCertNotFound
	}
	return err
}
