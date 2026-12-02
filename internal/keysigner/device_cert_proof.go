// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package keysigner

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
)

var ErrDeviceCertSigning = errors.New("device certificate signing failed")

type deviceCertProof struct {
	payload CompactPayload
	compact string
}

// SignDeviceCertificate ranks matching leaves before opening a private key to sign.
func SignDeviceCertificate(ctx context.Context, selector DeviceCertSelector, payload json.RawMessage) (string, error) {
	encoded, err := NewCompactPayload(payload)
	if err != nil {
		return "", err
	}
	inventory := deviceCertScan{selector: selector, publicOnly: true}
	err = inventory.run(ctx)
	if len(inventory.certs) == 0 {
		return "", err
	}
	rankDeviceCertificates(ctx, inventory.certs, inventory.issuers)
	proof := deviceCertProof{payload: encoded}
	for _, cert := range inventory.certs {
		scan := deviceCertScan{selector: selector, proof: &proof, exactDER: cert.Raw}
		scanErr := scan.run(ctx)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		if proof.compact != "" {
			return proof.compact, nil
		}
		err = errors.Join(err, scanErr)
	}
	return "", err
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
	alg, err := AlgForKey(cert.PublicKey)
	if err != nil {
		return err
	}
	if alg != AlgES256 && alg != AlgRS256 {
		return fmt.Errorf("%w: device certificate uses %s", ErrUnsupportedAlgorithm, alg)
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
