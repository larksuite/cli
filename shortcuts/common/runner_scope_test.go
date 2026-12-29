// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package common

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/larksuite/cli/errs"
	extcred "github.com/larksuite/cli/extension/credential"
	"github.com/larksuite/cli/internal/cmdutil"
	"github.com/larksuite/cli/internal/core"
	"github.com/larksuite/cli/internal/credential"
	"github.com/larksuite/cli/internal/output"
)

type scopeCheckTokenResolver struct {
	result *credential.TokenResult
	err    error
}

func (r *scopeCheckTokenResolver) ResolveToken(ctx context.Context, req credential.TokenSpec) (*credential.TokenResult, error) {
	return r.result, r.err
}

// TestEnhancePermissionError_TypedPermissionErrorRouted pins typed routing:
// an *errs.PermissionError gets enhanced regardless of its Message text,
// decoupling this helper from canonical-message rewrites that would
// previously break the legacy keyword scan.
func TestEnhancePermissionError_TypedPermissionErrorRouted(t *testing.T) {
	scopes := []string{"drive:drive:read"}
	err := &errs.PermissionError{
		Problem: errs.Problem{
			Category: errs.CategoryAuthorization,
			Subtype:  errs.SubtypeMissingScope,
			Message:  "access denied: app cli_x has not applied for the required scope(s)",
		},
	}
	got := enhancePermissionError(err, scopes)
	var permErr *errs.PermissionError
	if !errors.As(got, &permErr) {
		t.Fatalf("expected *PermissionError, got %T", got)
	}
	if permErr.Hint != "" {
		t.Errorf("business helper populated presentation hint %q; want typed facts only", permErr.Hint)
	}
	if len(permErr.MissingScopes) != 1 || permErr.MissingScopes[0] != "drive:drive:read" {
		t.Errorf("MissingScopes = %v, want [drive:drive:read]", permErr.MissingScopes)
	}
}

// TestEnhancePermissionError_NonPermissionErrorsPassThrough pins that any
// error that is not an *errs.PermissionError is returned unchanged. Typed
// routing means the upstream message text never flips an unrelated error into
// the permission-enhancement path.
func TestEnhancePermissionError_NonPermissionErrorsPassThrough(t *testing.T) {
	scopes := []string{"contact:contact:read"}
	cases := []struct {
		name string
		err  error
	}{
		{"api error with permission keyword", errs.NewAPIError(errs.SubtypeUnknown, "Permission denied for resource")},
		{"api error with scope keyword", errs.NewAPIError(errs.SubtypeUnknown, "Insufficient scope for operation")},
		{"network error", errs.NewNetworkError(errs.SubtypeNetworkTransport, "request unauthorized by server")},
		{"plain error", fmt.Errorf("plain error")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := enhancePermissionError(tc.err, scopes)
			if got != tc.err {
				t.Errorf("expected original error returned, got %T: %v", got, got)
			}
		})
	}
}

// TestEnhancePermissionError_PermissionErrorGetsScopeFacts pins that business
// enrichment records machine facts and leaves presentation to the root.
func TestEnhancePermissionError_PermissionErrorGetsScopeFacts(t *testing.T) {
	scopes := []string{"calendar:calendar:read", "drive:drive:read"}
	err := &errs.PermissionError{
		Problem: errs.Problem{
			Category: errs.CategoryAuthorization,
			Subtype:  errs.SubtypeMissingScope,
			Message:  "no permission",
		},
	}
	got := enhancePermissionError(err, scopes)

	var permErr *errs.PermissionError
	if !errors.As(got, &permErr) {
		t.Fatalf("expected *errs.PermissionError, got %T: %v", got, got)
	}
	if permErr.Hint != "" {
		t.Fatalf("Hint = %q, want root presenter to own recovery", permErr.Hint)
	}
	if len(permErr.MissingScopes) != len(scopes) {
		t.Fatalf("MissingScopes = %v, want %v", permErr.MissingScopes, scopes)
	}
}

