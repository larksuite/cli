// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package dpop

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/larksuite/cli/errs"
	"github.com/larksuite/cli/internal/keysigner/authhelper"
)

// Transport signs access-token requests at the final request boundary. Place it
// inside retry transports so each attempt receives a fresh proof. Callers own
// destination policy and must clear DPoP headers and context whenever they
// remove Authorization; this transport does not restrict request origins.
type Transport struct {
	Base http.RoundTripper
}

func (t *Transport) BaseRoundTripper() http.RoundTripper {
	if t == nil || t.Base == nil {
		return http.DefaultTransport
	}
	return t.Base
}

func (t *Transport) WithBaseRoundTripper(base http.RoundTripper) http.RoundTripper {
	return &Transport{Base: base}
}

func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.Base
	if base == nil {
		base = http.DefaultTransport
	}
	request := req.Clone(req.Context())
	request.Header = req.Header.Clone()
	if endpoint, ok := tokenEndpointProofFromContext(request.Context()); ok {
		if err := endpoint.sign(request); err != nil {
			closeRequestBody(request)
			if endpoint.pair != nil || endpoint.key.ProofProviderName() == AuthHelperProviderName {
				return nil, err
			}
			hint := KeyStoreUnavailableHint
			if endpoint.key.ProofProviderName() == DeviceCertProviderName {
				hint = DeviceCertUnavailableHint
			}
			return nil, errs.NewAuthenticationError(errs.SubtypeDPoPProofFailed,
				"failed to generate Token Endpoint DPoP proof: %v", err).
				WithCause(err).
				WithHint("%s", hint)
		}
		return roundTripWithoutReplay(base, request)
	}
	binding := BindingFromContext(request.Context())
	if binding == nil {
		return base.RoundTrip(request)
	}

	authorization := strings.TrimSpace(request.Header.Get("Authorization"))
	parts := strings.SplitN(authorization, " ", 2)
	if len(parts) != 2 || (parts[0] != "Bearer" && parts[0] != Scheme) || parts[1] != binding.Token {
		closeRequestBody(request)
		return nil, errs.NewAuthenticationError(errs.SubtypeDPoPBindingMismatch,
			"DPoP token binding does not match the request authorization").
			WithHint("re-authorize the profile to replace the inconsistent token binding")
	}
	proof, err := binding.SignProof(request.Context(), request.Method, request.URL.String())
	if errors.Is(err, authhelper.ErrEndpointUnavailable) && binding.Key().ProofProviderName() == AuthHelperProviderName && binding.RecoverToken != nil {
		// The resource request has not been sent. Only a newly issued token may use the new signer.
		token, replacement, requestCtx, recoverErr := binding.RecoverToken(WithBinding(request.Context(), nil), err)
		if recoverErr != nil {
			closeRequestBody(request)
			return nil, recoverErr
		}
		if token == "" || token == binding.Token || (replacement != nil && replacement.Token != token) {
			closeRequestBody(request)
			return nil, errs.NewAuthenticationError(errs.SubtypeDPoPBindingMismatch, "replacement grant did not return a new access token with its matching binding").WithCause(ErrBindingMismatch)
		}
		request = request.WithContext(WithBinding(requestCtx, replacement))
		binding = replacement
		if binding == nil {
			request.Header.Set("Authorization", "Bearer "+token)
			request.Header.Del(ProofHeader)
			return roundTripWithoutReplay(base, request)
		}
		proof, err = binding.SignProof(request.Context(), request.Method, request.URL.String())
	}
	if err != nil {
		closeRequestBody(request)
		if binding.Key().ProofProviderName() == AuthHelperProviderName {
			return nil, err
		}
		hint := KeyAccessUnavailableHint
		if binding.Key().ProofProviderName() == DeviceCertProviderName {
			hint = DeviceCertUnavailableHint
		}
		return nil, errs.NewAuthenticationError(errs.SubtypeDPoPProofFailed,
			"failed to generate DPoP proof: %v", err).
			WithCause(err).
			WithHint("%s", hint)
	}
	request.Header.Set("Authorization", fmt.Sprintf("%s %s", Scheme, binding.Token))
	request.Header.Set(ProofHeader, proof)
	return roundTripWithoutReplay(base, request)
}

func closeRequestBody(request *http.Request) {
	if request.Body != nil {
		_ = request.Body.Close()
	}
}

func roundTripWithoutReplay(base http.RoundTripper, request *http.Request) (*http.Response, error) {
	// A signed request cannot be replayed by net/http: its proof is single-use.
	// Even bodyless requests need a non-replayable body to suppress transparent
	// HTTP/1 and HTTP/2 retries. The caller's original body and GetBody remain
	// intact so retries above this transport can obtain a fresh proof.
	request.GetBody = nil
	if request.Body == nil || request.Body == http.NoBody {
		request.Body = io.NopCloser(http.NoBody)
	}
	resp, err := base.RoundTrip(request)
	if resp != nil && resp.Request == nil {
		// Policy recovery needs the Authorization header after any Helper fallback.
		resp.Request = request
	}
	return resp, err
}
