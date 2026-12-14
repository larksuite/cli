// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/larksuite/cli/errs"
	"github.com/larksuite/cli/internal/core"
	"github.com/larksuite/cli/internal/dpop"
	"github.com/larksuite/cli/internal/keysigner"
	"github.com/larksuite/cli/internal/keysigner/authhelper"
)

const helperConfiguration = `{"credentialSource":"auth-helper","timeouts":{"connectMs":123,"requestMs":456},"helper":{"platformConfigs":[{"platforms":["macos","linux"],"transport":"unix","endpoint":"/fixture/helper"},{"platforms":["windows"],"transport":"named-pipe","endpoint":"\\\\.\\pipe\\helper"}]}}`

func TestFetchTerminalConfigOrderedPolicy(t *testing.T) {
	config, err := json.Marshal(helperConfiguration)
	require.NoError(t, err)
	terminal := `{"client_assertion_config_list":[
		{"assertion_type":"future"},
		{"assertion_type":"application","failure_hint":"start helper","application_assertion_config":` + string(config) + `},
		{"assertion_type":"device_cert","device_cert_config":{"common_names":["first"],"cert_san":"device"}},
		{"assertion_type":"device_cert","device_cert_config":{"common_names":["second"]}}]}`
	ca := ClientAuth{AppID: "app", AppSecret: "test-secret"}
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		require.Equal(t, http.MethodPost, req.Method)
		require.Equal(t, core.ResolveEndpoints(core.BrandLark).Accounts+"/oauth/v1/client_config", req.URL.String())
		require.NoError(t, req.ParseForm())
		require.Equal(t, url.Values{"client_id": {ca.AppID}, "client_secret": {ca.AppSecret}}, req.PostForm)
		return jsonResponse(terminal), nil
	})}
	policy, err := FetchTerminalConfig(context.Background(), client, core.BrandLark, ca)
	require.NoError(t, err)
	require.True(t, policy.Known())
	require.False(t, policy.Disabled())
	candidates := policy.Candidates()
	require.Len(t, candidates, 2)
	require.Equal(t, dpop.AuthHelperProviderName, candidates[0].Name)
	require.Equal(t, "start helper", candidates[0].FailureHint)
	require.Equal(t, dpop.DeviceCertProviderName, candidates[1].Name)
	require.Equal(t, keysigner.DeviceCertSelector{CommonNames: []string{"first"}, CertSAN: "device"}, candidates[1].DeviceCertSelector)
	candidates[0] = ProofProviderConfig{}
	require.Equal(t, dpop.AuthHelperProviderName, policy.Candidates()[0].Name)
	terminal = `{"client_assertion_config_list":[]}`
	policy, err = FetchTerminalConfig(context.Background(), client, core.BrandLark, ca)
	require.NoError(t, err)
	require.True(t, policy.Disabled())
}

func TestTerminalHelperPlatformSelection(t *testing.T) {
	for _, tc := range []struct{ platform, endpoint string }{
		{"darwin", "/fixture/helper"}, {"linux", "/fixture/helper"}, {"windows", `\\.\pipe\helper`}, {"other", ""},
	} {
		client, err := terminalHelperClient(helperConfiguration, tc.platform)
		require.NoError(t, err)
		require.Equal(t, tc.endpoint, client.Endpoint)
		if tc.endpoint != "" {
			require.Equal(t, 123*time.Millisecond, client.ConnectTimeout)
			require.Equal(t, 456*time.Millisecond, client.RequestTimeout)
		}
	}
	for _, tc := range []struct{ platform, from, to string }{
		{"darwin", "/fixture/helper", "relative"}, {"linux", `"macos","linux"`, ""},
		{"windows", "named-pipe", "unix"}, {"windows", `pipe\\helper`, `pipe\\nested\\helper`},
		{"linux", "123", "-1"}, {"linux", "auth-helper", "unknown"},
	} {
		_, err := terminalHelperClient(strings.Replace(helperConfiguration, tc.from, tc.to, 1), tc.platform)
		problem, ok := errs.ProblemOf(err)
		require.True(t, ok, "%+v", tc)
		require.Equal(t, errs.SubtypeInvalidResponse, problem.Subtype)
	}
}

