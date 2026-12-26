// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package auth

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/url"

	extcred "github.com/larksuite/cli/extension/credential"
	"github.com/larksuite/cli/internal/auth/jwt"
	"github.com/larksuite/cli/internal/core"
	"github.com/larksuite/cli/internal/dpop"
	"github.com/larksuite/cli/internal/keychain"
	"github.com/larksuite/cli/internal/keylesshelper"
	"github.com/larksuite/cli/internal/keysigner"
)

// ClientAuth describes how to authenticate the OAuth client at the token
// endpoint: with a client_secret (default) or a signed client_assertion.
type ClientAuth struct {
	AppID             string
	AppSecret         string
	AssertionProvider ClientAssertionProvider
}

// AssertionProviderName is empty for grants authenticated with a client secret.
func (c ClientAuth) AssertionProviderName() string {
	if c.AssertionProvider == nil {
		return ""
	}
	return c.AssertionProvider.Name()
}

// ResolveConfigSigner resolves the host-local credential signer required by cfg.
func ResolveConfigSigner(cfg *core.CliConfig, kc keychain.KeychainAccess) (keysigner.Signer, error) {
	if cfg == nil || cfg.AuthMethod != core.AuthMethodPrivateKeyJWTLocalKeyPair {
		return nil, nil
	}
	switch cfg.KeySource {
	case core.KeySourceTEE:
		return keylesshelper.ResolveSigner(cfg.KeyProvider, kc)
	case core.KeySourceFile:
		return &keylesshelper.FileSigner{}, nil
	default:
		return nil, fmt.Errorf("unsupported key source %q", cfg.KeySource)
	}
}

// ClientAuthFromConfig builds a ClientAuth from resolved config using the
// invocation-scoped signer selected by the caller.
func ClientAuthFromConfig(cfg *core.CliConfig, signer keysigner.Signer) ClientAuth {
	if cfg == nil {
		return ClientAuth{}
	}
	ca := ClientAuth{AppID: cfg.AppID, AppSecret: cfg.AppSecret}
	if cfg.AuthMethod == core.AuthMethodPrivateKeyJWTLocalKeyPair {
		ca.AssertionProvider = &LocalAssertionProvider{Signer: signer, KeyLabel: cfg.KeyLabel}
	}
	return ca
}

// ApplyTokenAuth prepares client authentication for a grant. A paired assertion is
// filled in alongside its DPoP header when the HTTP attempt is signed.
func (c ClientAuth) ApplyTokenAuth(ctx context.Context, form url.Values, audience string, credentialType extcred.TokenType, key *dpop.Key) (paired bool, err error) {
	if c.AssertionProvider == nil {
		form.Set("client_secret", c.AppSecret)
		return false, nil
	}
	request := ClientAssertionRequest{ClientID: c.AppID, Audience: audience, CredentialType: credentialType, DPoPKey: key}
	paired, err = c.AssertionProvider.PrepareClientAssertion(ctx, form, request)
	if err != nil {
		return false, err
	}
	form.Set("client_assertion_type", jwt.ClientAssertionType)
	return paired, nil
}

// PrepareFormTokenRequest preserves the grant fields when refreshing a pair on retry.
func PrepareFormTokenRequest(req *http.Request, key *dpop.Key, form url.Values, paired bool) (*http.Request, error) {
	var body dpop.AssertionBody
	if paired {
		body = func(assertion string) ([]byte, error) {
			values := maps.Clone(form)
			values.Set("client_assertion", assertion)
			return []byte(values.Encode()), nil
		}
	}
	return dpop.PrepareTokenRequest(req, key, dpop.TokenAcquire, body)
}
