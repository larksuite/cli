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

// GrantStage records how far a failed token grant progressed. It is the only
// signal that decides whether another proof provider may attempt the grant.
type GrantStage uint8

const (
	// GrantProviderUnavailable means the selected proof provider could not
	// produce a proof before any grant request: the next provider may be tried.
	GrantProviderUnavailable GrantStage = iota + 1
	// GrantSent means the grant may have reached the Token Endpoint: no other
	// provider may replay it.
	GrantSent
)

// GrantError classifies a failed grant attempt. The outermost stage wins.
type GrantError struct {
	Stage GrantStage
	Err   error
}

func (e *GrantError) Error() string { return e.Err.Error() }
func (e *GrantError) Unwrap() error { return e.Err }

// ProviderUnavailable marks err as a provider failure before any grant request.
func ProviderUnavailable(err error) error {
	if err == nil {
		return nil
	}
	return &GrantError{Stage: GrantProviderUnavailable, Err: err}
}

// MarkGrantSent records that err happened after the grant request was attempted.
func MarkGrantSent(err error) error {
	if err == nil {
		return nil
	}
	return &GrantError{Stage: GrantSent, Err: err}
}

// GrantStageOf returns the stage of the outermost GrantError in err, or zero.
func GrantStageOf(err error) GrantStage {
	var grant *GrantError
	if errors.As(err, &grant) {
		return grant.Stage
	}
	return 0
}

type TokenOperation string

const (
	TokenAcquire TokenOperation = "acquire"
	TokenRefresh TokenOperation = "refresh"
)

// AssertionBody encodes a grant with the client assertion returned alongside its DPoP proof.
type AssertionBody func(assertion string) ([]byte, error)

type pairedTokenRequest struct {
	body        AssertionBody
	method, url string
}

type preparedTokenProof struct {
	method, url, proof string
}

type tokenEndpointProof struct {
	pair      *pairedTokenRequest
	key       *Key
	operation TokenOperation
	prepared  atomic.Pointer[preparedTokenProof]
	signCtx   context.Context // Refresh context before the OAuth write trace.
}

// PrepareTokenRequest signs even when the HTTP client has no DPoP transport.
// A DPoP transport reuses that initial proof once, then re-signs any retry or URL rewrite.
func PrepareTokenRequest(req *http.Request, key *Key, operation TokenOperation, body AssertionBody) (*http.Request, error) {
	endpoint := &tokenEndpointProof{key: key, operation: operation}
	if operation == TokenRefresh {
		endpoint.signCtx = req.Context()
	}
	if body != nil {
		endpoint.pair = &pairedTokenRequest{body: body, method: req.Method, url: req.URL.String()}
	}
	req = req.WithContext(context.WithValue(req.Context(), tokenEndpointKeyContextKey{}, endpoint))
	if err := endpoint.sign(req); err != nil {
		// Only the initial preparation can authorize trying another provider.
		// The transport may re-sign after a request was already sent.
		if key != nil && key.handle != nil {
			err = key.handle.classifyGrantError(err)
		}
		return nil, err
	}
	endpoint.prepared.Store(&preparedTokenProof{
		method: req.Method,
		url:    req.URL.String(),
		proof:  req.Header.Get(ProofHeader),
	})
	return req, nil
}

func (p *tokenEndpointProof) sign(req *http.Request) error {
	if p.pair != nil && (req.Method != p.pair.method || req.Response != nil) {
		return authhelper.ProofError(errs.SubtypeClientAssertionFailed, errors.New("cannot forward paired token credentials to a different target"))
	}
	if prep := p.prepared.Swap(nil); prep != nil &&
		req.Response == nil &&
		req.Method == prep.method &&
		req.URL.String() == prep.url &&
		req.Header.Get(ProofHeader) == prep.proof {
		return nil
	}
	ctx := p.signCtx
	if ctx == nil {
		ctx = req.Context()
	} else if attempt := req.Context(); attempt.Done() != ctx.Done() {
		// Re-signing must also honor the HTTP attempt's timeout and cancellation.
		if err := attempt.Err(); err != nil {
			return err
		}
		var cancel context.CancelFunc
		if deadline, ok := attempt.Deadline(); ok {
			ctx, cancel = context.WithDeadline(ctx, deadline)
		} else {
			ctx, cancel = context.WithCancel(ctx)
		}
		defer cancel()
		stop := context.AfterFunc(attempt, cancel)
		defer stop()
	}
	if p.pair != nil {
		if err := p.signPair(ctx, req); err != nil {
			return p.key.authHelper().proofError(errs.SubtypeClientAssertionFailed, err)
		}
		return nil
	}
	proof, err := p.key.signProof(ctx, proofRequest{method: req.Method, url: req.URL.String(), tokenOperation: p.operation})
	if err != nil {
		return err
	}
	req.Header.Set(ProofHeader, proof)
	return nil
}

func (p *tokenEndpointProof) signPair(ctx context.Context, req *http.Request) error {
	helper := p.key.authHelper()
	if helper == nil {
		return errors.New("paired token credentials require an Auth-Helper key")
	}
	proofs, err := helper.tokenProofs(ctx, req.Method, req.URL.String(), p.operation)
	if err != nil {
		return err
	}
	payload, err := p.pair.body(proofs.ClientAssertionToken)
	if err != nil {
		return err
	}
	closeRequestBody(req)
	req.Body = io.NopCloser(bytes.NewReader(payload))
	req.ContentLength = int64(len(payload))
	// Redirects and transparent retries must not replay the client assertion. A retry above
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
	if key == nil {
		return context.WithValue(ctx, tokenEndpointKeyContextKey{}, (*tokenEndpointProof)(nil))
	}
	return context.WithValue(ctx, tokenEndpointKeyContextKey{}, &tokenEndpointProof{key: key, operation: TokenAcquire})
}

func tokenEndpointProofFromContext(ctx context.Context) (*tokenEndpointProof, bool) {
	p, ok := ctx.Value(tokenEndpointKeyContextKey{}).(*tokenEndpointProof)
	return p, ok && p != nil && p.key != nil
}