func TestTerminalLookupFailureClassification(t *testing.T) {
	const secret = "fixture-secret"
	for _, tc := range []struct {
		name, body string
		status     int
		subtype    errs.Subtype
		retry      bool
	}{
		{"missing_list", `{}`, 200, errs.SubtypeInvalidResponse, false},
		{"bad_json", `{`, 200, errs.SubtypeInvalidResponse, false},
		{"oversized", strings.Repeat(" ", (1<<20)+1), 200, errs.SubtypeInvalidResponse, false},
		{"bad_certificate", `{"client_assertion_config_list":[{"assertion_type":"device_cert","device_cert_config":{"common_names":[" "]}}]}`, 200, errs.SubtypeInvalidResponse, false},
		{"bad_helper", `{"client_assertion_config_list":[{"assertion_type":"application","application_assertion_config":"?"}]}`, 200, errs.SubtypeInvalidResponse, false},
		{"invalid_client", `{"error":"invalid_client","error_description":"received fixture-secret"}`, 401, errs.SubtypeInvalidClient, false},
		{"busy", `{}`, 429, errs.SubtypeRateLimit, true},
		{"bad_gateway", "not JSON", 502, errs.SubtypeNetworkServer, true},
		{"redirect", "", 307, errs.SubtypeUnknown, false},
		{"other_oauth_error", `{"error":"unrecognized"}`, 200, errs.SubtypeUnknown, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				require.Equal(t, "/oauth/v1/client_config", req.URL.Path)
				resp := jsonResponse(tc.body)
				resp.StatusCode = tc.status
				resp.Header.Set("Location", "https://example.org/elsewhere")
				resp.Header.Set("Retry-After", "9")
				return resp, nil
			})}
			policy, err := FetchTerminalConfig(context.Background(), client, core.BrandFeishu, ClientAuth{AppID: "app", AppSecret: secret})
			require.False(t, policy.Known())
			problem, ok := errs.ProblemOf(err)
			require.True(t, ok)
			require.Equal(t, tc.subtype, problem.Subtype)
			require.Equal(t, tc.retry, problem.Retryable)
			if tc.name == "bad_certificate" {
				require.ErrorIs(t, err, keysigner.ErrDeviceCertSelector)
			}
			if tc.name == "invalid_client" {
				require.NotContains(t, err.Error(), secret)
				require.Contains(t, problem.Message, "[redacted]")
			}
			var warning bytes.Buffer
			fallback, fallbackErr := ContinueAfterTerminalLookupFailure(context.Background(), err)
			require.NoError(t, fallbackErr)
			require.False(t, fallback.Known())
			require.False(t, fallback.Disabled())
			reason, err := fallback.GrantWithFallback(context.Background(), &warning, func(p ProofProviderConfig) error {
				require.Empty(t, p.Name)
				return nil
			})
			require.NoError(t, err)
			require.Empty(t, warning.String())
			require.Equal(t, fallbackTerminalLookup, reason)
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := ContinueAfterTerminalLookupFailure(ctx, context.Canceled)
	require.ErrorIs(t, err, context.Canceled)
}

func TestEnterpriseGrantFallback(t *testing.T) {
	helper := ProofProviderConfig{Name: dpop.AuthHelperProviderName, AuthHelper: authhelper.IPCClient{Endpoint: "/private/fixture.sock"}, FailureHint: "start helper"}
	cert := ProofProviderConfig{Name: dpop.DeviceCertProviderName}
	deny := errs.NewSecurityPolicyError(errs.SubtypeChallengeRequired, "policy").WithCode(21001).WithHint("policy hint")
	for _, tc := range []struct {
		name               string
		helper             ProofProviderConfig
		helperErr, certErr error
		want               []string
		reason             GrantFallback
	}{
		{"first_works", helper, nil, nil, []string{helper.Name}, ""},
		{"missing_endpoint", ProofProviderConfig{Name: helper.Name}, nil, nil, []string{cert.Name}, ""},
		{"next_works", helper, dpop.ProviderUnavailable(authhelper.ErrEndpointUnavailable), nil, []string{helper.Name, cert.Name}, ""},
		{"both_unavailable", helper, dpop.ProviderUnavailable(authhelper.ErrEndpointUnavailable), dpop.ProviderUnavailable(keysigner.ErrDeviceCertNotFound), []string{helper.Name, cert.Name, ""}, fallbackHelperUnreachable},
		{"grant_already_sent", helper, dpop.MarkGrantSent(deny), nil, []string{helper.Name}, ""},
		{"proof_rejected", helper, authhelper.ErrProofFailed, nil, []string{helper.Name}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			var warnings bytes.Buffer
			policy := NewTerminalPolicy(tc.helper, cert)
			reason, err := policy.GrantWithFallback(context.Background(), &warnings, func(c ProofProviderConfig) error {
				got = append(got, c.Name)
				switch c.Name {
				case helper.Name:
					return tc.helperErr
				case cert.Name:
					return tc.certErr
				default:
					return deny
				}
			})
			require.Equal(t, tc.want, got)
			require.Equal(t, tc.reason, reason)
			require.NotContains(t, warnings.String(), helper.AuthHelper.Endpoint)
			switch {
			case reason != "":
				problem, ok := errs.ProblemOf(err)
				require.True(t, ok)
				require.Equal(t, 21001, problem.Code)
				require.Contains(t, problem.Hint, "policy hint;")
				require.Contains(t, problem.Hint, "unavailable")
				require.Equal(t, "policy hint", deny.Hint)
			case tc.helperErr != nil && len(tc.want) == 1:
				require.ErrorIs(t, err, tc.helperErr)
			default:
				require.NoError(t, err)
			}
		})
	}
	for reason, detail := range map[GrantFallback]string{
		fallbackHelperMissing: "no IPC endpoint", fallbackHelperUnreachable: "unreachable",
		fallbackDeviceCertificate: "device certificate", fallbackTerminalLookup: "lookup failed",
	} {
		err := reason.WithPolicyHint(deny)
		problem, ok := errs.ProblemOf(err)
		require.True(t, ok)
		require.Contains(t, problem.Hint, detail)
		require.Same(t, err, reason.WithPolicyHint(err))
		plain := errors.New("not a policy error")
		require.Same(t, plain, reason.WithPolicyHint(plain))
	}
}

