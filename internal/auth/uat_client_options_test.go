// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package auth

import (
	"bytes"
	"testing"

	"github.com/larksuite/cli/internal/core"
	"github.com/larksuite/cli/internal/dpop"
	"github.com/larksuite/cli/internal/keysigner"
)

// TestNewUATCallOptions validates the extraction of options from CLI config.
func TestNewUATCallOptions(t *testing.T) {
	cfg := &core.CliConfig{
		AppID:      "app123",
		AppSecret:  "secret",
		Brand:      core.BrandLark,
		UserOpenId: "ou_test",
		AuthMethod: core.AuthMethodPrivateKeyJWTLocalKeyPair, KeyLabel: "key-1",
		DPoPMode: core.DPoPModeRequired, CredentialSource: core.CredentialSourceLocal,
	}
	errOut := &bytes.Buffer{}

	signer := newFakeAuthSigner(t)
	selector := keysigner.DeviceCertSelector{CertSAN: "device.example"}
	opts := NewUATCallOptions(cfg, errOut, signer, NewTerminalPolicy(ProofProviderConfig{Name: dpop.DeviceCertProviderName, DeviceCertSelector: selector}))

	if opts.AppId != "app123" {
		t.Errorf("AppId = %q, want app123", opts.AppId)
	}
	if opts.AppSecret != "secret" {
		t.Errorf("AppSecret = %q, want secret", opts.AppSecret)
	}
	if opts.Domain != core.BrandLark {
		t.Errorf("Domain = %q, want lark", opts.Domain)
	}
	if opts.UserOpenId != "ou_test" {
		t.Errorf("UserOpenId = %q, want ou_test", opts.UserOpenId)
	}
	if opts.ErrOut != errOut {
		t.Error("ErrOut not set correctly")
	}
	if local, ok := opts.AssertionProvider.(*LocalAssertionProvider); !ok || local.KeyLabel != cfg.KeyLabel || local.Signer != signer {
		t.Fatal("lost signing-key configuration")
	}
	if opts.DPoPMode != cfg.DPoPMode || opts.DPoPKeyStore == nil {
		t.Fatal("lost local DPoP policy")
	}
	if candidates := opts.Policy.Candidates(); len(candidates) != 1 || candidates[0].Name != dpop.DeviceCertProviderName || candidates[0].DeviceCertSelector.CertSAN != selector.CertSAN {
		t.Fatal("lost device certificate selector for UAT refresh")
	}
}
