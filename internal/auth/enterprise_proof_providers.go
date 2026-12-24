// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package auth

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/larksuite/cli/errs"
	extcred "github.com/larksuite/cli/extension/credential"
	"github.com/larksuite/cli/internal/dpop"
	"github.com/larksuite/cli/internal/errclass"
	"github.com/larksuite/cli/internal/keysigner"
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

// A consulted policy must still permit the stored identity when the token
// is re-read under the storage lock.
func (p TerminalPolicy) needsNewGrant(stored *StoredUAToken) bool {
	if !p.Known() {
		return false
	}
	if p.Disabled() {
		return stored.TokenType == StoredTokenTypeDPoP && dpop.IsEnterpriseProvider(stored.DPoPProvider)
	}
	return stored.TokenType != StoredTokenTypeDPoP || !slices.ContainsFunc(p.candidates, stored.matchesProofProvider)
}

func (p TerminalPolicy) deviceCertCandidate() (ProofProviderConfig, error) {
	for _, c := range p.candidates {
		if c.Name == dpop.DeviceCertProviderName {
			return c, nil
		}
	}
	return ProofProviderConfig{}, errs.NewAuthenticationError(errs.SubtypeDPoPProofFailed, "the current Terminal configuration does not allow device certificates")
}

// pollGrant preserves the proof scheme chosen when the device code was issued.
func (p TerminalPolicy) pollGrant(ctx context.Context, grant DeviceAuthResponse, warnings io.Writer, attempt func(ProofProviderConfig) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.state == policyUnavailable {
		return p.Grant(ctx, warnings, attempt)
	}
	switch grant.ProofProvider {
	case dpop.AuthHelperProviderName:
		helper, err := p.boundAuthHelper(grant.AuthHelperEndpoint)
		if err != nil {
			return err
		}
		return attempt(helper)
	case dpop.DeviceCertProviderName:
		if p.state != policyEnforced {
			return attempt(ProofProviderConfig{})
		}
		cert, err := p.deviceCertCandidate()
		if err != nil {
			return err
		}
		return attempt(cert)
	case "":
		if grant.DeviceCode != "" {
			return attempt(ProofProviderConfig{})
		}
	}
	return p.Grant(ctx, warnings, attempt)
}

// bindingConfig restores the stored identity with the current policy's operational
// parameters, or its saved parameters when Terminal wasn't queried.
func (p TerminalPolicy) bindingConfig(stored *StoredUAToken) (ProofProviderConfig, error) {
	if !p.Known() {
		if c, ok := stored.storedProofProviderConfig(); ok {
			return c, nil
		}
	}
	switch stored.DPoPProvider {
	case dpop.AuthHelperProviderName:
		return p.boundAuthHelper(stored.AuthHelperEndpoint)
	case dpop.DeviceCertProviderName:
		return p.deviceCertCandidate()
	}
	return ProofProviderConfig{Name: stored.DPoPProvider}, nil
}

// RestoreBinding restores the stored signer using the current policy when known.
func (p TerminalPolicy) RestoreBinding(ctx context.Context, stored *StoredUAToken, store *dpop.KeyStore) (*dpop.Binding, error) {
	if stored == nil || stored.TokenType == StoredTokenTypeBearer || stored.TokenType == "" {
		return nil, nil
	}
	config, err := p.bindingConfig(stored)
	if err != nil {
		return nil, err
	}
	return stored.restoreDPoPBinding(ctx, store, config)
}

// probeEnterpriseCandidate checks availability without issuing a proof or grant.
func probeEnterpriseCandidate(ctx context.Context, candidate ProofProviderConfig) error {
	switch candidate.Name {
	case dpop.AuthHelperProviderName:
		return dpop.AuthHelperGrantError(candidate.AuthHelper.Heartbeat(ctx))
	case dpop.DeviceCertProviderName:
		return dpop.ProbeDeviceCertificate(ctx, candidate.DeviceCertSelector)
	default:
		return nil
	}
}

func (p TerminalPolicy) tryRefreshProviders(ctx context.Context, stored *StoredUAToken, forceRefresh bool, warnings io.Writer, attempt func(ProofProviderConfig) error) error {
	canReuse := !forceRefresh && TokenStatus(stored) == "valid"
	if stored.RefreshToken == "" && p.state == policyEnforced && canReuse && stored.DPoPProvider == dpop.AuthHelperProviderName {
		// Without a new grant, a different endpoint cannot replace the bound helper.
		if _, err := p.boundAuthHelper(stored.AuthHelperEndpoint); err != nil {
			return err
		}
	}
	if len(p.candidates) > 0 || (p.state == policyUnavailable && !canReuse) {
		return p.Grant(ctx, warnings, func(candidate ProofProviderConfig) error {
			sameBinding := stored.matchesProofProvider(candidate)
			if (canReuse && sameBinding) || (stored.RefreshToken == "" && !sameBinding) {
				if err := probeEnterpriseCandidate(ctx, candidate); err != nil {
					return err
				}
			}
			return attempt(candidate)
		})
	}
	var config ProofProviderConfig
	if !p.Known() {
		config, _ = stored.storedProofProviderConfig()
	}
	return attempt(config)
}

// Grant uses the first candidate in Terminal policy order that can produce the
// requested proof. Only a dpop.GrantProviderUnavailable failure moves the grant
// to another provider. Without a usable candidate, the grant falls back once
// to ordinary application authentication.
func (p TerminalPolicy) Grant(ctx context.Context, warnings io.Writer, attempt func(ProofProviderConfig) error) error {
	_, err := p.GrantWithFallback(ctx, warnings, attempt)
	return err
}

