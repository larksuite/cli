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
	"github.com/larksuite/cli/internal/keysigner"
	"github.com/larksuite/cli/internal/keysigner/authhelper"
	"github.com/larksuite/cli/internal/recovery"
)

// ProofProviderConfigList holds the app's enterprise proof configurations in Terminal policy order.
type ProofProviderConfigList []ProofProviderConfig

// ProofProviderConfig selects the DPoP signer and, for Auth-Helper, the client assertion signer.
type ProofProviderConfig struct {
	Name               string
	DeviceCertSelector keysigner.DeviceCertSelector
	AuthHelper         authhelper.IPCClient
}

func (c ClientAuth) WithProofProvider(p ProofProviderConfig) ClientAuth {
	if p.Name == dpop.AuthHelperProviderName {
		c.AssertionProvider = &AuthHelperAssertionProvider{IPCClient: p.AuthHelper}
	}
	return c
}

// ResolveDPoPProvider binds the selected signer to the grant. The zero value uses the local key store.
func (p ProofProviderConfig) ResolveDPoPProvider(store *dpop.KeyStore, clientID string, credentialType extcred.TokenType) (dpop.DPoPProofProvider, error) {
	switch p.Name {
	case "", dpop.LocalKeyProviderName:
		return dpop.NewLocalKeyProvider(store), nil
	case dpop.AuthHelperProviderName:
		return dpop.NewAuthHelperProvider(p.AuthHelper, authhelper.Identity{ClientID: clientID, CredentialType: credentialType}), nil
	case dpop.DeviceCertProviderName:
		return dpop.NewDeviceCertProvider(p.DeviceCertSelector), nil
	default:
		return nil, errs.NewConfigError(errs.SubtypeInvalidConfig, "%s: %q", dpop.ErrUnknownProofProvider, p.Name).WithCause(dpop.ErrUnknownProofProvider)
	}
}

// ErrGrantAttempted prevents retrying a grant with another provider after an OAuth request.
var ErrGrantAttempted = errors.New("token grant was already attempted")

// RequeryAfterHelperFailure selects a replacement grant from the latest Terminal policy.
// An empty list allows ordinary authentication. A skipped lookup does not.
func RequeryAfterHelperFailure(ctx context.Context, httpClient *http.Client, brand core.LarkBrand, ca ClientAuth, failure error, warnings io.Writer) (ProofProviderConfigList, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !errors.Is(failure, authhelper.ErrEndpointUnavailable) || errors.Is(failure, ErrGrantAttempted) {
		return nil, failure
	}
	providers, err := FetchTerminalConfig(ctx, httpClient, brand, ca)
	if p, ok := errs.ProblemOf(err); ok && p.Category == errs.CategoryInternal && p.Subtype == errs.SubtypeInvalidResponse {
		// A malformed policy cannot replace the bound Helper; report the Helper failure.
		if warnings != nil {
			fmt.Fprintf(warnings, "[lark-cli] [WARN] %s\n", p.Message)
		}
		return nil, failure
	}
	if err != nil {
		return nil, err
	}
	if providers != nil && len(providers) == 0 {
		return providers, nil
	}
	alternatives := slices.DeleteFunc(providers, func(p ProofProviderConfig) bool { return p.Name != dpop.DeviceCertProviderName })
	if len(alternatives) == 0 {
		return nil, failure
	}
	return alternatives, nil
}

func (c ProofProviderConfigList) boundAuthHelper(endpoint string) (ProofProviderConfig, error) {
	for _, p := range c {
		if p.Name == dpop.AuthHelperProviderName && authhelper.SameEndpoint(p.AuthHelper.Endpoint, endpoint) {
			return p, nil
		}
	}
	if endpoint == "" {
		err := authhelper.ProofError(errs.SubtypeDPoPProofFailed, errors.New("Auth-Helper has no IPC endpoint for this platform"))
		if problem, ok := errs.ProblemOf(err); ok {
			problem.Hint = "Auth-Helper has no IPC endpoint configured for this platform in Terminal; use a supported platform or contact your administrator"
		}
		return ProofProviderConfig{}, err
	}
	return ProofProviderConfig{}, recovery.Attach(
		authhelper.ProofError(errs.SubtypeDPoPProofFailed, errors.New("the bound Auth-Helper endpoint is missing from the current Terminal configuration")),
		dpopReauthorizationHint("run `lark-cli auth login` to re-authorize under the current Terminal configuration"),
	)
}

