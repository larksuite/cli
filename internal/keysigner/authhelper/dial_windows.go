// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

//go:build windows

package authhelper

import (
	"context"
	"errors"
	"net"
	"strings"

	"github.com/Microsoft/go-winio"
)

func dial(ctx context.Context, endpoint string) (net.Conn, error) {
	const prefix = `\\.\pipe\`
	if len(endpoint) <= len(prefix) || !strings.EqualFold(endpoint[:len(prefix)], prefix) ||
		strings.ContainsAny(endpoint[len(prefix):], `\/`) {
		return nil, errors.New("auth-helper endpoint must be a local named pipe")
	}
	conn, err := winio.DialPipeContext(ctx, endpoint)
	if err != nil {
		// Mirror Unix net.Dialer by wrapping pipe dial failures as *net.OpError so
		// transport classification reliably treats every unreachable pipe as net.Error.
		return nil, &net.OpError{Op: "dial", Net: "pipe", Err: err}
	}
	return conn, nil
}