// GrantFallback is safe to carry across device login invocations. Store only the
// reason, never the provider error, which may contain local paths or credentials.
type GrantFallback string

const (
	fallbackTerminalLookup    GrantFallback = "terminal_lookup"
	fallbackHelperMissing     GrantFallback = "helper_missing"
	fallbackHelperUnreachable GrantFallback = "helper_unreachable"
	fallbackDeviceCertificate GrantFallback = "device_certificate"
)

// GrantWithFallback also reports why an ordinary grant was used so a later
// device-code exchange or setup probe can explain a policy rejection.
func (p TerminalPolicy) GrantWithFallback(ctx context.Context, warnings io.Writer, attempt func(ProofProviderConfig) error) (GrantFallback, error) {
	var last error
	var helperUnavailable error
	// Report each fallback decision without exposing IPC paths or certificate details.
	var reasons []string
	var hints strings.Builder
	var sandboxHint string
	for _, c := range p.candidates {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if !dpop.IsEnterpriseProvider(c.Name) {
			return "", errs.NewConfigError(errs.SubtypeInvalidConfig, "unknown enterprise proof provider %q", c.Name)
		}
		if c.Name == dpop.AuthHelperProviderName && c.AuthHelper.Endpoint == "" {
			last = dpop.ProviderUnavailable(helperEndpointMissing())
			reasons = append(reasons, "auth-helper has no IPC endpoint for this platform")
			if hint := c.WarningHint(); hint != "" {
				hints.WriteString(" " + c.Name + ": " + hint)
			}
			continue
		}
		if warnings != nil && len(reasons) > 0 {
			fmt.Fprintf(warnings, "[lark-cli] [WARN] %s. Trying %s for enterprise authentication.%s%s\n", strings.Join(reasons, ". "), c.Name, hints.String(), sandboxHint)
			reasons, sandboxHint = nil, ""
			hints.Reset()
		}
		err := attempt(c)
		if dpop.GrantStageOf(err) != dpop.GrantProviderUnavailable || ctx.Err() != nil {
			return "", err
		}
		if hint := c.WarningHint(); hint != "" {
			hints.WriteString(" " + c.Name + ": " + hint)
		} else if !errors.Is(err, keysigner.ErrDeviceCertSelector) {
			sandboxHint = " If sandbox restrictions block access to Auth-Helper or the OS certificate store, run future commands outside the sandbox."
		}
		switch {
		case errors.Is(err, authhelper.ErrEndpointUnavailable):
			helperUnavailable = err
			reasons = append(reasons, "auth-helper IPC endpoint is unreachable")
		case errors.Is(err, keysigner.ErrDeviceCertNotFound):
			reasons = append(reasons, "device-cert found no matching certificate")
		case errors.Is(err, keysigner.ErrDeviceCertSigning):
			reasons = append(reasons, "device-cert signing failed")
		default:
			reasons = append(reasons, c.Name+" is unavailable")
		}
		last = err
	}
	if helperUnavailable != nil {
		last = helperUnavailable
	}
	if last != nil && warnings != nil {
		fmt.Fprintf(warnings, "[lark-cli] [WARN] enterprise proof unavailable (%s). Trying ordinary application authentication.%s%s\n", strings.Join(reasons, ", "), hints.String(), sandboxHint)
	}
	var fallback GrantFallback
	switch {
	case helperUnavailable != nil:
		fallback = fallbackHelperUnreachable
	case errors.Is(last, authhelper.ErrProofFailed):
		fallback = fallbackHelperMissing
	case last != nil:
		fallback = fallbackDeviceCertificate
	case p.lookupErr != nil:
		fallback = fallbackTerminalLookup
		last = p.lookupErr
	}
	return fallback, fallback.withPolicyHint(attempt(ProofProviderConfig{}), last)
}

// WithPolicyHint preserves the upstream decision and never renders arbitrary
// content from a device login cache entry.
func (f GrantFallback) WithPolicyHint(err error) error {
	return f.withPolicyHint(err, nil)
}

// The original grant can report the provider's diagnostic and recovery hint.
// Later stages only know the cached reason and must not replace that detail.
func (f GrantFallback) withPolicyHint(err, cause error) error {
	if f == "" || err == nil {
		return err
	}
	problem, ok := errs.ProblemOf(err)
	if !ok || problem.Category != errs.CategoryPolicy {
		return err
	}
	// Only an enterprise enforcement response at a later step can be
	// attributed to the previous grant. Keep direct grant diagnostics intact.
	if cause == nil && problem.Code != 21001 && !errclass.IsTokenReissueCode(problem.Code) {
		return err
	}
	prefix := "configured enterprise proof provider was unavailable locally"
	var detail string
	switch f {
	case fallbackTerminalLookup:
		prefix = "Terminal configuration lookup failed"
	case fallbackHelperMissing:
		detail = "Auth-Helper has no IPC endpoint for this platform"
	case fallbackHelperUnreachable:
		detail = "Auth-Helper IPC endpoint was unreachable"
	case fallbackDeviceCertificate:
		detail = "device certificate unavailable"
	default:
		return err
	}
	if strings.Contains(problem.Hint, prefix) {
		return err
	}
	cloned, ok := recovery.CloneTyped(err)
	if !ok {
		return err
	}
	problem, _ = errs.ProblemOf(cloned)
	if problem.Hint != "" {
		problem.Hint += "; "
	}
	problem.Hint += prefix
	if cause != nil {
		detail = enterpriseUnavailableSummary(cause)
	}
	if detail != "" {
		problem.Hint += " (" + detail + ")"
	}
	return cloned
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
