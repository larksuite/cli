// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package dpop

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"sync/atomic"

	"github.com/larksuite/cli/errs"
	"github.com/larksuite/cli/internal/keysigner/authhelper"
)

// ErrProofUnavailable marks a failure before the token request was sent.
var ErrProofUnavailable = errors.New("could not obtain the requested proof")

type TokenOperation string

const (
	TokenAcquire TokenOperation = "acquire"
	TokenRefresh TokenOperation = "refresh"
)

// AssertionBody encodes a grant with the ASI returned alongside its DPoP proof.
type AssertionBody func(assertion string) ([]byte, error)

type pairedTokenRequest struct {
	body        AssertionBody
	method, url string
}

// Keep the eagerly obtained pair for the first send, including on a plain http.Client.
type preparedPairBody struct {
	io.ReadCloser
	proof string
	sent  atomic.Bool
}

type tokenEndpointProof struct {
	pair      *pairedTokenRequest
	key       *Key
	operation TokenOperation
}

// PrepareTokenRequest signs even when the HTTP client has no DPoP transport.
// A DPoP transport re-signs each network attempt using the same provider.
func PrepareTokenRequest(req *http.Request, key *Key, operation TokenOperation, body AssertionBody) (*http.Request, error) {
	endpoint := tokenEndpointProof{key: key, operation: operation}
	if body != nil {
		endpoint.pair = &pairedTokenRequest{body: body, method: req.Method, url: req.URL.String()}
	}
	req = req.WithContext(context.WithValue(req.Context(), tokenEndpointKeyContextKey{}, endpoint))
	if err := endpoint.sign(req); err != nil {
		if key.ProofProviderName() == DeviceCertProviderName || (key.ID() == "" && errors.Is(err, authhelper.ErrEndpointUnavailable)) {
			return nil, errors.Join(err, ErrProofUnavailable)
		}
		return nil, err
	}
	return req, nil
}

func (p tokenEndpointProof) sign(req *http.Request) error {
	if p.pair != nil {
		if err := p.signPair(req); err != nil {
			return authhelper.ProofError(errs.SubtypeClientAssertionFailed, err)
		}
		return nil
	}
	proof, err := p.key.signProof(req.Context(), proofRequest{method: req.Method, url: req.URL.String(), tokenOperation: p.operation})
	if err != nil {
		return err
	}
	req.Header.Set(ProofHeader, proof)
	return nil
}

func (p tokenEndpointProof) signPair(req *http.Request) error {
	// A transport extension may rewrite the destination before signing. HTTP
	// redirects start a separate request and must never reconstruct this grant.
	if req.Method != p.pair.method || req.Response != nil {
		return errors.New("cannot forward paired token credentials to a different target")
	}
	if body, ok := req.Body.(*preparedPairBody); ok && req.URL.String() == p.pair.url && body.proof == req.Header.Get(ProofHeader) && !body.sent.Swap(true) {
		return nil
	}
	helper := p.key.authHelper()
	if helper == nil {
		return errors.New("paired token credentials require an Auth-Helper key")
	}
	proofs, err := helper.tokenProofs(req.Context(), req.Method, req.URL.String(), p.operation)
	if err != nil {
		return err
	}
	payload, err := p.pair.body(proofs.ASIToken)
	if err != nil {
		return err
	}
	closeRequestBody(req)
	req.Body = &preparedPairBody{ReadCloser: io.NopCloser(bytes.NewReader(payload)), proof: proofs.Proof}
	req.ContentLength = int64(len(payload))
	// Redirects and transparent retries must not replay the ASI. A retry above
	// Transport can reconstruct the entire grant from the paired body encoder.
	req.GetBody = nil
	req.Header.Set(ProofHeader, proofs.Proof)
	return nil
}

type tokenEndpointKeyContextKey struct{}

// WithTokenEndpointKey marks an OAuth Token Endpoint request for proof
// generation at the network boundary. It carries signing capability only in
// memory and never serializes the private key.
func WithTokenEndpointKey(ctx context.Context, key *Key) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, tokenEndpointKeyContextKey{}, tokenEndpointProof{key: key, operation: TokenAcquire})
}

func tokenEndpointProofFromContext(ctx context.Context) (tokenEndpointProof, bool) {
	p, ok := ctx.Value(tokenEndpointKeyContextKey{}).(tokenEndpointProof)
	return p, ok && p.key != nil
}
