// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package auth

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"slices"
	"strings"

	"github.com/larksuite/cli/errs"
	extcred "github.com/larksuite/cli/extension/credential"
	"github.com/larksuite/cli/internal/core"
	"github.com/larksuite/cli/internal/dpop"
	"github.com/larksuite/cli/internal/keysigner/authhelper"
	"github.com/larksuite/cli/internal/recovery"
)

// ProofProviderConfigList holds the app's enterprise proof configurations in Terminal policy order.
type ProofProviderConfigList []ProofProviderConfig

// ProofProviderConfig selects the DPoP signer and, for Auth-Helper, the client assertion signer.
type ProofProviderConfig = dpop.ProviderConfig

func (c ClientAuth) WithProofProvider(p ProofProviderConfig) ClientAuth {
	if p.Name == dpop.AuthHelperProviderName {
		c.AssertionProvider = &AuthHelperAssertionProvider{IPCClient: p.AuthHelper}
	}
	return c
}

// resolveDPoPProvider binds the selected signer to a grant for clientID.
func resolveDPoPProvider(p ProofProviderConfig, store *dpop.KeyStore, clientID string, credentialType extcred.TokenType) (dpop.DPoPProofProvider, error) {
	return dpop.NewProvider(p, store, authhelper.Identity{ClientID: clientID, CredentialType: credentialType})
}

// RequeryAfterHelperFailure selects a replacement grant from the latest Terminal policy
// after the bound Helper became unreachable before any grant was sent. A disabled
// policy allows ordinary authentication; a policy without a device certificate
// returns the Helper failure.
func RequeryAfterHelperFailure(ctx context.Context, httpClient *http.Client, brand core.LarkBrand, ca ClientAuth, failure error, warnings io.Writer) (TerminalPolicy, error) {
	if err := ctx.Err(); err != nil {
		return TerminalPolicy{}, err
	}
	if !errors.Is(failure, authhelper.ErrEndpointUnavailable) || dpop.GrantStageOf(failure) == dpop.GrantSent {
		return TerminalPolicy{}, failure
	}
	policy, err := FetchTerminalConfig(ctx, httpClient, brand, ca)
	if p, ok := errs.ProblemOf(err); ok && p.Category == errs.CategoryInternal && p.Subtype == errs.SubtypeInvalidResponse {
		// A malformed policy cannot replace the bound Helper; report the Helper failure.
		if warnings != nil {
			fmt.Fprintf(warnings, "[lark-cli] [WARN] %s\n", p.Message)
		}
		return TerminalPolicy{}, failure
	}
	if err != nil || policy.Disabled() {
		return policy, err
	}
	alternatives := slices.DeleteFunc(policy.Candidates(), func(p ProofProviderConfig) bool { return p.Name != dpop.DeviceCertProviderName })
	if len(alternatives) == 0 {
		return TerminalPolicy{}, failure
	}
	return NewTerminalPolicy(alternatives...), nil
}

// helperEndpointMissing reports a Terminal Auth-Helper candidate without an IPC
// endpoint for this platform.
func helperEndpointMissing() *errs.AuthenticationError {
	return errs.NewAuthenticationError(errs.SubtypeDPoPProofFailed, "Auth-Helper has no IPC endpoint for this platform").
		WithCause(errors.Join(authhelper.ErrProofFailed, errors.New("missing Auth-Helper endpoint"))).
		WithHint("Auth-Helper has no IPC endpoint configured for this platform in Terminal; use a supported platform or contact your administrator")
}

func (p TerminalPolicy) boundAuthHelper(endpoint string) (ProofProviderConfig, error) {
	for _, c := range p.candidates {
		if c.Name == dpop.AuthHelperProviderName && authhelper.SameEndpoint(c.AuthHelper.Endpoint, endpoint) {
			return c, nil
		}
	}
	if endpoint == "" {
		return ProofProviderConfig{}, helperEndpointMissing()
	}
	return ProofProviderConfig{}, recovery.Attach(
		authhelper.ProofError(errs.SubtypeDPoPProofFailed, errors.New("the bound Auth-Helper endpoint is missing from the current Terminal configuration")),
		dpopReauthorizationHint("run `lark-cli auth login` to re-authorize under the current Terminal configuration"),
	)
}

// bindingConfigs resolves the configurations that may restore a stored binding,
// in the single order every caller uses. The stored record owns the binding
// identity (provider and Auth-Helper endpoint). A Terminal policy consulted for
// this operation must permit that identity and supplies the current operational
// parameters (Helper timeouts, certificate selectors); without one, the stored
// parameters are used. Callers persist the parameters they use, so the record
// follows the latest policy.
func (p TerminalPolicy) bindingConfigs(stored *StoredUAToken) ([]ProofProviderConfig, error) {
	if !p.Known() {
		if c, ok := stored.storedProofProviderConfig(); ok {
			return []ProofProviderConfig{c}, nil
		}
	}
	switch stored.DPoPProvider {
	case dpop.AuthHelperProviderName:
		c, err := p.boundAuthHelper(stored.AuthHelperEndpoint)
		if err != nil {
			return nil, err
		}
		return []ProofProviderConfig{c}, nil
	case dpop.DeviceCertProviderName:
		var matching []ProofProviderConfig
		for _, c := range p.candidates {
			if c.Name == dpop.DeviceCertProviderName {
				matching = append(matching, c)
			}
		}
		if len(matching) > 0 {
			return matching, nil
		}
	}
	return []ProofProviderConfig{{Name: stored.DPoPProvider}}, nil
}

