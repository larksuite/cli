// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

//go:build darwin || windows

package keysigner

import (
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"slices"
)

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
	if !s.selector.matches(cert) {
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

// The OS handle stays live for this call only. Lookup-only calls skip signing.
func (proof *deviceCertProof) sign(cert *x509.Certificate, chainDER func() ([][]byte, error), sign func(string, []byte) ([]byte, error)) (err error) {
	if proof == nil {
		return nil
	}
	defer func() {
		if err != nil {
			err = fmt.Errorf("%w: %w", ErrDeviceCertSigning, err)
		}
	}()
	alg, err := deviceCertAlgorithm(cert)
	if err != nil {
		return err
	}
	jwk, err := PublicKeyJWK(cert.PublicKey)
	if err != nil {
		return err
	}
	chain, err := chainDER()
	if err != nil {
		return err
	}
	if len(chain) == 0 || !bytes.Equal(chain[0], cert.Raw) {
		return errors.New("device certificate chain does not start with the signing leaf")
	}
	child := cert
	for _, der := range chain[1:] {
		parent, err := x509.ParseCertificate(der)
		if err != nil {
			return err
		}
		if !bytes.Equal(child.RawIssuer, parent.RawSubject) {
			return errors.New("device certificate chain issuer mismatch")
		}
		if err := child.CheckSignatureFrom(parent); err != nil {
			return fmt.Errorf("device certificate chain signature: %w", err)
		}
		child = parent
	}
	// encoding/json encodes each DER []byte as standard (padded) Base64.
	proof.compact, err = proof.payload.Sign(DPoPHeader{Typ: "dpop+jwt", Alg: alg, JWK: jwk, X5C: chain}, func(input []byte) ([]byte, error) {
		return sign(alg, input)
	})
	return err
}
