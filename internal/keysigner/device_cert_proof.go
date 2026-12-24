// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package keysigner

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"slices"
)

var ErrDeviceCertSigning = errors.New("device certificate signing failed")

type deviceCertProof struct {
	payload CompactPayload
	compact string
}

// SignDeviceCertificate signs only with the newest matching leaf.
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
	cert := newestDeviceCertificate(inventory.certs)
	proof := deviceCertProof{payload: encoded}
	scan := deviceCertScan{selector: selector, proof: &proof, exactDER: cert.Raw}
	scanErr := scan.run(ctx)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", ctxErr
	}
	if errors.Is(scanErr, ErrCleanupFailed) {
		return "", scanErr
	}
	if proof.compact == "" {
		return "", errors.Join(err, scanErr)
	}
	return proof.compact, nil
}

func newestDeviceCertificate(certs []*x509.Certificate) *x509.Certificate {
	return slices.MaxFunc(certs, func(a, b *x509.Certificate) int {
		return a.NotBefore.Compare(b.NotBefore)
	})
}