func TestCheckShortcutScopes_PropagatesContextCancellation(t *testing.T) {
	f := &cmdutil.Factory{
		Credential: credential.NewCredentialProvider(nil, nil, &scopeCheckTokenResolver{err: context.Canceled}, nil),
	}

	err := checkShortcutScopes(f, context.Background(), core.AsUser, &core.CliConfig{AppID: "app-1"}, []string{"im:message:read"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("checkShortcutScopes() error = %v, want context.Canceled", err)
	}
}

// TestCheckShortcutScopes_ReturnsTypedPermissionError pins that the local
// precheck — when it finds the issued token is missing required scopes —
// emits a typed *errs.PermissionError with Subtype MissingScope, the resolved
// Identity, and the deterministic MissingScopes set. AI/script consumers
// downstream rely on these structured fields instead of parsing hint prose.
// The root presenter turns these facts into build-local recovery.
func TestCheckShortcutScopes_ReturnsTypedPermissionError(t *testing.T) {
	f := &cmdutil.Factory{
		Credential: credential.NewCredentialProvider(nil, nil, &scopeCheckTokenResolver{
			result: &credential.TokenResult{Token: "t", Scopes: "im:message:read calendar:calendar:read"},
		}, nil),
	}

	required := []string{"im:message:read", "drive:drive:read", "docx:document:read"}
	err := checkShortcutScopes(f, context.Background(), core.AsUser, &core.CliConfig{AppID: "app-1"}, required)
	if err == nil {
		t.Fatal("expected error when token is missing required scopes, got nil")
	}

	var permErr *errs.PermissionError
	if !errors.As(err, &permErr) {
		t.Fatalf("expected *errs.PermissionError, got %T: %v", err, err)
	}
	if permErr.Category != errs.CategoryAuthorization {
		t.Errorf("Category = %q, want %q", permErr.Category, errs.CategoryAuthorization)
	}
	if permErr.Subtype != errs.SubtypeMissingScope {
		t.Errorf("Subtype = %q, want %q", permErr.Subtype, errs.SubtypeMissingScope)
	}
	if permErr.Identity != string(core.AsUser) {
		t.Errorf("Identity = %q, want %q", permErr.Identity, string(core.AsUser))
	}
	wantMissing := map[string]bool{"drive:drive:read": true, "docx:document:read": true}
	for _, m := range permErr.MissingScopes {
		if !wantMissing[m] {
			t.Errorf("unexpected MissingScopes entry %q (granted scopes should not appear)", m)
		}
		delete(wantMissing, m)
	}
	if len(wantMissing) != 0 {
		t.Errorf("MissingScopes %v did not include expected entries %v", permErr.MissingScopes, wantMissing)
	}
	if permErr.Hint != "" {
		t.Errorf("Hint = %q, want root presenter to own recovery", permErr.Hint)
	}
}

type scopeIdentityProvider struct {
	account  extcred.Account
	requests []extcred.TokenType
}

func (p *scopeIdentityProvider) Name() string { return "scope-test" }
func (p *scopeIdentityProvider) ResolveAccount(context.Context) (*extcred.Account, error) {
	return &p.account, nil
}
func (p *scopeIdentityProvider) ResolveToken(_ context.Context, req extcred.TokenSpec) (*extcred.Token, error) {
	p.requests = append(p.requests, req.Type)
	return &extcred.Token{Value: "test-token", Scopes: "base:table:read"}, nil
}

func TestShortcutMissingScopeIdentitySource(t *testing.T) {
	t.Setenv("LARKSUITE_CLI_CONFIG_DIR", t.TempDir())
	for _, tc := range []struct {
		name, flag string
		defaultAs  extcred.Identity
		supported  extcred.IdentitySupport
		identity   string
		source     string
		token      extcred.TokenType
	}{
		{"signed-in user", "", "auto", extcred.SupportsAll, "user", "auto-detect", extcred.TokenTypeUAT},
		{"explicit bot", "bot", "user", extcred.SupportsAll, "bot", "--as", extcred.TokenTypeTAT},
		{"configured bot", "", "bot", extcred.SupportsAll, "bot", "default-as", extcred.TokenTypeTAT},
		{"auto overrides default", "auto", "bot", extcred.SupportsAll, "user", "auto-detect", extcred.TokenTypeUAT},
		{"strict mode", "auto", "user", extcred.SupportsBot, "bot", "strict-mode", extcred.TokenTypeTAT},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, out, _, _ := cmdutil.TestFactory(t, &core.CliConfig{AppID: "test-app"})
			provider := &scopeIdentityProvider{account: extcred.Account{
				AppID: "test-app", OpenID: "ou_test", DefaultAs: tc.defaultAs, SupportedIdentities: tc.supported,
			}}
			f.Credential = credential.NewCredentialProvider([]extcred.Provider{provider}, nil, nil, nil)
			parent := &cobra.Command{Use: "base", SilenceErrors: true, SilenceUsage: true}
			Shortcut{
				Service: "base", Command: "+form-detail", AuthTypes: []string{"user", "bot"},
				Scopes:  []string{"base:form:read"},
				Execute: func(context.Context, *RuntimeContext) error { return nil },
			}.Mount(parent, f)
			args := []string{"+form-detail", "--dry-run"}
			if tc.flag != "" {
				args = append(args, "--as", tc.flag)
			}
			parent.SetArgs(args)
			err := parent.Execute()
			var pe *errs.PermissionError
			if !errors.As(err, &pe) || pe.Subtype != errs.SubtypeMissingScope || output.ExitCodeOf(err) != output.ExitAuth {
				t.Fatalf("expected a missing scope error, got %v", err)
			}
			if pe.Identity != tc.identity || len(pe.MissingScopes) != 1 || pe.MissingScopes[0] != "base:form:read" || out.Len() != 0 {
				t.Fatalf("unexpected error: %+v, stdout=%q", pe, out)
			}
			if len(provider.requests) != 1 || provider.requests[0] != tc.token {
				t.Fatalf("token lookups = %v, want only %s", provider.requests, tc.token)
			}
			if !strings.Contains(pe.Message, tc.identity+" via "+tc.source) {
				t.Errorf("missing identity source in %q, want %s via %s", pe.Message, tc.identity, tc.source)
			}
		})
	}
}

func TestCheckShortcutScopes_IgnoresNonContextTokenErrors(t *testing.T) {
	f := &cmdutil.Factory{
		Credential: credential.NewCredentialProvider(nil, nil, &scopeCheckTokenResolver{err: errors.New("token cache unavailable")}, nil),
	}

	err := checkShortcutScopes(f, context.Background(), core.AsUser, &core.CliConfig{AppID: "app-1"}, []string{"im:message:read"})
	if err != nil {
		t.Fatalf("checkShortcutScopes() error = %v, want nil", err)
	}
}
