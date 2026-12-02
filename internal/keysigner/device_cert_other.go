//go:build !darwin && !windows

// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package keysigner

import "context"

func scanDeviceCertificates(context.Context, *deviceCertScan) error {
	return ErrDeviceCertUnsupported
}
