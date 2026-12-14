// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

// Package authhelper implements the CLI side of the local Auth-Helper protocol.
package authhelper

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/larksuite/cli/errs"
)

const (
	protocolVersion = "1"
	maxReplyBytes   = 1 << 20
	//nolint:urlrewrite // local Auth-Helper IPC synthetic URL routed exclusively over a Unix socket or named pipe
	rpcEndpointURL = "http://localhost/rpc"

	defaultConnectTimeout = 5 * time.Second
	defaultRequestTimeout = 30 * time.Second
	operationMaxRetries   = 1
)

var operationRetryDelay = 500 * time.Millisecond

// IPCClient connects to the configured local endpoint for each operation.
// Zero timeouts use 5s for dialing and 30s per request.
type IPCClient struct {
	Endpoint       string
	ConnectTimeout time.Duration
	RequestTimeout time.Duration
}

// SameEndpoint matches Unix socket paths exactly and Windows pipe names case-insensitively.
func SameEndpoint(a, b string) bool {
	return a != "" && (a == b || (strings.HasPrefix(a, "\\\\") && strings.EqualFold(a, b)))
}

type requestEnvelope struct {
	ProtocolVersion string `json:"protocol_version"`
	RequestID       string `json:"request_id"`
	Operation       string `json:"operation"`
	Params          any    `json:"params"`
}

type responseEnvelope struct {
	ProtocolVersion string           `json:"protocol_version"`
	RequestID       string           `json:"request_id"`
	Result          json.RawMessage  `json:"result"`
	Error           *AuthHelperError `json:"error"`
}

type heartbeatResult struct {
	Status string `json:"status"`
}

// AuthHelperError is a business error returned by the helper.
// All fields are optional so partial error payloads remain valid.
type AuthHelperError struct {
	Code      string `json:"code,omitempty"`
	Stage     string `json:"stage,omitempty"`
	Reason    string `json:"reason,omitempty"`
	Message   string `json:"message,omitempty"`
	Retryable *bool  `json:"retryable,omitempty"`
}

func (e *AuthHelperError) Error() string {
	if e == nil {
		return ""
	}
	code := strings.TrimSpace(e.Code)
	msg := strings.TrimSpace(e.Message)
	var details []string
	if stage := strings.TrimSpace(e.Stage); stage != "" {
		details = append(details, "stage="+stage)
	}
	if reason := strings.TrimSpace(e.Reason); reason != "" {
		details = append(details, "reason="+reason)
	}
	head := code
	if len(details) > 0 {
		detailStr := "(" + strings.Join(details, ", ") + ")"
		if head != "" {
			head += " " + detailStr
		} else {
			head = detailStr
		}
	}
	switch {
	case head != "" && msg != "":
		return head + ": " + msg
	case head != "":
		return head
	case msg != "":
		return msg
	default:
		return "auth-helper error"
	}
}

// ErrProtocol indicates that the helper sent a response the CLI cannot use.
var ErrProtocol = errors.New("invalid auth-helper response")

// ErrEndpointUnavailable means dialing or exchanging the heartbeat failed at the
// transport layer, before the helper accepted a proof request.
var ErrEndpointUnavailable = errors.New("auth-helper IPC endpoint unavailable")

// ErrProofFailed identifies proof failures originating from Auth-Helper.
var ErrProofFailed = errors.New("auth-helper proof failed")

// A proof operation can time out while its caller is still active.
var errProofTimeout = errors.New("auth-helper proof request timed out")

// IsBindingInvalid reports whether err carries an Auth-Helper binding_invalid business error.
func IsBindingInvalid(err error) bool {
	var helperErr *AuthHelperError
	return errors.As(err, &helperErr) && strings.TrimSpace(helperErr.Code) == "binding_invalid"
}

func helperErrorHint(e *AuthHelperError) string {
	if e == nil {
		return ""
	}
	switch strings.TrimSpace(e.Code) {
	case "binding_invalid":
		return "the Auth-Helper DPoP binding is no longer valid; retry the command or re-authorize"
	case "sso_login_required":
		return "complete local enterprise SSO login for Auth-Helper, then retry"
	case "untrusted_caller":
		return "Auth-Helper rejected this executable; ensure lark-cli is signed and run outside macOS restricted folders (Desktop, Documents, Downloads), or contact your administrator"
	case "upstream_unavailable":
		return "Auth-Helper could not reach its upstream service; check network connectivity and retry"
	default:
		return ""
	}
}

