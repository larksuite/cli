// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

//go:build windows

package signingstore

import (
	"context"
	"errors"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

func acquireFileLock(ctx context.Context, lockPath string, retryDelay time.Duration) (*FileLock, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	handle, err := openWindowsLockHandle(lockPath)
	if err != nil {
		return nil, err
	}
	if retryDelay <= 0 {
		retryDelay = time.Millisecond
	}
	var overlapped windows.Overlapped
	const flags = windows.LOCKFILE_EXCLUSIVE_LOCK | windows.LOCKFILE_FAIL_IMMEDIATELY
	for {
		err := windows.LockFileEx(handle, flags, 0, 1, 0, &overlapped)
		if err == nil {
			var released bool
			return &FileLock{unlock: func() error {
				if released {
					return nil
				}
				released = true
				var unlockOverlapped windows.Overlapped
				unlockErr := windows.UnlockFileEx(handle, 0, 1, 0, &unlockOverlapped)
				closeErr := windows.CloseHandle(handle)
				return errors.Join(unlockErr, closeErr)
			}}, nil
		}
		if !errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			_ = windows.CloseHandle(handle)
			return nil, &os.PathError{Op: "lock", Path: lockPath, Err: err}
		}
		timer := time.NewTimer(retryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			_ = windows.CloseHandle(handle)
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

func openWindowsLockHandle(lockPath string) (windows.Handle, error) {
	pathPtr, err := windows.UTF16PtrFromString(lockPath)
	if err != nil {
		return 0, &os.PathError{Op: "open", Path: lockPath, Err: err}
	}
	const shareMode = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE
	handle, err := windows.CreateFile(
		pathPtr,
		windows.GENERIC_READ|windows.GENERIC_WRITE,
		shareMode,
		nil,
		windows.OPEN_ALWAYS,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err == nil {
		return handle, nil
	}
	// On a read-only filesystem (e.g. sandbox write-deny ACLs or read-only volume),
	// an existing lock file can still be opened read-only and locked via LockFileEx,
	// matching Unix flock(2) on an O_RDONLY descriptor.
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_WRITE_PROTECT) {
		roHandle, roErr := windows.CreateFile(
			pathPtr,
			windows.GENERIC_READ,
			shareMode,
			nil,
			windows.OPEN_EXISTING,
			windows.FILE_ATTRIBUTE_NORMAL,
			0,
		)
		if roErr == nil {
			return roHandle, nil
		}
	}
	return 0, &os.PathError{Op: "open", Path: lockPath, Err: err}
}
