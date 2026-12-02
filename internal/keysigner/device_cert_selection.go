// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package keysigner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"sort"
	"sync"
	"time"
)

// Revocation hints only order candidates. The server verifies the chosen certificate.
type revocationHint int

const (
	revocationGood revocationHint = iota
	revocationUnknown
	revocationRevoked
)

const (
	certificateCheckBudget  = 2 * time.Second
	certificateCheckWorkers = 4
)

// The inventory already applied the Terminal policy and deduplicated certificates by DER.
func rankDeviceCertificates(ctx context.Context, certs, issuers []*x509.Certificate) {
	if len(certs) < 2 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, certificateCheckBudget)
	defer cancel()
	now := time.Now()
	checker := newOCSPHintChecker(now)
	defer checker.client.CloseIdleConnections()
	type candidate struct {
		cert            *x509.Certificate
		current, usable bool
		hint            revocationHint
		fingerprint     [sha256.Size]byte
	}
	candidates := make([]candidate, len(certs))
	jobs := make(chan int, len(certs))
	for i, cert := range certs {
		current := !now.Before(cert.NotBefore) && now.Before(cert.NotAfter)
		alg, err := AlgForKey(cert.PublicKey)
		usable := current && err == nil && (alg == AlgES256 || alg == AlgRS256) &&
			(cert.KeyUsage == 0 || cert.KeyUsage&x509.KeyUsageDigitalSignature != 0)
		candidates[i] = candidate{cert: cert, current: current, usable: usable, hint: revocationUnknown, fingerprint: sha256.Sum256(cert.Raw)}
		if usable {
			jobs <- i
		}
	}
	close(jobs)
	var wg sync.WaitGroup
	for range min(len(jobs), certificateCheckWorkers) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				if ctx.Err() != nil {
					return
				}
				candidates[i].hint = checker.check(ctx, candidates[i].cert, issuers)
			}
		}()
	}
	wg.Wait()
	sort.Slice(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		if a.usable != b.usable {
			return a.usable
		}
		if a.current != b.current {
			return a.current
		}
		if a.hint != b.hint {
			return a.hint < b.hint
		}
		if !a.cert.NotBefore.Equal(b.cert.NotBefore) {
			return a.cert.NotBefore.After(b.cert.NotBefore)
		}
		if !a.cert.NotAfter.Equal(b.cert.NotAfter) {
			return a.cert.NotAfter.After(b.cert.NotAfter)
		}
		return bytes.Compare(a.fingerprint[:], b.fingerprint[:]) < 0
	})
	for i, candidate := range candidates {
		certs[i] = candidate.cert
	}
}
