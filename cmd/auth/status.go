// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package auth

import (
	"context"

	"github.com/spf13/cobra"

	larkauth "github.com/larksuite/cli/internal/auth"
	"github.com/larksuite/cli/internal/cmdutil"
	"github.com/larksuite/cli/internal/core"
	"github.com/larksuite/cli/internal/identitydiag"
	"github.com/larksuite/cli/internal/output"
	"github.com/larksuite/cli/internal/recovery"
)

// StatusOptions holds all inputs for auth status.
type StatusOptions struct {
	Factory *cmdutil.Factory
	Ctx     context.Context
	Verify  bool
	JSON    bool
}

// NewCmdAuthStatus creates the auth status subcommand.
func NewCmdAuthStatus(f *cmdutil.Factory, runF func(*StatusOptions) error) *cobra.Command {
	return newCmdAuthStatus(f, runF, nil)
}

func newCmdAuthStatus(
	f *cmdutil.Factory,
	runF func(*StatusOptions) error,
	projector *recovery.Projector,
) *cobra.Command {
	opts := &StatusOptions{Factory: f}

	cmd := &cobra.Command{
		Use:   "status",
		Short: "View current auth status",
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.Ctx = cmd.Context()
			if runF != nil {
				return runF(opts)
			}
			return authStatusRun(opts, projector)
		},
	}

	cmd.Flags().BoolVar(&opts.Verify, "verify", false, "verify token against server (requires network)")
	cmd.Flags().BoolVar(&opts.JSON, "json", false, "structured JSON output")
	cmdutil.SetRisk(cmd, "read")

	return cmd
}

func authStatusRun(opts *StatusOptions, projector *recovery.Projector) error {
	f := opts.Factory
	ctx := opts.Ctx
	if ctx == nil {
		ctx = context.Background()
	}

	config, err := f.Config()
	if err != nil {
		return err
	}

	defaultAs := config.DefaultAs
	if defaultAs == "" {
		defaultAs = "auto"
	}
	authMethod := config.AuthMethod
	if authMethod == "" {
		authMethod = core.AuthMethodClientSecret
	}
	result := map[string]interface{}{
		"appId":            config.AppID,
		"authMethod":       authMethod,
		"brand":            config.Brand,
		"defaultAs":        defaultAs,
		"dpopMode":         core.EffectiveDPoPMode(config.DPoPMode),
		"credentialSource": config.CredentialSource,
	}
	diagnostics := identitydiag.FilterRecovery(
		identitydiag.Diagnose(ctx, f, config, opts.Verify),
		projector,
	)
	if user := diagnostics.User; config.CredentialSource == core.CredentialSourceLocal && user.TokenType != "" {
		result["tokenType"] = user.TokenType
		if user.TokenType == larkauth.StoredTokenTypeDPoP {
			result["dpopKeyStatus"] = user.DPoPKeyStatus
			if user.DPoPKeyStatus == "available" || user.DPoPKeyStatus == "unverified" {
				result["dpopKeyProvider"] = user.DPoPKeyProvider
				result["dpopKeySecurityLevel"] = user.DPoPKeySecurityLevel
			}
		}
	}
	result["identities"] = diagnostics
	result["identity"] = effectiveIdentity(diagnostics)
	addEffectiveVerification(result, diagnostics)
	addStatusNote(result, diagnostics, projector.CanReference(recovery.TargetAuthLogin))

	output.PrintJson(f.IOStreams.Out, result)
	return nil
}

const (
	identityUser = "user"
	identityBot  = "bot"
	identityNone = "none"
)

func effectiveIdentity(d identitydiag.Result) string {
	switch {
	case d.User.Available:
		return identityUser
	case d.Bot.Available:
		return identityBot
	default:
		return identityNone
	}
}

func addEffectiveVerification(result map[string]interface{}, d identitydiag.Result) {
	switch result["identity"] {
	case identityUser:
		if d.User.Verified != nil {
			result["verified"] = *d.User.Verified
			if !*d.User.Verified {
				result["verifyError"] = d.User.Message
			}
		}
	case identityBot:
		if d.Bot.Verified != nil {
			result["verified"] = *d.Bot.Verified
			if !*d.Bot.Verified {
				result["verifyError"] = d.Bot.Message
			}
		}
	}
}

func addStatusNote(result map[string]interface{}, d identitydiag.Result, canAuthLogin bool) {
	switch {
	case d.User.Status == identitydiag.StatusError:
		note := d.User.Message
		if d.User.Hint != "" {
			note += " " + d.User.Hint
		}
		result["note"] = note
	case !d.User.Available && d.Bot.Available:
		if d.User.Status == identitydiag.StatusVerifyFailed || d.User.DPoPKeyStatus == "missing" {
			note := d.User.Message + "; bot identity is ready for bot/tenant API calls."
			if d.User.Hint != "" {
				note += " " + d.User.Hint
			}
			result["note"] = note
			return
		}
		note := "User identity is " + identitydiag.StatusMessage(d.User.Status) + "; bot identity is ready for bot/tenant API calls."
		if canAuthLogin {
			note += " Run `lark-cli auth login` to enable user identity."
		}
		result["note"] = note
	case d.User.Status == identitydiag.StatusNeedsRefresh:
		result["note"] = "User identity needs refresh and will be refreshed automatically on the next user API call."
	case !d.User.Available && !d.Bot.Available:
		switch {
		case d.User.Status == identitydiag.StatusVerifyFailed || d.User.DPoPKeyStatus == "missing":
			note := "No usable identity is available (" + d.User.Message + ")."
			if d.User.Hint != "" {
				note += " " + d.User.Hint
			}
			result["note"] = note
		case d.Bot.Status == identitydiag.StatusVerifyFailed:
			note := "No usable identity is available (" + d.Bot.Message + ")."
			if d.Bot.Hint != "" {
				note += " " + d.Bot.Hint
			}
			result["note"] = note
		default:
			note := "No usable identity is available. Configure bot credentials"
			if canAuthLogin {
				note += " or run `lark-cli auth login`"
			}
			result["note"] = note + "."
		}
	}
}
