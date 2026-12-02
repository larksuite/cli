// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package auth

import (
	"encoding/json"
	"errors"
	"os"
	"testing"

	"github.com/larksuite/cli/internal/dpop"
	"github.com/larksuite/cli/internal/vfs"
)

func TestLoginRequestedScopeCache_RoundTrip(t *testing.T) {
	setupLoginConfigDir(t)

	deviceCode := "device/code:123"
	want := loginScopeCacheRecord{
		RequestedScope:     "im:message:send im:message:reply",
		ProofProvider:      dpop.AuthHelperProviderName,
		AuthHelperEndpoint: "/var/larksuite-auth-helper/rpc.sock",
	}

	if err := saveLoginScopeCache(deviceCode, want); err != nil {
		t.Fatalf("saveLoginScopeCache() error = %v", err)
	}
	got, err := loadLoginScopeCache(deviceCode)
	if err != nil {
		t.Fatalf("loadLoginScopeCache() error = %v", err)
	}
	if got != want {
		t.Fatalf("record = %+v, want %+v", got, want)
	}
	data, err := vfs.ReadFile(loginScopeCachePath(deviceCode))
	if err != nil {
		t.Fatal(err)
	}
	var saved map[string]string
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	if saved["auth_helper_endpoint"] != want.AuthHelperEndpoint {
		t.Fatalf("saved helper endpoint fields = %s", data)
	}
	if err := removeLoginRequestedScope(deviceCode); err != nil {
		t.Fatalf("removeLoginRequestedScope() error = %v", err)
	}
	if _, err := vfs.Stat(loginScopeCachePath(deviceCode)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Stat(cachePath) error = %v, want not exist", err)
	}
}

func TestLoadLoginRequestedScope_MissingReturnsEmpty(t *testing.T) {
	setupLoginConfigDir(t)

	got, err := loadLoginScopeCache("missing-device-code")
	if err != nil {
		t.Fatalf("loadLoginScopeCache() error = %v", err)
	}
	if got != (loginScopeCacheRecord{}) {
		t.Fatalf("requestedScope = %q, want empty", got)
	}
}
