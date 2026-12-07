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

// A new app can still verify its credentials when Terminal discovery is unavailable.
// A failed lookup must never override an existing enterprise binding or a server rejection.
func probeAfterTerminalLookupFailure(ctx context.Context, client *http.Client, ca auth.ClientAuth, brand core.LarkBrand, lookupErr error, warnings io.Writer) error {
	if ctx.Err() != nil {
		return lookupErr
	}
	if p, ok := errs.ProblemOf(lookupErr); ok && p.Category != errs.CategoryNetwork && !(p.Category == errs.CategoryAPI && p.Code == http.StatusNotFound) {
		return lookupErr
	}
	config, err := core.LoadMultiAppConfig()
	if err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, core.ErrEmptyAppList) {
		return lookupErr
	}
	if config.PreferredProofProvider(brand, ca.AppID) != "" {
		return lookupErr
	}

	fmt.Fprintf(warnings, "[lark-cli] Terminal configuration lookup failed (%v); trying application authentication once\n", lookupErr)
	probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	token, err := credential.FetchTAT(probeCtx, client, brand, ca, core.DPoPModeDisabled, nil, "", warnings)
	if err != nil {
		if errs.IsTyped(err) {
			return err
		}
		return errs.NewNetworkError(errs.SubtypeNetworkTransport, "could not verify application credentials after Terminal lookup failed: %v", err).WithCause(err)
	}
	if token.StatusMessage != "" {
		fmt.Fprintf(warnings, "[lark-cli] tat-client: %s\n", token.StatusMessage)
	}
	return nil
}

// Ordinary app setup treats ambiguous network failures as best effort. Enterprise
// setup must verify the grant and resource proof before saving its configuration.
func runProbe(parent context.Context, factory *cmdutil.Factory, ca auth.ClientAuth, brand core.LarkBrand, candidates auth.ProofProviderConfigList) (string, error) {
	if factory == nil {
		return "", nil
	}
	httpClient, err := factory.HttpClient()
	if err != nil {
		if len(candidates) > 0 {
			return "", errs.NewNetworkError(errs.SubtypeNetworkTransport, "could not create the enterprise probe client: %v", err).WithCause(err)
		}
		return "", nil
	}

	ctx, cancel := context.WithTimeout(parent, probeTimeout)
	defer cancel()

	var warnings io.Writer
	if factory.IOStreams != nil {
		warnings = factory.IOStreams.ErrOut
	}
	result, err := credential.FetchTAT(ctx, httpClient, brand, ca, core.DPoPModeDisabled, candidates, "", warnings)
	if err != nil {
		// Preserve token resolution's typed failures; ambiguous failures stay silent.
		if errs.IsTyped(err) {
			return "", err
		}
		if len(candidates) > 0 {
			return "", errs.NewNetworkError(errs.SubtypeNetworkTransport, "could not verify the enterprise tenant grant: %v", err).WithCause(err)
		}
		return "", nil
	}
	if result.StatusMessage != "" && factory.IOStreams != nil && factory.IOStreams.ErrOut != nil {
		fmt.Fprintf(factory.IOStreams.ErrOut, "[lark-cli] tat-client: %s\n", result.StatusMessage)
	}

	// A successful grant already verifies a local signing key.
	if ca.AssertionProvider != nil && len(candidates) == 0 {
		return "", nil
	}
	// The OpenAPI transport signs the probe for the token actually issued.
	ctx = dpop.WithBinding(ctx, result.DPoP)
	url := core.ResolveEndpoints(brand).Open + "/open-apis/application/v6/larksuite_cli_app/probe"
	body := []byte(fmt.Sprintf(`{"from":"lark-cli/%s"}`, build.Version))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		if len(candidates) > 0 {
			return "", errs.NewInternalError(errs.SubtypeSDKError, "could not create the enterprise probe request: %v", err).WithCause(err)
		}
		return "", nil
	}
	req.Header.Set("Authorization", "Bearer "+result.AccessToken)
	req.Header.Set("Content-Type", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		if problem, ok := errs.ProblemOf(err); ok && (problem.Category == errs.CategoryPolicy || result.DPoP != nil) {
			return "", err
		}
		if len(candidates) > 0 {
			return "", errs.NewNetworkError(errs.SubtypeNetworkTransport, "enterprise TAT resource probe failed: %v", err).WithCause(err)
		}
		return "", nil
	}
	defer resp.Body.Close()
	if len(candidates) > 0 {
		var response struct {
			Code *int `json:"code"`
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err == nil {
			err = json.Unmarshal(data, &response)
		}
		if err != nil || resp.StatusCode/100 != 2 || response.Code == nil || *response.Code != 0 {
			var rejection map[string]any
			if err == nil && json.Unmarshal(data, &rejection) == nil {
				if policyErr := errclass.BuildPolicyError(rejection); policyErr != nil {
					return "", policyErr
				}
				if apiErr := errclass.BuildAPIError(rejection, errclass.ClassifyContext{Brand: string(brand), AppID: ca.AppID, Identity: string(core.AsBot)}); apiErr != nil {
					return "", apiErr
				}
			}
			if err != nil {
				return "", errs.NewInternalError(errs.SubtypeInvalidResponse, "enterprise TAT probe did not succeed (HTTP %d): %v", resp.StatusCode, err).WithCause(err)
			}
			return "", errs.NewInternalError(errs.SubtypeInvalidResponse, "enterprise TAT probe did not succeed (HTTP %d)", resp.StatusCode)
		}
		if result.DPoP != nil {
			if name := result.DPoP.Key().ProofProviderName(); dpop.IsEnterpriseProvider(name) {
				return name, nil
			}
		}
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return "", nil
}