// ProofError preserves the helper's diagnostic under the caller's proof subtype.
func ProofError(subtype errs.Subtype, err error) error {
	if err == nil || errs.IsTyped(err) {
		return err
	}
	unavailable := errors.Is(err, ErrEndpointUnavailable)
	timedOut := errors.Is(err, errProofTimeout)
	if !unavailable && !timedOut && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		return err
	}
	failure := errs.NewAuthenticationError(subtype, "%v", err).WithCause(errors.Join(err, ErrProofFailed))
	var helperErr *AuthHelperError
	if errors.As(err, &helperErr) {
		if helperErr.Retryable != nil && *helperErr.Retryable {
			failure.WithRetryable()
		}
		if hint := helperErrorHint(helperErr); hint != "" {
			failure.WithHint("%s", hint)
		}
	}
	if unavailable {
		failure.WithHint("check that Auth-Helper is running and its local IPC endpoint is accessible. If sandbox restrictions block access, retry outside the sandbox")
	} else if timedOut {
		failure.WithHint("check that Auth-Helper is responding and retry")
	}
	return failure
}

func (c IPCClient) Heartbeat(ctx context.Context) error {
	return ProofError(errs.SubtypeDPoPProofFailed, c.heartbeat(ctx))
}

func (c IPCClient) heartbeat(ctx context.Context) error {
	var heartbeat heartbeatResult
	dialFailed, err := c.exchange(ctx, "heartbeat", struct{}{}, &heartbeat)
	if err != nil {
		if dialFailed {
			return fmt.Errorf("connect to auth-helper: %w", probeError(ctx, err))
		}
		return fmt.Errorf("auth-helper heartbeat: %w", probeError(ctx, err))
	}
	if heartbeat.Status != "running" {
		return fmt.Errorf("%w: heartbeat status must be running", ErrProtocol)
	}
	return nil
}

// callProof validates each result within the same retry budget as its IPC exchange.
func callProof[T any](ctx context.Context, c IPCClient, operation string, params any, validate func(*T) error) (*T, error) {
	if err := c.heartbeat(ctx); err != nil {
		return nil, err
	}
	opCtx, cancel := context.WithTimeout(ctx, c.requestTimeout())
	defer cancel()
	for attempt := 0; ; attempt++ {
		// A failed decode can partially fill the result. Never reuse it on retry.
		var result T
		dialFailed, err := c.exchange(opCtx, operation, params, &result)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			// The proof uses a new connection after heartbeat. A retry dial
			// failure cannot authorize fallback once the first call reached IPC.
			if dialFailed && attempt == 0 {
				return nil, fmt.Errorf("connect to auth-helper: %w", probeError(ctx, err))
			}
			if errors.Is(err, context.DeadlineExceeded) {
				err = fmt.Errorf("%w (%s): %w", errProofTimeout, operation, err)
			} else {
				err = fmt.Errorf("auth-helper %s: %w", operation, err)
			}
		} else if err = validate(&result); err == nil {
			return &result, nil
		}
		if attempt >= operationMaxRetries || dialFailed || opCtx.Err() != nil {
			return nil, err
		}
		if deadline, ok := opCtx.Deadline(); ok && time.Until(deadline) <= operationRetryDelay {
			return nil, err
		}
		if waitErr := sleepContext(opCtx, operationRetryDelay); waitErr != nil {
			if ctx.Err() != nil {
				return nil, fmt.Errorf("auth-helper %s: %w", operation, ctx.Err())
			}
			return nil, err
		}
	}
}

func (c IPCClient) connectTimeout() time.Duration {
	if c.ConnectTimeout <= 0 {
		return defaultConnectTimeout
	}
	return c.ConnectTimeout
}