// RestoreBinding restores a stored DPoP binding with the first configuration
// from bindingConfigs that can sign for it.
func (p TerminalPolicy) RestoreBinding(ctx context.Context, stored *StoredUAToken, store *dpop.KeyStore) (*dpop.Binding, error) {
	configs, err := p.bindingConfigs(stored)
	if err != nil {
		return nil, err
	}
	for _, c := range configs {
		var binding *dpop.Binding
		binding, err = stored.restoreDPoPBinding(ctx, store, c)
		if err == nil || ctx.Err() != nil || errors.Is(err, dpop.ErrBindingMismatch) {
			return binding, err
		}
	}
	return nil, err
}

// Grant uses the first candidate in Terminal policy order that can produce the
// requested proof. Only a dpop.GrantProviderUnavailable failure moves the grant
// to another provider. Without a usable candidate, required stops; otherwise the
// grant falls back once to ordinary application authentication.
func (p TerminalPolicy) Grant(ctx context.Context, preferred string, required bool, warnings io.Writer, requery func(error) (TerminalPolicy, error), attempt func(ProofProviderConfig) error) error {
	var last, helperUnavailable error
	for _, c := range p.candidates {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !dpop.IsEnterpriseProvider(c.Name) {
			return errs.NewConfigError(errs.SubtypeInvalidConfig, "unknown enterprise proof provider %q", c.Name)
		}
		if c.Name == dpop.AuthHelperProviderName && c.AuthHelper.Endpoint == "" {
			last = dpop.ProviderUnavailable(helperEndpointMissing())
			continue
		}
		err := attempt(c)
		if dpop.GrantStageOf(err) != dpop.GrantProviderUnavailable || ctx.Err() != nil {
			return err
		}
		if errors.Is(err, authhelper.ErrEndpointUnavailable) {
			helperUnavailable = err
		}
		last = err
	}
	if helperUnavailable != nil && preferred == dpop.AuthHelperProviderName && requery != nil &&
		!slices.ContainsFunc(p.candidates, func(c ProofProviderConfig) bool { return c.Name == dpop.DeviceCertProviderName }) {
		alternatives, queryErr := requery(helperUnavailable)
		if queryErr != nil {
			return queryErr
		}
		return alternatives.Grant(ctx, "", !alternatives.Disabled(), warnings, nil, attempt)
	}
	if helperUnavailable != nil {
		last = helperUnavailable
	}
	if required {
		if last != nil {
			return last
		}
		return errs.NewAuthenticationError(errs.SubtypeDPoPProofFailed, "no enterprise proof provider is available for this request")
	}
	if last != nil && warnings != nil {
		fmt.Fprintf(warnings, "[lark-cli] enterprise proof unavailable (%s); trying application authentication\n", enterpriseUnavailableSummary(last))
	}
	err := attempt(ProofProviderConfig{})
	if last != nil {
		if problem, ok := errs.ProblemOf(err); ok && problem.Category == errs.CategoryPolicy {
			if cloned, ok := recovery.CloneTyped(err); ok {
				err = cloned
				problem, _ = errs.ProblemOf(err)
			}
			note := "configured enterprise proof was unavailable locally (" + enterpriseUnavailableSummary(last) + ")"
			if problem.Hint == "" {
				problem.Hint = note
			} else if !strings.Contains(problem.Hint, note) {
				problem.Hint += "; " + note
			}
		}
	}
	return err
}

func enterpriseUnavailableSummary(err error) string {
	if p, ok := errs.ProblemOf(err); ok {
		if p.Hint != "" {
			return p.Message + ". " + p.Hint
		}
		return p.Message
	}
	return err.Error()
}

// Preferred returns the app's last successful enterprise proof method when the
// policy still has enterprise candidates. Endpoints and selectors come from the policy.
func (p TerminalPolicy) Preferred(brand core.LarkBrand, appID string) (string, error) {
	if len(p.candidates) == 0 {
		return "", nil
	}
	config, err := core.LoadMultiAppConfig()
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, core.ErrEmptyAppList) {
		return "", nil
	}
	if err != nil {
		return "", errs.NewInternalError(errs.SubtypeStorage, "could not read the app's proof method").WithCause(err)
	}
	return config.PreferredProofProvider(brand, appID), nil
}

// CommitProofMethod records the outcome of a successful grant: an enterprise
// provider becomes the app's preference, and ordinary authentication under an
// explicitly disabled policy clears it. Every other outcome leaves it untouched.
func CommitProofMethod(brand core.LarkBrand, appID string, policy TerminalPolicy, provider string) error {
	if dpop.IsEnterpriseProvider(provider) {
		return rememberProofMethod(brand, appID, provider)
	}
	if policy.Disabled() {
		return ClearProofMethod(brand, appID)
	}
	return nil
}

func rememberProofMethod(brand core.LarkBrand, appID, name string) error {
	config, err := core.LoadMultiAppConfig()
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err == nil && config.SetPreferredProofProvider(brand, appID, name) {
		err = core.SaveMultiAppConfig(config)
	}
	if err != nil {
		return errs.NewInternalError(errs.SubtypeStorage, "could not store the app's proof method").WithCause(err)
	}
	return nil
}

// ClearProofMethod removes a cached enterprise proof preference after Terminal
// explicitly returns an empty candidate list.
func ClearProofMethod(brand core.LarkBrand, appID string) error {
	config, err := core.LoadMultiAppConfig()
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, core.ErrEmptyAppList) {
		return nil
	}
	if err == nil && config.ClearPreferredProofProvider(brand, appID) {
		err = core.SaveMultiAppConfig(config)
	}
	if err != nil {
		return errs.NewInternalError(errs.SubtypeStorage, "could not clear the app's proof method").WithCause(err)
	}
	return nil
}
