// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package signingstore

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"time"

	"github.com/larksuite/cli/errs"
	"github.com/larksuite/cli/internal/validate"
	"github.com/larksuite/cli/internal/vfs"
)

const (
	storageAccessHint   = "check that local CLI storage is accessible and retry; if sandbox restrictions block access, retry outside the sandbox"
	storeLockTimeout    = 60 * time.Second
	storeLockRetryDelay = 500 * time.Millisecond
)

var processLocks sync.Map

// FileLock holds an acquired cross-process lock file handle.
type FileLock struct {
	unlock func() error
}

// Unlock releases the held cross-process lock.
func (l *FileLock) Unlock() error {
	if l == nil || l.unlock == nil {
		return nil
	}
	return l.unlock()
}

// AcquireStoreFileLock takes only the cross-process lock. The caller prepares
// the directory, serializes local access and releases the lock with Unlock.
func AcquireStoreFileLock(ctx context.Context, lockPath string) (*FileLock, error) {
	return acquireFileLock(ctx, lockPath, storeLockRetryDelay)
}

// WithStoreLock serializes by the actual lock path. It is not reentrant;
// fn must not call another store method holding the same path.
func WithStoreLock(ctx context.Context, lockPath string, fn func() error) (err error) {
	lockContext := ctx
	cancel := func() {}
	if lockContext == nil {
		lockContext, cancel = context.WithTimeout(context.Background(), storeLockTimeout)
	} else if _, hasDeadline := lockContext.Deadline(); !hasDeadline {
		lockContext, cancel = context.WithTimeout(lockContext, storeLockTimeout)
	}
	defer cancel()

	lockDir, err := validate.SafeEnvDirPath(filepath.Dir(lockPath), "key store lock directory")
	if err != nil {
		return err
	}
	lockPath = filepath.Join(lockDir, filepath.Base(lockPath))
	candidate := make(chan struct{}, 1)
	candidate <- struct{}{}
	value, _ := processLocks.LoadOrStore(lockPath, candidate)
	processLock := value.(chan struct{})
	select {
	case <-lockContext.Done():
		return lockContext.Err()
	case <-processLock:
	}
	defer func() { processLock <- struct{}{} }()
	if err := lockContext.Err(); err != nil {
		return err
	}

	if err := vfs.MkdirAll(lockDir, 0700); err != nil {
		return errs.NewInternalError(errs.SubtypeFileIO, "failed to prepare key storage lock").
			WithCause(err).
			WithHint("%s", storageAccessHint)
	}
	fileLock, err := AcquireStoreFileLock(lockContext, lockPath)
	if errors.Is(err, context.DeadlineExceeded) {
		return errs.NewInternalError(errs.SubtypeStorage, "timed out waiting for key storage lock").
			WithRetryable().
			WithCause(context.DeadlineExceeded).
			WithHint("Retry the command.")
	}
	if err != nil {
		return errs.NewInternalError(errs.SubtypeFileIO, "failed to acquire key storage lock").
			WithCause(err).
			WithHint("%s", storageAccessHint)
	}
	defer func() {
		if unlockErr := fileLock.Unlock(); err == nil && unlockErr != nil {
			err = errs.NewInternalError(errs.SubtypeFileIO, "failed to release key storage lock").
				WithCause(unlockErr).
				WithHint("%s", storageAccessHint)
		}
	}()
	return fn()
}
