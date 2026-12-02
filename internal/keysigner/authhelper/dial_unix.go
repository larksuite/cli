// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

//go:build !windows

package authhelper

import (
	"context"
	"errors"
	"net"
	"path/filepath"
)

func dial(ctx context.Context, endpoint string) (net.Conn, error) {
	if !filepath.IsAbs(endpoint) {
		return nil, errors.New("auth-helper endpoint must be an absolute Unix socket path")
	}
	return (&net.Dialer{}).DialContext(ctx, "unix", endpoint)
}
