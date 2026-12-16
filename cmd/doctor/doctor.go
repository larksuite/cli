// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package doctor

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/larksuite/cli/errs"
	larkauth "github.com/larksuite/cli/internal/auth"
	"github.com/larksuite/cli/internal/build"
	"github.com/larksuite/cli/internal/cmdutil"
	"github.com/larksuite/cli/internal/core"
	"github.com/larksuite/cli/internal/envvars"
	"github.com/larksuite/cli/internal/identitydiag"
	"github.com/larksuite/cli/internal/keylesshelper"
	"github.com/larksuite/cli/internal/keysigner"
	"github.com/larksuite/cli/internal/output"
	"github.com/larksuite/cli/internal/recovery"
	"github.com/larksuite/cli/internal/transport"
	"github.com/larksuite/cli/internal/update"
	"github.com/larksuite/cli/internal/urlrewrite"
)

// DoctorOptions holds inputs for the doctor command.
type DoctorOptions struct {
	Factory *cmdutil.Factory
	Ctx     context.Context
	Offline bool
}

// NewCmdDoctor creates the doctor command.
func NewCmdDoctor(f *cmdutil.Factory) *cobra.Command {
	return newCmdDoctor(f, nil)
}

// NewCmdDoctorWithRecovery creates the doctor command with a build-local
// recovery presenter. Distribution assembly uses this boundary; ordinary
// callers keep NewCmdDoctor's original function signature and default output.
func NewCmdDoctorWithRecovery(f *cmdutil.Factory, projector *recovery.Projector) *cobra.Command {
	return newCmdDoctor(f, projector)
}

func newCmdDoctor(f *cmdutil.Factory, projector *recovery.Projector) *cobra.Command {
	opts := &DoctorOptions{Factory: f}

	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "CLI health check: config, auth, and connectivity",
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.Ctx = cmd.Context()
			return doctorRun(opts, projector)
		},
	}
	cmdutil.DisableAuthCheck(cmd)
	cmd.Flags().BoolVar(&opts.Offline, "offline", false, "skip network checks (only verify local state)")
	cmdutil.SetRisk(cmd, "read")

	return cmd
}

// checkResult represents one diagnostic check.
type checkResult struct {
	Name    string `json:"name"`
	Status  string `json:"status"` // "pass", "warn", "fail", "skip"
	Message string `json:"message"`
	Hint    string `json:"hint,omitempty"`
}

func pass(name, msg string) checkResult {
	return checkResult{Name: name, Status: "pass", Message: msg}
}

func fail(name, msg, hint string) checkResult {
	return checkResult{Name: name, Status: "fail", Message: msg, Hint: hint}
}

func warn(name, msg, hint string) checkResult {
	return checkResult{Name: name, Status: "warn", Message: msg, Hint: hint}
}

func skip(name, msg string) checkResult {
	return checkResult{Name: name, Status: "skip", Message: msg}
}

