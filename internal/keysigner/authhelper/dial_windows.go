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
	"golang.org/x/sys/windows"
)

func dial(ctx context.Context, endpoint string) (net.Conn, error) {
	const prefix = `\\.\pipe\`
	if len(endpoint) <= len(prefix) || !strings.EqualFold(endpoint[:len(prefix)], prefix) ||
		strings.ContainsAny(endpoint[len(prefix):], `\/`) {
		return nil, errors.New("auth-helper endpoint must be a local named pipe")
	}
	// Request only pipe read/write data access (not GENERIC_READ|GENERIC_WRITE,
	// which also asks for FILE_WRITE_ATTRIBUTES/READ_CONTROL denied by hardened
	// Auth-Helper pipe DACLs) and SECURITY_IDENTIFICATION so Auth-Helper can
	// verify the caller's token via ImpersonateNamedPipeClient + OpenThreadToken
	// without granting resource impersonation.
	conn, err := winio.DialPipeAccessImpLevel(
		ctx,
		endpoint,
		windows.FILE_READ_DATA|windows.FILE_WRITE_DATA,
		winio.PipeImpLevelIdentification,
	)
	if err != nil {
		// Mirror Unix net.Dialer by wrapping pipe dial failures as *net.OpError so
		// transport classification reliably treats every unreachable pipe as net.Error.
		return nil, &net.OpError{Op: "dial", Net: "pipe", Err: err}
	}
	return conn, nil
}
