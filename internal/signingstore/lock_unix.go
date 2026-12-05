// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

//go:build !windows

package signingstore

import (
	"context"
	"time"

	"github.com/gofrs/flock"
)

func acquireFileLock(ctx context.Context, lockPath string, retryDelay time.Duration) (*FileLock, error) {
	fileLock := flock.New(lockPath)
	locked, err := fileLock.TryLockContext(ctx, retryDelay)
	if err != nil {
		return nil, err
	}
	if !locked {
		return nil, context.DeadlineExceeded
	}
	return &FileLock{unlock: fileLock.Unlock}, nil
}