func doctorRun(opts *DoctorOptions, projector *recovery.Projector) error {
	f := opts.Factory
	var checks []checkResult

	// ── 0. CLI version & update check ──
	checks = append(checks, pass("cli_version", build.Version))
	if !opts.Offline && projector.CanReference(recovery.TargetUpdate) {
		checks = append(checks, checkCLIUpdate(opts.Ctx)...)
	}

	// ── 1. Config file ──
	_, err := core.LoadMultiAppConfig()
	if err != nil {
		// For "config not present" cases, prefer the workspace-aware
		// NotConfiguredError message + hint (e.g. "openclaw context
		// detected but lark-cli is not bound to it" → bind --help) over
		// the OS-level "open ... no such file or directory".
		// For other errors (parse, perms), keep the raw error so the
		// underlying problem is still visible.
		msg, hint := err.Error(), ""
		if errors.Is(err, os.ErrNotExist) {
			var cfgErr *errs.ConfigError
			if errors.As(projector.Render(core.NotConfiguredError()), &cfgErr) {
				msg, hint = cfgErr.Message, cfgErr.Hint
			}
		}
		checks = append(checks, fail("config_file", msg, hint))
		return finishDoctor(f, checks)
	}
	checks = append(checks, pass("config_file", "config.json found"))

	// ── 2. App resolved ──
	cfg, err := f.Config()
	if err != nil {
		hint := ""
		var cfgErr *errs.ConfigError
		if errors.As(projector.Render(err), &cfgErr) {
			hint = cfgErr.Hint
		}
		checks = append(checks, fail("app_resolved", err.Error(), hint))
		return finishDoctor(f, checks)
	}
	checks = append(checks, pass("app_resolved", fmt.Sprintf("app: %s (%s)", cfg.AppID, cfg.Brand)))

	// An external credential provider resolves the account without consulting
	// profiles at all, so an explicit selector is silently inert. Say so:
	// nothing else in the session will. ProfileName is only populated by the
	// built-in config-backed provider, which makes it the provider telltale.
	if f.Invocation.Profile != "" && cfg.ProfileName == "" {
		selector := "--profile"
		if f.Invocation.ProfileSource == core.ProfileFromEnvironment {
			selector = envvars.CliProfile
		}
		checks = append(checks, warn("profile_selector",
			fmt.Sprintf("%s=%q is ignored: credentials are provided externally", selector, f.Invocation.Profile),
			fmt.Sprintf("unset %s, or remove the external credential variables to select accounts by profile", selector)))
	}

	ep := core.ResolveEndpoints(cfg.Brand)

	// ── 3. Identity readiness ──
	diagnostics := identitydiag.FilterRecovery(
		identitydiag.Diagnose(opts.Ctx, f, cfg, !opts.Offline),
		projector,
	)
	checks = append(checks,
		identityCheck("bot_identity", diagnostics.Bot),
		identityCheck("user_identity", diagnostics.User),
	)
	if diagnostics.Bot.Available || diagnostics.User.Available {
		checks = append(checks, pass("identity_ready", "at least one identity is available"))
	} else {
		// No hint: this only summarizes the two checks above, which already carry
		// the source-appropriate remediation. A command here would be redundant,
		// or wrong (`auth status` is blocked under an external provider).
		checks = append(checks, fail("identity_ready", "no usable bot or user identity is available", ""))
	}

	// ── 3b. private-key JWT signer (local; runs even with --offline) ──
	checks = append(checks, teeSignerCheck(opts.Ctx, f, cfg, projector))

	// ── 4 & 5. Endpoint reachability ──
	checks = append(checks, networkChecks(opts.Ctx, opts, ep)...)

	return finishDoctor(f, checks)
}

func identityCheck(name string, id identitydiag.Identity) checkResult {
	if id.Available {
		return pass(name, id.Message)
	}
	return warn(name, id.Message, id.Hint)
}

// teeSignerCheck checks the configured private-key JWT signer using its existing
// key. Other authentication methods skip signer checks, including with --offline.
func teeSignerCheck(ctx context.Context, f *cmdutil.Factory, cfg *core.CliConfig, projector *recovery.Projector) checkResult {
	if cfg == nil || cfg.AuthMethod != core.AuthMethodPrivateKeyJWTLocalKeyPair {
		return skip("tee_signer", "not required for client_secret authentication")
	}
	signer, err := larkauth.ResolveConfigSigner(cfg, f.Keychain)
	if err != nil {
		if cfg.KeySource == core.KeySourceFile {
			return fail("tee_signer", "private-key file signer is unavailable: "+err.Error(), "")
		}
		return fail("tee_signer", "configured signing backend is unavailable: "+err.Error(), "")
	}
	if cfg.KeySource == core.KeySourceFile {
		pub, err := signer.PublicKey(ctx, keysigner.KeyRef{Label: cfg.KeyLabel})
		if err != nil {
			return fail("tee_signer", "private-key file is unusable: "+err.Error(), keylesshelper.PrivateKeyFileHint(err))
		}
		kid, err := keysigner.PublicKeyThumbprint(pub)
		if err != nil {
			return fail("tee_signer", "private-key file is unusable: "+err.Error(), "")
		}
		return pass("tee_signer", fmt.Sprintf("private-key file available (kid %s)", kid))
	}
	key, err := keylesshelper.ProbeKeyContext(ctx, signer, cfg.KeyLabel)
	if err != nil {
		return classifyTEESignerFailure(err, cfg.AppID, projector)
	}
	kid, err := key.Thumbprint()
	if err != nil {
		return fail("tee_signer", "configured signing key is invalid: "+err.Error(), "")
	}
	return pass("tee_signer", fmt.Sprintf("%s signer available (kid %s)", signer.Name(), kid))
}

