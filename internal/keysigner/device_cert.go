// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package keysigner

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"errors"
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

type deviceCertScan struct {
	selector   DeviceCertSelector
	proof      *deviceCertProof
	publicOnly bool
	exactDER   []byte
	seen       map[[sha256.Size]byte]bool
	certs      []*x509.Certificate
	failures   []error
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
