// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package auth

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/larksuite/cli/errs"
	"github.com/larksuite/cli/internal/core"
	"github.com/larksuite/cli/internal/errclass"
	"github.com/larksuite/cli/internal/transport"
)

var _ transport.RoundTripperDecorator = (*SecurityPolicyTransport)(nil)

// AccessTokenHash identifies a grant during recovery without retaining its access token.
func AccessTokenHash(token string) string {
	if token == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// SecurityPolicyTransport is an http.RoundTripper that intercepts all responses
// and checks for security policy errors.
type SecurityPolicyTransport struct {
	Base http.RoundTripper
}

// base returns the underlying RoundTripper or http.DefaultTransport if nil.
func (t *SecurityPolicyTransport) base() http.RoundTripper {
	if t.Base != nil {
		return t.Base
	}
	return transport.Fallback()
}

func (t *SecurityPolicyTransport) BaseRoundTripper() http.RoundTripper {
	return t.base()
}

func (t *SecurityPolicyTransport) WithBaseRoundTripper(base http.RoundTripper) http.RoundTripper {
	cloned := *t
	cloned.Base = base
	return &cloned
}

// RoundTrip implements http.RoundTripper.
func (t *SecurityPolicyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base().RoundTrip(req)
	if err != nil {
		if resp != nil && resp.Body != nil {
			resp.Body.Close()
		}
		return nil, err
	}
	if resp == nil || resp.Body == nil {
		return resp, nil
	}

	// Only process JSON responses to avoid memory spikes on large files
	contentType := strings.ToLower(resp.Header.Get("Content-Type"))
	if !strings.Contains(contentType, "application/json") {
		return resp, nil
	}

	// Read up to 64KB of the body to check for security policy errors
	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		resp.Body.Close()
		return nil, fmt.Errorf("failed to read response body in security transport: %w", err)
	}

	// Restore the body so it can be read by the caller, preserving streaming capability
	resp.Body = struct {
		io.Reader
		io.Closer
	}{
		io.MultiReader(bytes.NewReader(bodyBytes), resp.Body),
		resp.Body,
	}

	// Try to parse it as JSON
	var result map[string]interface{}
	if err := json.Unmarshal(bodyBytes, &result); err != nil {
		return resp, nil
	}

	policyErr := t.tryHandleMCPResponse(result)
	if policyErr == nil {
		policyErr = errclass.BuildPolicyError(result)
	}
	if policyErr != nil {
		resp.Body.Close()
		source, _ := core.CredentialSourceFromContext(req.Context())
		var policy *errs.SecurityPolicyError
		if source == core.CredentialSourceLocal && errors.As(policyErr, &policy) &&
			core.IsPlatformEndpointURL(req.URL) && strings.HasPrefix(req.URL.Path, "/open-apis/") && req.Header.Get("Authorization") != "" {
			// DPoP recovery can replace the token before sending.
			sent := resp.Request
			if sent == nil {
				sent = req
			}
			scheme, token, _ := strings.Cut(sent.Header.Get("Authorization"), " ")
			if token != "" && (scheme == "Bearer" || scheme == "DPoP") {
				policy.RejectedTokenHash = AccessTokenHash(token)
			}
		}
		return nil, policyErr
	}

	return resp, nil
}

// tryHandleMCPResponse attempts to parse a JSON-RPC (MCP) formatted error
// response coming back from a remote server (this transport is installed on
// lark-cli's outbound HTTP client; the bodies it inspects are produced by the
// remote, not by lark-cli itself).
//
// Observed production shape from the MCP gateway — Lark code in the outer
// `error.code` slot, hint under `data.cli_hint`:
//
//	{"jsonrpc": "2.0", "id": 1,
//	 "error": {"code": 21000, "message": "...",
//	           "data": {"challenge_url": "...", "cli_hint": "..."}}}
//
// The parser also accepts a JSON-RPC-canonical shape (outer `error.code`
// carrying the JSON-RPC status like -32603, Lark code under `error.data.code`,
// hint under `data.hint`) so a future server-side migration to that layout
// would not silently drop policy detection. The Lark code is looked up in the
// central code registry; the hint key is read from `data.hint` first and
// falls back to `data.cli_hint`.
func (t *SecurityPolicyTransport) tryHandleMCPResponse(result map[string]interface{}) error {
	errMap, ok := result["error"].(map[string]interface{})
	if !ok {
		return nil
	}

	dataMap, _ := errMap["data"].(map[string]interface{})
	if dataMap == nil {
		return nil
	}

	// Try data.code first (shape B); fall back to outer error.code (shape A).
	code := getInt(dataMap, "code", 0)
	if code == 0 {
		code = getInt(errMap, "code", 0)
	}
	err := errclass.BuildPolicyError(map[string]any{
		"code": code, "log_id": result["log_id"], "error": errMap,
	})
	var policy *errs.SecurityPolicyError
	if errors.As(err, &policy) && (policy.ChallengeURL != "" || policy.Hint != "") {
		return policy
	}
	return nil
}