// RestoreBinding tries only candidates for the provider recorded on this UAT.
// When c is nil (no Terminal lookup was performed for this call), it restores
// directly from the provider parameters persisted on stored.
func (c ProofProviderConfigList) RestoreBinding(ctx context.Context, stored *StoredUAToken, store *dpop.KeyStore) (*dpop.Binding, error) {
	if c == nil && stored != nil && stored.TokenType == StoredTokenTypeDPoP {
		if p, ok := stored.storedProofProviderConfig(); ok {
			return stored.restoreDPoPBinding(ctx, store, p)
		}
	}
	if stored != nil && stored.TokenType == StoredTokenTypeDPoP && stored.DPoPProvider == dpop.AuthHelperProviderName {
		p, err := c.boundAuthHelper(stored.AuthHelperEndpoint)
		if err != nil {
			return nil, err
		}
		return stored.restoreDPoPBinding(ctx, store, p)
	}
	var last error
	for _, p := range c {
		if p.Name != stored.DPoPProvider {
			continue
		}
		binding, err := stored.restoreDPoPBinding(ctx, store, p)
		if err == nil || ctx.Err() != nil || errors.Is(err, dpop.ErrBindingMismatch) {
			return binding, err
		}
		last = err
	}
	if last != nil {
		return nil, last
	}
	return stored.restoreDPoPBinding(ctx, store, ProofProviderConfig{})
}

// Try uses the first candidate in Terminal policy order that can produce the requested proof.
// Only failures before the OAuth request was sent may move the grant to another provider.
func (c ProofProviderConfigList) Try(ctx context.Context, preferred string, required bool, warnings io.Writer, requery func(error) (ProofProviderConfigList, error), attempt func(ProofProviderConfig) error) error {
	var last, helperUnavailable error
	for _, p := range c {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !dpop.IsEnterpriseProvider(p.Name) {
			return errs.NewConfigError(errs.SubtypeInvalidConfig, "unknown enterprise proof provider %q", p.Name)
		}
		if p.Name == dpop.AuthHelperProviderName && p.AuthHelper.Endpoint == "" {
			last = errs.NewAuthenticationError(errs.SubtypeDPoPProofFailed, "Auth-Helper has no IPC endpoint for this platform").
				WithCause(dpop.ErrProofUnavailable).
				WithHint("Auth-Helper has no IPC endpoint configured for this platform in Terminal; use a supported platform or contact your administrator")
			continue
		}
		err := attempt(p)
		if !errors.Is(err, dpop.ErrProofUnavailable) || errors.Is(err, ErrGrantAttempted) || errors.Is(err, dpop.ErrBindingMismatch) || ctx.Err() != nil {
			return err
		}
		if errors.Is(err, authhelper.ErrEndpointUnavailable) {
			helperUnavailable = err
		}
		last = err
	}
	if helperUnavailable != nil && preferred == dpop.AuthHelperProviderName && requery != nil &&
		!slices.ContainsFunc(c, func(p ProofProviderConfig) bool { return p.Name == dpop.DeviceCertProviderName }) {
		alternatives, queryErr := requery(helperUnavailable)
		if queryErr != nil {
			return queryErr
		}
		return alternatives.Try(ctx, "", len(alternatives) > 0, warnings, nil, attempt)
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

// Only the successfully used method is cached. Endpoints and selectors come from the current policy.
func (c ProofProviderConfigList) Preferred(brand core.LarkBrand, appID string) (string, error) {
	// An empty server policy explicitly allows ordinary application authentication.
	if len(c) == 0 {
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

func RememberProofMethod(brand core.LarkBrand, appID, name string) error {
	if !dpop.IsEnterpriseProvider(name) {
		return nil
	}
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
