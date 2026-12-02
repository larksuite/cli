// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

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
	return winio.DialPipeContext(ctx, endpoint)
}
