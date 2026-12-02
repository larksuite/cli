// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

// Package authhelper implements the CLI side of the local Auth-Helper protocol.
package authhelper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/larksuite/cli/errs"
)

const protocolVersion = "1"

// IPCClient connects to the configured local endpoint for each operation.
// Zero timeouts use 2s for dialing and 30s per request.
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
type AuthHelperError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *AuthHelperError) Error() string { return e.Code + ": " + e.Message }

// ErrProtocol indicates that the helper sent a response the CLI cannot use.
var ErrProtocol = errors.New("invalid auth-helper response")

// ErrEndpointUnavailable means dialing or exchanging the heartbeat failed at the
// transport layer, before the helper accepted a proof request.
var ErrEndpointUnavailable = errors.New("auth-helper IPC endpoint unavailable")

// ErrProofFailed identifies proof failures originating from Auth-Helper.
var ErrProofFailed = errors.New("auth-helper proof failed")

// ProofError preserves the helper's diagnostic under the caller's proof subtype.
func ProofError(subtype errs.Subtype, err error) error {
	if err == nil || errs.IsTyped(err) {
		return err
	}
	unavailable := errors.Is(err, ErrEndpointUnavailable)
	if !unavailable && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		return err
	}
	failure := errs.NewAuthenticationError(subtype, "%v", err).WithCause(errors.Join(err, ErrProofFailed))
	if unavailable {
		failure.WithHint("check that Auth-Helper is running and its local IPC endpoint is accessible. If sandbox restrictions block access, retry outside the sandbox")
	}
	return failure
}

func (c IPCClient) Heartbeat(ctx context.Context) error {
	return ProofError(errs.SubtypeDPoPProofFailed, c.call(ctx, "heartbeat", nil, nil))
}

func (c IPCClient) call(ctx context.Context, operation string, params, result any) error {
	connectTimeout := c.ConnectTimeout
	if connectTimeout == 0 {
		connectTimeout = 2 * time.Second
	}
	connectCtx, cancel := context.WithTimeout(ctx, connectTimeout)
	conn, err := dial(connectCtx, c.Endpoint)
	cancel()
	if err != nil {
		return fmt.Errorf("connect to auth-helper: %w", probeError(ctx, err))
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	// Keep a single JSON stream for both replies, bounded until the connection closes.
	const maxReplyBytes = 1 << 20
	decoder := json.NewDecoder(io.LimitReader(conn, maxReplyBytes))
	var heartbeat heartbeatResult
	if err := c.exchange(ctx, conn, decoder, "heartbeat", struct{}{}, &heartbeat); err != nil {
		return fmt.Errorf("auth-helper heartbeat: %w", probeError(ctx, err))
	}
	if heartbeat.Status != "running" {
		return fmt.Errorf("%w: heartbeat status must be running", ErrProtocol)
	}
	if operation == "heartbeat" {
		return nil
	}
	if err := c.exchange(ctx, conn, decoder, operation, params, result); err != nil {
		return fmt.Errorf("auth-helper %s: %w", operation, err)
	}
	return nil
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
	return errors.As(err, &netErr) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe)
}

func (c IPCClient) exchange(ctx context.Context, conn net.Conn, decoder *json.Decoder, operation string, params, result any) error {
	timeout := c.RequestTimeout
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		return err
	}
	id, err := uuid.NewRandom()
	if err != nil {
		return err
	}
	request := requestEnvelope{
		ProtocolVersion: protocolVersion,
		RequestID:       id.String(),
		Operation:       operation,
		Params:          params,
	}
	if err := json.NewEncoder(conn).Encode(request); err != nil {
		return fmt.Errorf("write request: %w", errors.Join(ctx.Err(), err))
	}
	var response responseEnvelope
	if err := decoder.Decode(&response); err != nil {
		if ctx.Err() != nil || isTransportError(err) {
			return fmt.Errorf("read response: %w", errors.Join(ctx.Err(), err))
		}
		return fmt.Errorf("%w: decode envelope: %w", ErrProtocol, err)
	}
	if response.ProtocolVersion != protocolVersion || response.RequestID != request.RequestID {
		return fmt.Errorf("%w: protocol_version or request_id mismatch", ErrProtocol)
	}
	if response.Error != nil {
		if response.Result != nil || response.Error.Code == "" || response.Error.Message == "" {
			return fmt.Errorf("%w: malformed error envelope", ErrProtocol)
		}
		return response.Error
	}
	if len(response.Result) == 0 || response.Result[0] != '{' {
		return fmt.Errorf("%w: missing result object", ErrProtocol)
	}
	if err := json.Unmarshal(response.Result, result); err != nil {
		return fmt.Errorf("%w: decode result: %w", ErrProtocol, err)
	}
	return nil
}
