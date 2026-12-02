// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package keysigner

import (
	"bytes"
	"context"
	"crypto"
	"crypto/sha1" // OCSP CertID identifier, not a signature or trust decision.
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/crypto/ocsp"
)

const (
	maxOCSPResponseBytes        = 64 * 1024
	ocspRequestTimeout          = 750 * time.Millisecond
	ocspClockSkew               = 5 * time.Minute
	ocspMaxAge                  = 24 * time.Hour
	ocspMaxAgeWithoutNextUpdate = time.Hour
)

type ocspHintChecker struct {
	client *http.Client
	now    time.Time
}

func newOCSPHintChecker(now time.Time) *ocspHintChecker {
	// Never send CLI credentials, cookies, client certificates or proxy credentials.
	transport := &http.Transport{DialContext: dialOCSP, TLSHandshakeTimeout: ocspRequestTimeout,
		IdleConnTimeout: time.Second, MaxIdleConns: certificateCheckWorkers}
	return &ocspHintChecker{
		now: now,
		client: &http.Client{Transport: transport, Timeout: ocspRequestTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
}

func ocspIPAllowed(ip net.IP) bool {
	// Private enterprise networks are allowed, but local/metadata endpoints are not.
	return ip != nil && !ip.IsLoopback() && !ip.IsUnspecified() && !ip.IsLinkLocalUnicast() && !ip.IsLinkLocalMulticast() && !ip.IsMulticast()
}

func ocspEndpointAllowed(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return false
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return false
	}
	if ip := net.ParseIP(host); ip != nil && !ocspIPAllowed(ip) {
		return false
	}
	return u.Port() == "" || (u.Scheme == "http" && u.Port() == "80") || (u.Scheme == "https" && u.Port() == "443")
}

func dialOCSP(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	var lastErr error
	for _, ip := range ips {
		if !ocspIPAllowed(ip.IP) {
			continue
		}
		// Pin the address checked above; do not resolve again during connect.
		conn, err := (&net.Dialer{}).DialContext(ctx, network, net.JoinHostPort(ip.IP.String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, errors.New("OCSP endpoint has no permitted address")
}

func certificateOCSPRequest(cert *x509.Certificate, all []*x509.Certificate) (*ocsp.Request, error) {
	for _, issuer := range all {
		if issuer != nil && bytes.Equal(cert.RawIssuer, issuer.RawSubject) && cert.CheckSignatureFrom(issuer) == nil {
			der, err := ocsp.CreateRequest(cert, issuer, nil)
			if err != nil {
				return nil, err
			}
			return ocsp.ParseRequest(der)
		}
	}
	// With no issuer, a 20-byte AKI may be the SHA-1 issuer public-key hash.
	// This is ONLY a heuristic for an unauthenticated ordering hint. AKI is not
	// guaranteed to use that construction; a mismatch simply stays Unknown.
	if len(cert.AuthorityKeyId) != sha1.Size {
		return nil, errors.New("no issuer or SHA-1-sized authority key identifier")
	}
	nameHash := sha1.Sum(cert.RawIssuer)
	return &ocsp.Request{HashAlgorithm: crypto.SHA1, IssuerNameHash: nameHash[:],
		IssuerKeyHash: cert.AuthorityKeyId, SerialNumber: cert.SerialNumber}, nil
}

func (c *ocspHintChecker) check(ctx context.Context, cert *x509.Certificate, all []*x509.Certificate) revocationHint {
	request, err := certificateOCSPRequest(cert, all)
	if err != nil {
		return revocationUnknown
	}
	der, err := request.Marshal()
	if err != nil {
		return revocationUnknown
	}
	for _, endpoint := range cert.OCSPServer[:min(2, len(cert.OCSPServer))] {
		if !ocspEndpointAllowed(endpoint) || ctx.Err() != nil {
			continue
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(der))
		if err != nil {
			continue
		}
		req.Header.Set("Content-Type", "application/ocsp-request")
		req.Header.Set("Accept", "application/ocsp-response")
		resp, err := c.client.Do(req)
		if err != nil {
			continue
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxOCSPResponseBytes+1))
		_ = resp.Body.Close()
		if readErr != nil || resp.StatusCode != http.StatusOK || len(body) > maxOCSPResponseBytes {
			continue
		}
		// nil issuer deliberately avoids requiring a trusted local CA chain.
		// The library can verify an embedded signature, but responder authorization
		// and chain/revocation validation remain exclusively the server's job.
		parsed, err := ocsp.ParseResponseForCert(body, cert, nil)
		if err != nil || !matchingOCSPCertID(parsed, request) || !c.fresh(parsed) {
			continue
		}
		switch parsed.Status {
		case ocsp.Good:
			return revocationGood
		case ocsp.Revoked:
			return revocationRevoked
		}
	}
	return revocationUnknown
}

func (c *ocspHintChecker) fresh(resp *ocsp.Response) bool {
	if resp.ThisUpdate.IsZero() || resp.ThisUpdate.After(c.now.Add(ocspClockSkew)) || resp.ProducedAt.After(c.now.Add(ocspClockSkew)) || c.now.Sub(resp.ThisUpdate) > ocspMaxAge {
		return false
	}
	if resp.NextUpdate.IsZero() {
		return c.now.Sub(resp.ThisUpdate) <= ocspMaxAgeWithoutNextUpdate
	}
	return resp.NextUpdate.After(resp.ThisUpdate) && c.now.Before(resp.NextUpdate)
}

// ParseResponseForCert matches serial only. Also correlate both issuer hashes
// and reject an absent/invalid certStatus CHOICE instead of implying Revoked.
func matchingOCSPCertID(resp *ocsp.Response, request *ocsp.Request) bool {
	type certID struct {
		Algorithm         pkix.AlgorithmIdentifier
		NameHash, KeyHash []byte
		Serial            *big.Int
	}
	var data struct {
		Version    int `asn1:"optional,default:0,explicit,tag:0"`
		Responder  asn1.RawValue
		ProducedAt time.Time `asn1:"generalized"`
		Responses  []struct {
			ID         certID
			Status     asn1.RawValue
			ThisUpdate time.Time        `asn1:"generalized"`
			NextUpdate time.Time        `asn1:"generalized,explicit,tag:0,optional"`
			Extensions []pkix.Extension `asn1:"explicit,tag:1,optional"`
		}
	}
	rest, err := asn1.Unmarshal(resp.TBSResponseData, &data)
	if err != nil || len(rest) != 0 || resp.IssuerHash != request.HashAlgorithm {
		return false
	}
	for _, single := range data.Responses {
		if single.ID.Serial == nil || single.ID.Serial.Cmp(request.SerialNumber) != 0 {
			continue
		}
		status := single.Status
		validStatus := status.Class == asn1.ClassContextSpecific && ((status.Tag == 0 || status.Tag == 2) && !status.IsCompound && len(status.Bytes) == 0 || status.Tag == 1 && status.IsCompound)
		return validStatus && bytes.Equal(single.ID.NameHash, request.IssuerNameHash) && bytes.Equal(single.ID.KeyHash, request.IssuerKeyHash)
	}
	return false
}
