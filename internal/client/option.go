// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package client

import (
	"context"
	"errors"
	"net/http"
	"time"

	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"

	"github.com/larksuite/cli/errs"
	"github.com/larksuite/cli/internal/core"
	"github.com/larksuite/cli/internal/credential"
	"github.com/larksuite/cli/internal/dpop"
	"github.com/larksuite/cli/internal/transport"
)

// Option configures API request behavior for DoStream (and future DoSDKRequest).
type Option func(*requestConfig)

type requestConfig struct {
	timeout    time.Duration
	headers    http.Header
	replaySafe bool
}

// WithReplaySafe allows transient failures to be reported as retryable.
// DoStream does not retry the request itself.
func WithReplaySafe() Option {
	return func(c *requestConfig) {
		c.replaySafe = true
	}
}

// WithTimeout sets a request-level timeout that overrides the client default.
func WithTimeout(d time.Duration) Option {
	return func(c *requestConfig) {
		c.timeout = d
	}
}

// WithHeaders adds extra HTTP headers to the request.
func WithHeaders(h http.Header) Option {
	return func(c *requestConfig) {
		if c.headers == nil {
			c.headers = make(http.Header)
		}
		for k, vs := range h {
			for _, v := range vs {
				c.headers.Add(k, v)
			}
		}
	}
}

func buildConfig(opts []Option) requestConfig {
	var cfg requestConfig
	for _, o := range opts {
		o(&cfg)
	}
	return cfg
}

// WebSocketAuth belongs to one SDK client. Its serialized bootstrap requests
// need the binding paired with the token returned by RetrieveToken.
type WebSocketAuth struct {
	Config     *core.CliConfig
	Credential *credential.CredentialProvider
	Err        error
	token      *credential.TokenResult
}

func (a *WebSocketAuth) Configure(cli *larkws.Client) {
	if a.Config.AuthMethod != core.AuthMethodPrivateKeyJWTLocalKeyPair && credential.HasRealAppSecret(a.Config.AppSecret) {
		larkws.WithHttpClient(transport.SDKBootstrapHTTPClient())(cli)
		return
	}
	larkws.WithTenantAccessTokenProvider(a)(cli)
	larkws.WithHttpClient(a)(cli)
}

func (a *WebSocketAuth) RetrieveToken(ctx context.Context) (string, error) {
	api := APIClient{Config: a.Config, Credential: a.Credential}
	a.token, a.Err = api.resolveAccessToken(ctx, core.AsBot)
	if a.Err != nil {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		const message = "tenant access token unavailable"
		var malformed *credential.MalformedTokenResultError
		terminal := errors.As(a.Err, &malformed)
		if problem, ok := errs.ProblemOf(a.Err); ok {
			switch problem.Category {
			case errs.CategoryAuthentication, errs.CategoryAuthorization, errs.CategoryConfig, errs.CategoryPolicy, errs.CategoryValidation, errs.CategoryAPI:
				terminal = !problem.Retryable
			}
		}
		if terminal {
			return "", larkws.NewClientError(http.StatusUnauthorized, message)
		}
		return "", errors.New(message)
	}
	return a.token.Token, nil
}

func (a *WebSocketAuth) Do(req *http.Request) (*http.Response, error) {
	token := a.token
	a.token = nil
	endpoint := core.ResolveOpenBaseURL(a.Config.Brand) + larkws.GenEndpointByTenantAccessTokenUri
	if req.URL.String() != endpoint || token == nil {
		if req.Body != nil {
			req.Body.Close()
		}
		a.Err = errs.NewInternalError(errs.SubtypeSDKError, "unexpected WebSocket tenant token request")
		return nil, larkws.NewClientError(http.StatusBadRequest, a.Err.Error())
	}
	ctx := core.WithCredentialSource(req.Context(), token.Source)
	return transport.SDKBootstrapHTTPClient().Do(req.WithContext(dpop.WithBinding(ctx, token.DPoP)))
}