func (c IPCClient) requestTimeout() time.Duration {
	if c.RequestTimeout <= 0 {
		return defaultRequestTimeout
	}
	return c.RequestTimeout
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func probeError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if isTransportError(err) {
		return fmt.Errorf("%w: %w", ErrEndpointUnavailable, err)
	}
	return err
}

func isTransportError(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.ErrClosedPipe)
}

// DialContext can outlive Client.Do on cancellation. Carry the dial failure
// through the transport's error chain instead of sharing state with the dialer.
type ipcDialError struct{ cause error }

func (e *ipcDialError) Error() string { return e.cause.Error() }
func (e *ipcDialError) Unwrap() error { return e.cause }

func (c IPCClient) exchange(ctx context.Context, operation string, params, result any) (bool, error) {
	connectTimeout := c.connectTimeout()
	requestTimeout := c.requestTimeout()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if params == nil {
		params = struct{}{}
	}
	id, err := uuid.NewRandom()
	if err != nil {
		return false, err
	}
	request := requestEnvelope{
		ProtocolVersion: protocolVersion,
		RequestID:       id.String(),
		Operation:       operation,
		Params:          params,
	}
	payload, err := json.Marshal(request)
	if err != nil {
		return false, fmt.Errorf("encode request: %w", err)
	}

	transport := &http.Transport{
		Proxy:              nil,
		DisableCompression: true,
		DisableKeepAlives:  true,
		DialContext: func(dialCtx context.Context, _, _ string) (net.Conn, error) {
			cctx, cancel := context.WithTimeout(dialCtx, connectTimeout)
			defer cancel()
			conn, err := dial(cctx, c.Endpoint)
			if err != nil {
				return nil, &ipcDialError{cause: err}
			}
			return conn, nil
		},
	}
	defer transport.CloseIdleConnections()

	reqCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, rpcEndpointURL, bytes.NewReader(payload))
	if err != nil {
		return false, err
	}
	httpReq.Header.Set("Content-Type", "application/json")

	httpResp, err := (&http.Client{Transport: transport}).Do(httpReq)
	if err != nil {
		var dialErr *ipcDialError
		if errors.As(err, &dialErr) {
			return true, errors.Join(ctx.Err(), dialErr.cause)
		}
		return false, fmt.Errorf("send request: %w", errors.Join(ctx.Err(), err))
	}
	body, readErr := io.ReadAll(io.LimitReader(httpResp.Body, maxReplyBytes+1))
	_ = httpResp.Body.Close()
	if readErr != nil {
		if ctx.Err() != nil || isTransportError(readErr) {
			return false, fmt.Errorf("read response: %w", errors.Join(ctx.Err(), readErr))
		}
		return false, fmt.Errorf("%w: read response: %w", ErrProtocol, readErr)
	}
	if len(body) > maxReplyBytes {
		return false, fmt.Errorf("%w: response exceeds size limit", ErrProtocol)
	}

	var response responseEnvelope
	decodeErr := json.Unmarshal(body, &response)
	if decodeErr == nil && response.Error != nil {
		if (response.ProtocolVersion != "" && response.ProtocolVersion != protocolVersion) ||
			(response.RequestID != "" && response.RequestID != request.RequestID) ||
			hasNonNullJSON(response.Result) {
			return false, fmt.Errorf("%w: malformed error envelope", ErrProtocol)
		}
		return false, response.Error
	}
	if httpResp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("%w: unexpected HTTP status %d", ErrProtocol, httpResp.StatusCode)
	}
	if decodeErr != nil {
		return false, fmt.Errorf("%w: decode envelope: %w", ErrProtocol, decodeErr)
	}
	if (response.ProtocolVersion != "" && response.ProtocolVersion != protocolVersion) || response.RequestID != request.RequestID {
		return false, fmt.Errorf("%w: protocol_version or request_id mismatch", ErrProtocol)
	}
	if len(response.Result) == 0 || response.Result[0] != '{' {
		return false, fmt.Errorf("%w: missing result object", ErrProtocol)
	}
	if err := json.Unmarshal(response.Result, result); err != nil {
		return false, fmt.Errorf("%w: decode result: %w", ErrProtocol, err)
	}
	return false, nil
}

func hasNonNullJSON(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}
