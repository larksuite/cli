// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

//go:build windows

package keysigner

import (
	"context"
	"errors"
	"fmt"
	"syscall"
	"testing"

	"golang.org/x/sys/windows"
)

func TestWindowsStoreErrorClassification(t *testing.T) {
	if !isMissingWindowsStoreErr(windows.ERROR_FILE_NOT_FOUND) {
		t.Fatal("ERROR_FILE_NOT_FOUND must be classified as missing store")
	}
	if !isMissingWindowsStoreErr(fmt.Errorf("wrapped: %w", windows.ERROR_FILE_NOT_FOUND)) {
		t.Fatal("wrapped ERROR_FILE_NOT_FOUND must be classified as missing store")
	}
	if isMissingWindowsStoreErr(windows.ERROR_ACCESS_DENIED) {
		t.Fatal("ERROR_ACCESS_DENIED must not be classified as missing store")
	}

	if !isEndOfWindowsStoreErr(syscall.Errno(windows.CRYPT_E_NOT_FOUND)) {
		t.Fatal("CRYPT_E_NOT_FOUND must end certificate enumeration")
	}
	if !isEndOfWindowsStoreErr(windows.ERROR_NO_MORE_FILES) {
		t.Fatal("ERROR_NO_MORE_FILES must end certificate enumeration")
	}
	if isEndOfWindowsStoreErr(windows.ERROR_ACCESS_DENIED) {
		t.Fatal("ERROR_ACCESS_DENIED must not end certificate enumeration")
	}
}

func TestReadDeviceCertificatesMissingCANotFound(t *testing.T) {
	certs, err := ReadDeviceCertificates(context.Background(), DeviceCertSelector{
		CommonNames: []string{"NonExistent-Windows-DeviceCert-Issuer-99999"},
	})
	if len(certs) != 0 {
		t.Fatalf("unexpected matching certs: %d", len(certs))
	}
	if !errors.Is(err, ErrDeviceCertNotFound) {
		t.Fatalf("ReadDeviceCertificates error = %v, want ErrDeviceCertNotFound", err)
	}
}
