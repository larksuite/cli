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
)

// probeTimeout is the total wall-clock budget for the credential probe step
// (covering both TAT acquisition and the subsequent probe request).
var probeTimeout = 30 * time.Second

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
	if p, ok := errs.ProblemOf(err); ok && p.Category != errs.CategoryNetwork {
		// A local heartbeat or signing timeout can arrive as an authentication error.
		localAuth := p.Category == errs.CategoryAuthentication && p.Code == 0 && !errors.Is(err, dpop.ErrInvalidProofResponse)
		if !localAuth || (!timedOut && p.Subtype != errs.SubtypeDPoPClockSyncFailed) {
			return err
		}
	}
	if timedOut {
		stage += " (request timed out)"
	}
	// Upstream error text may contain credentials. Report only the operation.
	fmt.Fprintf(warnings, "[lark-cli] [WARN] Configuration probe failed while %s.\n", stage)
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
	var policy auth.TerminalPolicy
	var lookupErr error
	if f.QueryTerminalConfig != nil {
		ctx, cancel := context.WithTimeout(parent, probeTimeout)
		policy, lookupErr = f.QueryTerminalConfig(ctx, httpClient, brand, ca)
		cancel()
		if lookupErr != nil {
			policy, err = auth.ContinueAfterTerminalLookupFailure(parent, lookupErr, warnings)
			if err != nil {
				return "querying Terminal configuration", err
			}
		}
	}
	enterprise := len(policy.Candidates()) != 0
	if !verifyOrdinary && !enterprise && lookupErr == nil {
		return "", nil
	}
	ctx, cancel := context.WithTimeout(parent, probeTimeout)
	defer cancel()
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
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "reading the resource probe response", err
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
