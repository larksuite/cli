// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package auth

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/larksuite/cli/errs"
	extcred "github.com/larksuite/cli/extension/credential"
	"github.com/larksuite/cli/internal/core"
	"github.com/larksuite/cli/internal/dpop"
	"github.com/larksuite/cli/internal/keylesshelper"
	"github.com/larksuite/cli/internal/keysigner"
	"github.com/larksuite/cli/internal/keysigner/authhelper"
)

type ClientAssertionRequest struct {
	ClientID       string
	CredentialType extcred.TokenType
	Audience       string
	DPoPKey        *dpop.Key
}

// ClientAssertionProvider adds the assertion or requests a pair to be signed at send time.
type ClientAssertionProvider interface {
	Name() string
	PrepareClientAssertion(ctx context.Context, form url.Values, request ClientAssertionRequest) (paired bool, err error)
}

type LocalAssertionProvider struct {
	Signer   keysigner.Signer
	KeyLabel string
}

func (*LocalAssertionProvider) Name() string { return dpop.LocalKeyProviderName }

func (p *LocalAssertionProvider) PrepareClientAssertion(ctx context.Context, form url.Values, request ClientAssertionRequest) (bool, error) {
	if p.Signer == nil {
		return false, fmt.Errorf("%s requires a key signer, but none is available on this build", core.AuthMethodPrivateKeyJWTLocalKeyPair)
	}
	var assertion string
	var err error
	// Imported PEM keys have no managed lifecycle or shared native keychain.
	if file, ok := p.Signer.(*keylesshelper.FileSigner); ok {
		assertion, err = file.SignClientAssertion(ctx, keysigner.KeyRef{Label: p.KeyLabel}, request.ClientID, request.Audience, time.Now())
	} else {
		assertion, err = keylesshelper.SignClientAssertionContext(ctx, p.Signer, p.KeyLabel, request.ClientID, request.Audience, time.Now())
	}
	if _, typed := errs.ProblemOf(err); !typed && errors.Is(err, keysigner.ErrKeyNotFound) {
		err = errs.NewAuthenticationError(errs.SubtypeSigningKeyMissing,
			"application signing key is missing; cannot authenticate with private-key JWT").
			WithHint("run `lark-cli config init --private-key-jwt` in a terminal, choose the existing-app option, and enter app ID %s to re-register its signing key", request.ClientID).
			WithCause(err)
	}
	if err != nil {
		return false, err
	}
	form.Set("client_assertion", assertion)
	return false, nil
}

type AuthHelperAssertionProvider struct{ authhelper.IPCClient }

func (*AuthHelperAssertionProvider) Name() string { return dpop.AuthHelperProviderName }

func (p *AuthHelperAssertionProvider) PrepareClientAssertion(_ context.Context, _ url.Values, request ClientAssertionRequest) (bool, error) {
	identity := authhelper.Identity{ClientID: request.ClientID, CredentialType: request.CredentialType}
	if !request.DPoPKey.UsesAuthHelper(p.Endpoint, identity) {
		return false, errs.NewConfigError(errs.SubtypeInvalidConfig, "Auth-Helper can issue a client assertion only with a DPoP proof from the same helper")
	}
	return true, nil
}