func classifyTEESignerFailure(err error, appID string, projector *recovery.Projector) checkResult {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return fail("tee_signer", "local signing check failed: "+err.Error(), "")
	}
	rendered := projector.Render(err)
	if p, ok := errs.ProblemOf(rendered); ok && p.Hint != "" {
		return fail("tee_signer", "local signing check failed: "+p.Message, p.Hint)
	}
	if errors.Is(err, keysigner.ErrKeyNotFound) {
		reRegisterHint := recovery.Join("", recovery.Command(
			recovery.TargetConfigInit,
			fmt.Sprintf("run `lark-cli config init --private-key-jwt` in a terminal, choose the existing-app option, and enter app ID %s to re-register its signing key", appID),
		)).WithFallback("re-register the signing key for this existing app through this distribution's supported setup flow")
		return fail("tee_signer", "configured signing key is missing: "+err.Error(), projector.RenderHint(reRegisterHint))
	}
	if errors.Is(err, keysigner.ErrCorrupt) || errors.Is(err, keysigner.ErrUnlock) {
		corruptHint := recovery.Join("; ",
			recovery.Text("check local key store/Keychain access"),
			recovery.Command(
				recovery.TargetConfigInit,
				fmt.Sprintf("if the key is damaged or unrecoverable, run `lark-cli config init --private-key-jwt` in a terminal, choose the existing-app option, and enter app ID %s to re-register its signing key", appID),
			),
		).WithFallback("check local key store/Keychain access; if the key is damaged or unrecoverable, re-register the signing key for this existing app through this distribution's supported setup flow")
		return fail("tee_signer", "configured signing key is corrupt or unreadable: "+err.Error(), projector.RenderHint(corruptHint))
	}
	return fail("tee_signer", "local signing check failed: "+err.Error(),
		"check local key store/Keychain access; if sandbox restrictions block key access, retry the same command outside the sandbox")
}

// networkChecks probes Open API and MCP endpoints concurrently.
func networkChecks(ctx context.Context, opts *DoctorOptions, ep core.Endpoints) []checkResult {
	if opts.Offline {
		return []checkResult{
			skip("endpoint_open", "skipped (--offline)"),
			skip("endpoint_mcp", "skipped (--offline)"),
		}
	}

	// Connectivity checks are platform traffic and must exercise the same
	// provider-aware route as real platform requests.
	httpClient := transport.NewHTTPClient(0)
	mcpURL := ep.MCP + "/mcp"

	type probeResult struct {
		name string
		url  string
		err  error
	}

	var wg sync.WaitGroup
	results := []probeResult{{name: "endpoint_open"}, {name: "endpoint_mcp"}}

	wg.Add(2)
	go func() {
		defer wg.Done()
		defer func() { recover() }()
		results[0].url, results[0].err = probeEndpoint(ctx, httpClient, ep.Open)
	}()
	go func() {
		defer wg.Done()
		defer func() { recover() }()
		results[1].url, results[1].err = probeEndpoint(ctx, httpClient, mcpURL)
	}()
	wg.Wait()

	var checks []checkResult
	for _, r := range results {
		if r.err != nil {
			checks = append(checks, fail(r.name, fmt.Sprintf("%s unreachable: %s", r.url, r.err), "check network or proxy settings"))
		} else {
			checks = append(checks, pass(r.name, r.url+" reachable"))
		}
	}
	return checks
}

// probeEndpoint sends a HEAD request to check reachability.
func probeEndpoint(ctx context.Context, client *http.Client, rawURL string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, rawURL, nil)
	if err != nil {
		return rawURL, err
	}
	resp, err := client.Do(req)
	if err != nil {
		var effective urlrewrite.RequestError
		var requestErr *url.Error
		if errors.As(err, &effective) && errors.As(err, &requestErr) {
			cloned := *requestErr
			cloned.URL = effective.EffectiveRequestURL()
			return cloned.URL, &cloned
		}
		return rawURL, err
	}
	resp.Body.Close()
	if resp.Request != nil && resp.Request.URL != nil {
		actual := *resp.Request.URL
		actual.User, actual.RawQuery, actual.Fragment = nil, "", ""
		actual.ForceQuery = false
		return actual.String(), nil
	}
	return rawURL, nil
}

// checkCLIUpdate actively queries the configured source for its target version.
// Unlike the root-level async check, this does a synchronous fetch with timeout
// and works regardless of build version (dev builds included).
func checkCLIUpdate(ctx context.Context) []checkResult {
	target, err := fetchLatestForDoctor(ctx)
	if err != nil {
		return []checkResult{warn("cli_update", "check failed: "+err.Error(), "")}
	}
	current := build.Version
	if target.Available(current) {
		return []checkResult{warn("cli_update",
			fmt.Sprintf("%s → %s available", current, target.Version),
			"run: lark-cli update")}
	}
	return []checkResult{pass("cli_update", target.Version+" (up to date)")}
}

var fetchLatestForDoctor = update.FetchTarget

func finishDoctor(f *cmdutil.Factory, checks []checkResult) error {
	allOK := true
	for _, c := range checks {
		if c.Status == "fail" {
			allOK = false
			break
		}
	}

	output.PrintJson(f.IOStreams.Out, map[string]interface{}{
		"ok":        allOK,
		"workspace": core.CurrentWorkspace().Display(),
		"checks":    checks,
	})
	if !allOK {
		return output.ErrBare(1)
	}
	return nil
}
