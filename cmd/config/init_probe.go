// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package config

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"time"

	"github.com/larksuite/cli/errs"
	"github.com/larksuite/cli/internal/auth"
	"github.com/larksuite/cli/internal/build"
	"github.com/larksuite/cli/internal/cmdutil"
	"github.com/larksuite/cli/internal/core"
	"github.com/larksuite/cli/internal/credential"
	"github.com/larksuite/cli/internal/dpop"
	"github.com/larksuite/cli/internal/errclass"
	"github.com/larksuite/cli/internal/keysigner"
	"github.com/larksuite/cli/internal/keysigner/authhelper"
)

// probeTimeout covers Terminal discovery, TAT acquisition and the resource probe.
var probeTimeout = 10 * time.Second

// runProbe reports inconclusive verification once, after the profile is saved.
func runProbe(parent context.Context, f *cmdutil.Factory, ca auth.ClientAuth, brand core.LarkBrand, verifyOrdinary bool) error {
	if f == nil {
		return nil
	}
	var warnings io.Writer = io.Discard
	if f.IOStreams != nil && f.IOStreams.ErrOut != nil {
		warnings = f.IOStreams.ErrOut
	}
	stage, err := probeAppCredentials(parent, f, ca, brand, verifyOrdinary, warnings)
	if err == nil {
		return nil
	}
	if parent.Err() == context.Canceled {
		return errs.NewNetworkError(errs.SubtypeNetworkTransport, "configuration probe canceled").WithCause(parent.Err())
	}
	var netErr net.Error
	timedOut := errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout())

	signingFailure := errors.Is(err, keysigner.ErrUnavailable) || errors.Is(err, keysigner.ErrUnlockRequired)
	if p, ok := errs.ProblemOf(err); ok && p.Category != errs.CategoryNetwork {
		if p.Category != errs.CategoryAuthentication || p.Code != 0 || errors.Is(err, dpop.ErrInvalidProofResponse) {
			return err
		}
		keyAccessDenied := p.Subtype == errs.SubtypeClientAssertionFailed && !errors.Is(err, authhelper.ErrProofFailed) &&
			(signingFailure || errors.Is(err, fs.ErrPermission))
		if !timedOut && !keyAccessDenied && p.Subtype != errs.SubtypeDPoPClockSyncFailed {
			return err
		}
		signingFailure = p.Subtype == errs.SubtypeDPoPProofFailed || p.Subtype == errs.SubtypeClientAssertionFailed
	}

	// Upstream error text may contain credentials. Report only the operation.
	if timedOut {
		stage += " (request timed out)"
	}
	hint := ""
	if signingFailure {
		hint = " If sandbox restrictions block signing, verify this profile outside the sandbox with `lark-cli doctor`."
	}
	fmt.Fprintf(warnings, "[lark-cli] [WARN] Configuration probe failed while %s.%s\n", stage, hint)
	return nil
}

func probeAppCredentials(parent context.Context, f *cmdutil.Factory, ca auth.ClientAuth, brand core.LarkBrand, verifyOrdinary bool, warnings io.Writer) (string, error) {
	if err := parent.Err(); err != nil {
		return "starting verification", err
	}
	httpClient, err := f.HttpClient()
	if err != nil {
		return "creating the probe HTTP client", err
	}
	ctx, cancel := context.WithTimeout(parent, probeTimeout)
	defer cancel()
	var policy auth.TerminalPolicy
	var lookupErr error
	if f.QueryTerminalConfig != nil {
		policy, lookupErr = f.QueryTerminalConfig(ctx, httpClient, brand, ca)
		if err := ctx.Err(); err != nil {
			return "querying Terminal configuration", err
		}
		if lookupErr != nil {
			policy, err = auth.ContinueAfterTerminalLookupFailure(ctx, lookupErr)
			if err != nil {
				return "querying Terminal configuration", err
			}
		}
	}
	enterprise := len(policy.Candidates()) != 0
	if !verifyOrdinary && !enterprise && lookupErr == nil {
		return "", nil
	}
	result, err := credential.FetchTAT(ctx, httpClient, brand, ca, core.DPoPModeDisabled, policy, warnings)
	if err != nil {
		return "acquiring a tenant access token", err
	}
	if result.StatusMessage != "" {
		fmt.Fprintf(warnings, "[lark-cli] tat-client: %s\n", result.StatusMessage)
	}
	// A grant alone verifies a local signing key or an ordinary fallback after discovery failed.
	if lookupErr != nil || (ca.AssertionProvider != nil && !enterprise) {
		return "", nil
	}

	// The OpenAPI transport signs the request for the token actually issued.
	ctx = dpop.WithBinding(ctx, result.DPoP)
	url := core.ResolveEndpoints(brand).Open + "/open-apis/application/v6/larksuite_cli_app/probe"
	body := []byte(fmt.Sprintf(`{"from":"lark-cli/%s"}`, build.Version))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return "building the resource probe", err
	}
	req.Header.Set("Authorization", "Bearer "+result.AccessToken)
	req.Header.Set("Content-Type", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return "calling the resource probe", result.Fallback.WithPolicyHint(err)
	}
	defer resp.Body.Close()
	var response struct {
		Code *int `json:"code"`
	}
	const maxResponse = 1 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return "reading the resource probe response", err
	}
	if len(data) > maxResponse {
		fmt.Fprintf(warnings, "[lark-cli] [WARN] Resource probe response exceeds 1 MiB (HTTP %d).\n", resp.StatusCode)
		return "", nil
	}
	err = json.Unmarshal(data, &response)
	if err == nil && resp.StatusCode/100 == 2 && response.Code != nil && *response.Code == 0 {
		return "", nil
	}
	if err == nil {
		if policyErr := errclass.DecodePolicyError(data); policyErr != nil {
			return "calling the resource probe", result.Fallback.WithPolicyHint(policyErr)
		}
	}
	if response.Code != nil {
		fmt.Fprintf(warnings, "[lark-cli] [WARN] Resource probe failed (HTTP %d, code %d).\n", resp.StatusCode, *response.Code)
	} else {
		fmt.Fprintf(warnings, "[lark-cli] [WARN] Resource probe returned an invalid response (HTTP %d).\n", resp.StatusCode)
	}
	return "", nil
}