func TestPollUsesOnlyTheIssuedDeviceCodeProvider(t *testing.T) {
	helper := ProofProviderConfig{Name: dpop.AuthHelperProviderName, AuthHelper: authhelper.IPCClient{Endpoint: "/fixture/helper", RequestTimeout: time.Second}}
	cert := ProofProviderConfig{Name: dpop.DeviceCertProviderName}
	enforced := NewTerminalPolicy(cert, helper)
	for _, tc := range []struct {
		name               string
		policy             TerminalPolicy
		provider, endpoint string
		want               ProofProviderConfig
		fails              bool
	}{
		{"bound_helper", enforced, helper.Name, helper.AuthHelper.Endpoint, helper, false},
		{"other_helper", enforced, helper.Name, "/other", ProofProviderConfig{}, true},
		{"no_endpoint", enforced, helper.Name, "", ProofProviderConfig{}, true},
		{"helper_removed", NewTerminalPolicy(cert), helper.Name, helper.AuthHelper.Endpoint, ProofProviderConfig{}, true},
		{"bound_certificate", enforced, cert.Name, "", cert, false},
		{"certificate_removed", NewTerminalPolicy(helper), cert.Name, "", ProofProviderConfig{}, true},
		{"policy_disabled", NewTerminalPolicy(), cert.Name, "", ProofProviderConfig{}, false},
		{"ordinary_code", enforced, "", "", ProofProviderConfig{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempted []ProofProviderConfig
			err := tc.policy.pollGrant(context.Background(), DeviceAuthResponse{DeviceCode: "issued", ProofProvider: tc.provider, AuthHelperEndpoint: tc.endpoint}, nil, func(c ProofProviderConfig) error {
				attempted = append(attempted, c)
				return nil
			})
			if tc.fails {
				problem, ok := errs.ProblemOf(err)
				require.True(t, ok)
				require.Equal(t, errs.SubtypeDPoPProofFailed, problem.Subtype)
				require.Empty(t, attempted)
			} else {
				require.NoError(t, err)
				require.Equal(t, []ProofProviderConfig{tc.want}, attempted)
			}
		})
	}
}

func TestTerminalLookupRejectsMissingCredentialsAndPreservesTransportErrors(t *testing.T) {
	ctx := context.Background()
	cause := errors.New("fixture network unavailable")
	calls := 0
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { calls++; return nil, cause })}
	for _, ca := range []ClientAuth{{}, {AppID: "app"}, {AppID: "app", AssertionProvider: &AuthHelperAssertionProvider{}}} {
		_, err := FetchTerminalConfig(ctx, client, core.BrandLark, ca)
		problem, ok := errs.ProblemOf(err)
		require.True(t, ok)
		require.Equal(t, errs.SubtypeInvalidConfig, problem.Subtype)
	}
	require.Zero(t, calls)
	_, err := FetchTerminalConfig(ctx, client, core.BrandLark, ClientAuth{AppID: "app", AppSecret: "fixture-secret"})
	require.ErrorIs(t, err, cause)
	problem, ok := errs.ProblemOf(err)
	require.True(t, ok)
	require.Equal(t, errs.SubtypeNetworkTransport, problem.Subtype)
	require.Equal(t, 1, calls)
}
