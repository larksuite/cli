// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package mail

import (
	"encoding/base64"
	"errors"
	"io"
	netmail "net/mail"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/larksuite/cli/errs"
	"github.com/larksuite/cli/internal/httpmock"
	"github.com/larksuite/cli/shortcuts/common"
	draftpkg "github.com/larksuite/cli/shortcuts/mail/draft"
)

func parseCapturedFromHeader(t *testing.T, eml string) *netmail.Address {
	t.Helper()
	msg, err := netmail.ReadMessage(strings.NewReader(eml))
	if err != nil {
		t.Fatalf("net/mail.ReadMessage() error = %v\nEML:\n%s", err, eml)
	}
	fromRaw := msg.Header.Get("From")
	if fromRaw == "" {
		t.Fatalf("missing From header in EML:\n%s", eml)
	}
	addr, err := netmail.ParseAddress(fromRaw)
	if err != nil {
		t.Fatalf("net/mail.ParseAddress(%q) error = %v\nEML:\n%s", fromRaw, err, eml)
	}
	return addr
}

func stubSendAsAddresses(reg *httpmock.Registry, mailboxID string, addrs []map[string]interface{}) *httpmock.Stub {
	stub := &httpmock.Stub{
		Method: "GET",
		URL:    "/user_mailboxes/" + mailboxID + "/settings/send_as",
		Body: map[string]interface{}{
			"code": 0,
			"data": map[string]interface{}{
				"sendable_addresses": addrs,
			},
		},
	}
	reg.Register(stub)
	return stub
}

func registerDraftCaptureForMailbox(reg *httpmock.Registry, mailboxID string) *httpmock.Stub {
	createStub := &httpmock.Stub{
		Method: "POST",
		URL:    "/user_mailboxes/" + mailboxID + "/drafts",
		Body: map[string]interface{}{
			"code": 0,
			"data": map[string]interface{}{"draft_id": "draft_from_001"},
		},
	}
	reg.Register(createStub)
	return createStub
}

func TestResolveComposeMailboxID_DisplayNameFrom(t *testing.T) {
	tests := []struct {
		name    string
		mailbox string
		from    string
		want    string
	}{
		{"display name without mailbox", "", "Me Example <me@example.com>", "me@example.com"},
		{"quoted display name with comma", "", `"Doe, Jane" <jane@example.com>`, "jane@example.com"},
		{"unicode display name", "", "张三 <zhangsan@example.com>", "zhangsan@example.com"},
		{"angle bracket bare address", "", "<me@example.com>", "me@example.com"},
		{"mailbox overrides display-name from", "owner@example.com", "Support <alias@example.com>", "owner@example.com"},
		{"mailbox me overrides display-name from", "me", "Support <alias@example.com>", "me"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := &cobra.Command{Use: "test"}
			cmd.Flags().String("from", "", "")
			cmd.Flags().String("mailbox", "", "")
			if tt.from != "" {
				_ = cmd.Flags().Set("from", tt.from)
			}
			if tt.mailbox != "" {
				_ = cmd.Flags().Set("mailbox", tt.mailbox)
			}
			rt := &common.RuntimeContext{Cmd: cmd}
			if got := resolveComposeMailboxID(rt); got != tt.want {
				t.Errorf("resolveComposeMailboxID() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestResolveComposeSenderEmail_DisplayNameFrom(t *testing.T) {
	tests := []struct {
		name    string
		mailbox string
		from    string
		want    string
	}{
		{"display name only", "", "Me <me@example.com>", "me@example.com"},
		{"quoted display name with mailbox", "me@example.com", `"Me Example" <me@example.com>`, "me@example.com"},
		{"alias display name takes priority over mailbox", "owner@example.com", "Team <alias@example.com>", "alias@example.com"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := &cobra.Command{Use: "test"}
			cmd.Flags().String("from", "", "")
			cmd.Flags().String("mailbox", "", "")
			if tt.from != "" {
				_ = cmd.Flags().Set("from", tt.from)
			}
			if tt.mailbox != "" {
				_ = cmd.Flags().Set("mailbox", tt.mailbox)
			}
			rt := &common.RuntimeContext{Cmd: cmd}
			if got := resolveComposeSenderEmail(rt); got != tt.want {
				t.Errorf("resolveComposeSenderEmail() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestValidateComposeFromFlag(t *testing.T) {
	validCases := []string{
		"",
		"   ",
		"me@example.com",
		"Me <me@example.com>",
		`"Me Example" <me@example.com>`,
		`"Doe, Jane" <jane@example.com>`,
		`"Alice \"Ace\"" <alice@example.com>`,
		"=?utf-8?q?=E5=BC=A0=E4=B8=89?= <zhangsan@example.com>",
		"张三 <zhangsan@example.com>",
		"<me@example.com>",
	}
	for _, raw := range validCases {
		t.Run("valid/"+raw, func(t *testing.T) {
			if err := validateComposeFromFlag(newRuntimeWithFrom(raw)); err != nil {
				t.Errorf("validateComposeFromFlag(%q) unexpected error: %v", raw, err)
			}
		})
	}

	invalidCases := []struct {
		name string
		raw  string
	}{
		{"empty angle brackets with name", "Me <>"},
		{"empty angle brackets", "<>"},
		{"unclosed angle bracket", "Me <me@example.com"},
		{"trailing text after angle bracket", "Me <me@example.com> extra"},
		{"space without angle brackets", "Me me@example.com"},
		{"multiple comma-separated bare addresses", "a@example.com, b@example.com"},
		{"multiple display-name addresses", "Alice <alice@example.com>, Bob <bob@example.com>"},
		{"header injection CRLF", "Me\r\nBcc: evil@example.com <me@example.com>"},
		{"encoded-word CRLF injection", "=?utf-8?q?Me=0d=0aEvil?= <me@example.com>"},
		{"bidi override character", "Me \u202e <me@example.com>"},
	}
	for _, tc := range invalidCases {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			err := validateComposeFromFlag(newRuntimeWithFrom(tc.raw))
			if err == nil {
				t.Fatalf("validateComposeFromFlag(%q) = nil, want validation error", tc.raw)
			}
			var valErr *errs.ValidationError
			if !errors.As(err, &valErr) {
				t.Fatalf("expected *errs.ValidationError, got %T: %v", err, err)
			}
			if valErr.Param != "--from" {
				t.Errorf("ValidationError.Param = %q, want %q", valErr.Param, "--from")
			}
		})
	}
}

func TestParseComposeFromFlag_DecodesRFCDisplayNamesAndRejectsLists(t *testing.T) {
	t.Run("quoted pair display name", func(t *testing.T) {
		got := parseComposeFromFlag(newRuntimeWithFrom(`"Alice \"Ace\"" <alice@example.com>`))
		if got.Name != `Alice "Ace"` || got.Email != "alice@example.com" {
			t.Fatalf("parseComposeFromFlag() = %+v, want Name=%q Email=%q", got, `Alice "Ace"`, "alice@example.com")
		}
	})

	t.Run("rfc2047 encoded-word display name", func(t *testing.T) {
		got := parseComposeFromFlag(newRuntimeWithFrom("=?utf-8?q?=E5=BC=A0=E4=B8=89?= <zhangsan@example.com>"))
		if got.Name != "张三" || got.Email != "zhangsan@example.com" {
			t.Fatalf("parseComposeFromFlag() = %+v, want Name=%q Email=%q", got, "张三", "zhangsan@example.com")
		}
	})

	t.Run("multi-address list does not silently select last address", func(t *testing.T) {
		got := parseComposeFromFlag(newRuntimeWithFrom("Alice <alice@example.com>, Bob <bob@example.com>"))
		if got != (Mailbox{}) {
			t.Fatalf("parseComposeFromFlag(multi-address) = %+v, want zero Mailbox", got)
		}
	})

	t.Run("quoted local-part preserves spaces", func(t *testing.T) {
		got := parseComposeFromFlag(newRuntimeWithFrom(`" alice "@example.com`))
		if got.Email != " alice @example.com" {
			t.Fatalf("parseComposeFromFlag() Email = %q, want %q", got.Email, " alice @example.com")
		}
	})

	t.Run("legacy bare mailbox token preserved", func(t *testing.T) {
		got := parseComposeFromFlag(newRuntimeWithFrom("me"))
		if got.Name != "" || got.Email != "me" {
			t.Fatalf("parseComposeFromFlag(me) = %+v, want Email=%q", got, "me")
		}
	})
}

func TestEffectiveFromBeforeOp(t *testing.T) {
	snap := &draftpkg.DraftSnapshot{
		From: []draftpkg.Address{{Name: "Alice", Address: "a@example.com"}},
	}

	t.Run("uses snapshot From when no preceding From ops", func(t *testing.T) {
		got := effectiveFromBeforeOp(snap, nil)
		if got.Name != "Alice" || got.Email != "a@example.com" {
			t.Fatalf("effectiveFromBeforeOp() = %+v, want Alice <a@example.com>", got)
		}
	})

	t.Run("applies preceding set_header From edit", func(t *testing.T) {
		ops := []draftpkg.PatchOp{
			{Op: "set_header", Name: "From", Value: `"Bob \"B\"" <b@example.com>`},
		}
		got := effectiveFromBeforeOp(snap, ops)
		if got.Name != `Bob "B"` || got.Email != "b@example.com" {
			t.Fatalf("effectiveFromBeforeOp() = %+v, want Bob \"B\" <b@example.com>", got)
		}
	})

	t.Run("ignores untrimmed header name that patch applier treats as separate header", func(t *testing.T) {
		ops := []draftpkg.PatchOp{
			{Op: "set_header", Name: " From", Value: "Bob <b@example.com>"},
		}
		got := effectiveFromBeforeOp(snap, ops)
		if got.Name != "Alice" || got.Email != "a@example.com" {
			t.Fatalf("effectiveFromBeforeOp() = %+v, want unchanged Alice <a@example.com>", got)
		}
	})

	t.Run("selects first address from multi-address From header like draft parser", func(t *testing.T) {
		ops := []draftpkg.PatchOp{
			{Op: "set_header", Name: "From", Value: "Carol <carol@example.com>, Bob <bob@example.com>"},
		}
		got := effectiveFromBeforeOp(snap, ops)
		if got.Name != "Carol" || got.Email != "carol@example.com" {
			t.Fatalf("effectiveFromBeforeOp() = %+v, want Carol <carol@example.com>", got)
		}
	})

	t.Run("clears From after remove_header", func(t *testing.T) {
		ops := []draftpkg.PatchOp{
			{Op: "remove_header", Name: "from"},
		}
		got := effectiveFromBeforeOp(snap, ops)
		if got != (Mailbox{}) {
			t.Fatalf("effectiveFromBeforeOp() = %+v, want zero Mailbox", got)
		}
	})
}

func TestLookupSendAsDisplayName(t *testing.T) {
	addrs := parseSendAsAddresses(map[string]interface{}{
		"sendable_addresses": []interface{}{
			map[string]interface{}{"email_address": "me@example.com", "email_type": "USER_PRIMARY", "name": "  Me Example\r\n "},
			map[string]interface{}{"email_address": "alias@example.com", "email_type": "USER_ALIAS", "name": "Support Team"},
			map[string]interface{}{"email_address": "noname@example.com", "email_type": "USER_ALIAS", "name": ""},
		},
	})

	if got := lookupSendAsDisplayName(addrs, "ME@EXAMPLE.COM"); got != "Me Example" {
		t.Errorf("case-insensitive primary lookup = %q, want %q", got, "Me Example")
	}
	if got := lookupSendAsDisplayName(addrs, "alias@example.com"); got != "Support Team" {
		t.Errorf("alias lookup = %q, want %q", got, "Support Team")
	}
	if got := lookupSendAsDisplayName(addrs, "noname@example.com"); got != "" {
		t.Errorf("empty-name entry lookup = %q, want empty", got)
	}
	if got := lookupSendAsDisplayName(addrs, "unknown@example.com"); got != "" {
		t.Errorf("unmatched address lookup = %q, want empty (must not borrow another address's name)", got)
	}
}

func TestMailSend_FromDisplayNameFromSendAs(t *testing.T) {
	f, stdout, _, reg := mailShortcutTestFactoryWithSendScope(t)
	stubMailboxProfile(reg, "me@example.com")
	stubSendAsAddresses(reg, "me", []map[string]interface{}{
		{"email_address": "me@example.com", "email_type": "USER_PRIMARY", "name": "Me Example"},
	})
	createStub := registerDraftCaptureForMailbox(reg, "me")

	if err := runMountedMailShortcut(t, MailSend, []string{
		"+send",
		"--to", "bob@example.com",
		"--subject", "hello",
		"--body", "world",
		"--no-signature",
	}, f, stdout); err != nil {
		t.Fatalf("+send failed: %v", err)
	}

	eml := decodeCapturedRawEML(t, createStub.CapturedBody)
	from := parseCapturedFromHeader(t, eml)
	if from.Name != "Me Example" || from.Address != "me@example.com" {
		t.Fatalf("From = %+v, want Name=%q Address=%q\nEML:\n%s", from, "Me Example", "me@example.com", eml)
	}
}

func TestMailSend_FromDisplayNameConfirmSend(t *testing.T) {
	f, stdout, _, reg := mailShortcutTestFactoryWithSendScope(t)
	stubMailboxProfile(reg, "me@example.com")
	stubSendAsAddresses(reg, "me", []map[string]interface{}{
		{"email_address": "me@example.com", "email_type": "USER_PRIMARY", "name": "Me Example"},
	})
	createStub := registerDraftCaptureStubs(reg)

	if err := runMountedMailShortcut(t, MailSend, []string{
		"+send",
		"--to", "bob@example.com",
		"--subject", "hello",
		"--body", "world",
		"--confirm-send",
		"--no-signature",
	}, f, stdout); err != nil {
		t.Fatalf("+send --confirm-send failed: %v", err)
	}

	eml := decodeCapturedRawEML(t, createStub.CapturedBody)
	from := parseCapturedFromHeader(t, eml)
	if from.Name != "Me Example" || from.Address != "me@example.com" {
		t.Fatalf("From = %+v, want Name=%q Address=%q\nEML:\n%s", from, "Me Example", "me@example.com", eml)
	}
}

func TestMailSend_FromUnicodeDisplayNameFromSendAs(t *testing.T) {
	f, stdout, _, reg := mailShortcutTestFactoryWithSendScope(t)
	stubMailboxProfile(reg, "me@example.com")
	stubSendAsAddresses(reg, "me", []map[string]interface{}{
		{"email_address": "me@example.com", "email_type": "USER_PRIMARY", "name": "张三"},
	})
	createStub := registerDraftCaptureForMailbox(reg, "me")

	if err := runMountedMailShortcut(t, MailSend, []string{
		"+send",
		"--to", "bob@example.com",
		"--subject", "你好",
		"--body", "测试正文",
		"--no-signature",
	}, f, stdout); err != nil {
		t.Fatalf("+send failed: %v", err)
	}

	eml := decodeCapturedRawEML(t, createStub.CapturedBody)
	from := parseCapturedFromHeader(t, eml)
	if from.Name != "张三" || from.Address != "me@example.com" {
		t.Fatalf("From = %+v, want Name=%q Address=%q\nEML:\n%s", from, "张三", "me@example.com", eml)
	}
}

func TestMailSend_FromBareAliasResolvesAliasDisplayName(t *testing.T) {
	f, stdout, _, reg := mailShortcutTestFactoryWithSendScope(t)
	stubSendAsAddresses(reg, "me", []map[string]interface{}{
		{"email_address": "me@example.com", "email_type": "USER_PRIMARY", "name": "Me Primary"},
		{"email_address": "alias@example.com", "email_type": "USER_ALIAS", "name": "Support Alias"},
	})
	createStub := registerDraftCaptureForMailbox(reg, "me")

	if err := runMountedMailShortcut(t, MailSend, []string{
		"+send",
		"--mailbox", "me",
		"--from", "alias@example.com",
		"--to", "bob@example.com",
		"--subject", "alias test",
		"--body", "body",
		"--no-signature",
	}, f, stdout); err != nil {
		t.Fatalf("+send with alias failed: %v", err)
	}

	eml := decodeCapturedRawEML(t, createStub.CapturedBody)
	from := parseCapturedFromHeader(t, eml)
	if from.Name != "Support Alias" || from.Address != "alias@example.com" {
		t.Fatalf("From = %+v, want Name=%q Address=%q\nEML:\n%s", from, "Support Alias", "alias@example.com", eml)
	}
}

func TestMailSend_FromSharedMailboxResolvesDisplayName(t *testing.T) {
	f, stdout, _, reg := mailShortcutTestFactoryWithSendScope(t)
	stubSendAsAddresses(reg, "shared@example.com", []map[string]interface{}{
		{"email_address": "shared@example.com", "email_type": "PUBLIC_MAILBOX", "name": "Shared Desk"},
	})
	createStub := registerDraftCaptureForMailbox(reg, "shared@example.com")

	if err := runMountedMailShortcut(t, MailSend, []string{
		"+send",
		"--mailbox", "shared@example.com",
		"--to", "bob@example.com",
		"--subject", "shared mailbox",
		"--body", "body",
		"--no-signature",
	}, f, stdout); err != nil {
		t.Fatalf("+send with shared mailbox failed: %v", err)
	}

	eml := decodeCapturedRawEML(t, createStub.CapturedBody)
	from := parseCapturedFromHeader(t, eml)
	if from.Name != "Shared Desk" || from.Address != "shared@example.com" {
		t.Fatalf("From = %+v, want Name=%q Address=%q\nEML:\n%s", from, "Shared Desk", "shared@example.com", eml)
	}
}

func TestMailSend_FromExplicitDisplayNameWithoutMailbox(t *testing.T) {
	f, stdout, _, reg := mailShortcutTestFactoryWithSendScope(t)
	// Must post to /user_mailboxes/me@example.com/drafts (NOT Me%20%3Cme@example.com%3E),
	// and must not require /profile or /settings/send_as when display name is explicit.
	createStub := registerDraftCaptureForMailbox(reg, "me@example.com")

	if err := runMountedMailShortcut(t, MailSend, []string{
		"+send",
		"--from", "Me <me@example.com>",
		"--to", "bob@example.com",
		"--subject", "explicit from",
		"--body", "body",
		"--no-signature",
	}, f, stdout); err != nil {
		t.Fatalf("+send with display-name --from failed: %v", err)
	}

	eml := decodeCapturedRawEML(t, createStub.CapturedBody)
	from := parseCapturedFromHeader(t, eml)
	if from.Name != "Me" || from.Address != "me@example.com" {
		t.Fatalf("From = %+v, want Name=%q Address=%q\nEML:\n%s", from, "Me", "me@example.com", eml)
	}
}

func TestMailSend_FromExplicitDisplayNameWithMailboxReceiptAndCalendar(t *testing.T) {
	f, stdout, _, reg := mailShortcutTestFactoryWithSendScope(t)
	createStub := registerDraftCaptureForMailbox(reg, "me@example.com")

	if err := runMountedMailShortcut(t, MailSend, []string{
		"+send",
		"--mailbox", "me@example.com",
		"--from", "Me <me@example.com>",
		"--to", "bob@example.com",
		"--subject", "explicit from + mailbox",
		"--body", "<p>body</p>",
		"--request-receipt",
		"--event-summary", "Sync",
		"--event-start", "2026-05-10T10:00+08:00",
		"--event-end", "2026-05-10T11:00+08:00",
		"--no-signature",
	}, f, stdout); err != nil {
		t.Fatalf("+send failed: %v", err)
	}

	eml := decodeCapturedRawEML(t, createStub.CapturedBody)
	from := parseCapturedFromHeader(t, eml)
	if from.Name != "Me" || from.Address != "me@example.com" {
		t.Fatalf("From = %+v, want Name=%q Address=%q\nEML:\n%s", from, "Me", "me@example.com", eml)
	}
	if !strings.Contains(eml, "Disposition-Notification-To: <me@example.com>") {
		t.Errorf("expected bare address in Disposition-Notification-To header; got EML:\n%s", eml)
	}
	if !strings.Contains(eml, "MAILTO:me@example.com") {
		t.Errorf("expected bare organizer email in ICS; got EML:\n%s", eml)
	}
}

func TestMailSend_SendAsErrorDegradesGracefullyToBareAddress(t *testing.T) {
	f, stdout, _, reg := mailShortcutTestFactoryWithSendScope(t)
	stubMailboxProfile(reg, "me@example.com")
	reg.Register(&httpmock.Stub{
		Method: "GET",
		URL:    "/user_mailboxes/me/settings/send_as",
		Status: 500,
		Body:   map[string]interface{}{"code": 500, "msg": "internal error"},
	})
	createStub := registerDraftCaptureForMailbox(reg, "me")

	if err := runMountedMailShortcut(t, MailSend, []string{
		"+send",
		"--to", "bob@example.com",
		"--subject", "fallback test",
		"--body", "body",
		"--no-signature",
	}, f, stdout); err != nil {
		t.Fatalf("+send should degrade gracefully when send_as fails, got: %v", err)
	}

	eml := decodeCapturedRawEML(t, createStub.CapturedBody)
	from := parseCapturedFromHeader(t, eml)
	if from.Name != "" || from.Address != "me@example.com" {
		t.Fatalf("From = %+v, want bare me@example.com\nEML:\n%s", from, eml)
	}
}

func TestMailSend_SendAsCalledOnceWithTenantSignature(t *testing.T) {
	f, stdout, _, reg := mailShortcutTestFactoryWithSendScope(t)
	const mbx = "sig-dedup@example.com"
	sendAsStub := stubSendAsAddresses(reg, mbx, []map[string]interface{}{
		{"email_address": mbx, "email_type": "USER_PRIMARY", "name": "Alice Smith"},
	})
	sendAsStub.Reusable = true
	stubSigListResponse(reg, mbx, []map[string]interface{}{
		{
			"id":                 "sig_tenant_1",
			"name":               "Corp",
			"signature_type":     "TENANT",
			"template_json_keys": []string{"B-NAME"},
			"content":            `<p>-- <span data-variable-meta-props='{"id":"B-NAME","type":"text"}'>placeholder</span></p>`,
		},
	}, []map[string]interface{}{
		{"email_address": mbx, "send_mail_signature_id": "sig_tenant_1"},
	})
	createStub := registerDraftCaptureForMailbox(reg, mbx)

	if err := runMountedMailShortcut(t, MailSend, []string{
		"+send",
		"--mailbox", mbx,
		"--to", "bob@example.com",
		"--subject", "sig dedup",
		"--body", "<p>hello</p>",
	}, f, stdout); err != nil {
		t.Fatalf("+send with signature failed: %v", err)
	}

	if got := len(sendAsStub.CapturedBodies); got != 1 {
		t.Errorf("settings/send_as called %d times, want 1", got)
	}
	eml := decodeCapturedRawEML(t, createStub.CapturedBody)
	from := parseCapturedFromHeader(t, eml)
	if from.Name != "Alice Smith" || from.Address != mbx {
		t.Fatalf("From = %+v, want Name=%q Address=%q", from, "Alice Smith", mbx)
	}
	msg, err := netmail.ReadMessage(strings.NewReader(eml))
	if err != nil {
		t.Fatalf("net/mail.ReadMessage() error = %v", err)
	}
	bodyBytes, err := io.ReadAll(msg.Body)
	if err != nil {
		t.Fatalf("io.ReadAll(msg.Body) error = %v", err)
	}
	body := string(bodyBytes)
	if !strings.Contains(body, "Alice Smith") {
		t.Errorf("expected interpolated sender name in signature MIME body, got:\n%s", body)
	}
	if strings.Contains(body, "placeholder") {
		t.Errorf("expected template placeholder to be replaced in signature MIME body, got:\n%s", body)
	}
}

func TestMailDraftCreate_FromDisplayNameFromSendAsAndExplicitFlag(t *testing.T) {
	t.Run("default send_as display name", func(t *testing.T) {
		f, stdout, _, reg := mailShortcutTestFactory(t)
		stubMailboxProfile(reg, "me@example.com")
		stubSendAsAddresses(reg, "me", []map[string]interface{}{
			{"email_address": "me@example.com", "email_type": "USER_PRIMARY", "name": "Me Example"},
		})
		createStub := registerDraftCaptureForMailbox(reg, "me")

		if err := runMountedMailShortcut(t, MailDraftCreate, []string{
			"+draft-create",
			"--to", "bob@example.com",
			"--subject", "draft subject",
			"--body", "draft body",
			"--no-signature",
		}, f, stdout); err != nil {
			t.Fatalf("+draft-create failed: %v", err)
		}

		eml := decodeCapturedRawEML(t, createStub.CapturedBody)
		from := parseCapturedFromHeader(t, eml)
		if from.Name != "Me Example" || from.Address != "me@example.com" {
			t.Fatalf("From = %+v, want Name=%q Address=%q", from, "Me Example", "me@example.com")
		}
	})

	t.Run("explicit display name in --from", func(t *testing.T) {
		f, stdout, _, reg := mailShortcutTestFactory(t)
		createStub := registerDraftCaptureForMailbox(reg, "me@example.com")

		if err := runMountedMailShortcut(t, MailDraftCreate, []string{
			"+draft-create",
			"--from", `"Me, Example" <me@example.com>`,
			"--subject", "draft subject",
			"--body", "draft body",
			"--no-signature",
		}, f, stdout); err != nil {
			t.Fatalf("+draft-create with display-name --from failed: %v", err)
		}

		eml := decodeCapturedRawEML(t, createStub.CapturedBody)
		from := parseCapturedFromHeader(t, eml)
		if from.Name != "Me, Example" || from.Address != "me@example.com" {
			t.Fatalf("From = %+v, want Name=%q Address=%q", from, "Me, Example", "me@example.com")
		}
	})
}

func TestMailReply_FromDisplayName(t *testing.T) {
	f, stdout, _, reg := mailShortcutTestFactory(t)
	stubGetMessageWithFormat(reg, "msg_reply_1")
	stubMailboxProfile(reg, "me@example.com")
	stubSendAsAddresses(reg, "me", []map[string]interface{}{
		{"email_address": "me@example.com", "email_type": "USER_PRIMARY", "name": "Me Example"},
	})
	createStub := registerDraftCaptureForMailbox(reg, "me")

	if err := runMountedMailShortcut(t, MailReply, []string{
		"+reply",
		"--message-id", "msg_reply_1",
		"--body", "sounds good",
		"--no-signature",
	}, f, stdout); err != nil {
		t.Fatalf("+reply failed: %v", err)
	}

	eml := decodeCapturedRawEML(t, createStub.CapturedBody)
	from := parseCapturedFromHeader(t, eml)
	if from.Name != "Me Example" || from.Address != "me@example.com" {
		t.Fatalf("From = %+v, want Name=%q Address=%q", from, "Me Example", "me@example.com")
	}
}

func TestMailReplyAll_FromDisplayNameAndAliasSelfExclusion(t *testing.T) {
	f, stdout, _, reg := mailShortcutTestFactory(t)
	reg.Register(&httpmock.Stub{
		Method: "GET",
		URL:    "/user_mailboxes/me/messages/msg_ra_1",
		Body: map[string]interface{}{
			"code": 0,
			"data": map[string]interface{}{
				"message": map[string]interface{}{
					"message_id":      "msg_ra_1",
					"thread_id":       "thread_ra",
					"smtp_message_id": "<orig@smtp.example.com>",
					"subject":         "team sync",
					"head_from": map[string]interface{}{
						"mail_address": "bob@example.com",
						"name":         "Bob",
					},
					"to": []interface{}{
						map[string]interface{}{"mail_address": "alias@example.com", "name": "Alias"},
						map[string]interface{}{"mail_address": "carol@example.com", "name": "Carol"},
					},
					"internal_date":   "1700000000000",
					"body_plain_text": base64.RawURLEncoding.EncodeToString([]byte("original")),
				},
			},
		},
	})
	stubMailboxProfile(reg, "me@example.com")
	createStub := registerDraftCaptureForMailbox(reg, "me")

	if err := runMountedMailShortcut(t, MailReplyAll, []string{
		"+reply-all",
		"--message-id", "msg_ra_1",
		"--mailbox", "me",
		"--from", "Support Alias <alias@example.com>",
		"--body", "on it",
		"--no-signature",
	}, f, stdout); err != nil {
		t.Fatalf("+reply-all failed: %v", err)
	}

	eml := decodeCapturedRawEML(t, createStub.CapturedBody)
	from := parseCapturedFromHeader(t, eml)
	if from.Name != "Support Alias" || from.Address != "alias@example.com" {
		t.Fatalf("From = %+v, want Name=%q Address=%q", from, "Support Alias", "alias@example.com")
	}
	msg, err := netmail.ReadMessage(strings.NewReader(eml))
	if err != nil {
		t.Fatalf("ReadMessage error: %v", err)
	}
	if strings.Contains(strings.ToLower(msg.Header.Get("Cc")), "alias@example.com") {
		t.Errorf("expected alias@example.com to be excluded from Cc, got Cc: %q", msg.Header.Get("Cc"))
	}
	if !strings.Contains(strings.ToLower(msg.Header.Get("Cc")), "carol@example.com") {
		t.Errorf("expected carol@example.com in Cc, got Cc: %q", msg.Header.Get("Cc"))
	}
}

func TestMailForward_FromDisplayName(t *testing.T) {
	f, stdout, _, reg := mailShortcutTestFactory(t)
	stubGetMessageWithFormat(reg, "msg_fwd_1")
	stubMailboxProfile(reg, "me@example.com")
	stubSendAsAddresses(reg, "me", []map[string]interface{}{
		{"email_address": "me@example.com", "email_type": "USER_PRIMARY", "name": "Me Example"},
	})
	createStub := registerDraftCaptureForMailbox(reg, "me")

	if err := runMountedMailShortcut(t, MailForward, []string{
		"+forward",
		"--message-id", "msg_fwd_1",
		"--to", "dave@example.com",
		"--body", "FYI",
		"--no-signature",
	}, f, stdout); err != nil {
		t.Fatalf("+forward failed: %v", err)
	}

	eml := decodeCapturedRawEML(t, createStub.CapturedBody)
	from := parseCapturedFromHeader(t, eml)
	if from.Name != "Me Example" || from.Address != "me@example.com" {
		t.Fatalf("From = %+v, want Name=%q Address=%q", from, "Me Example", "me@example.com")
	}
}

func TestMailSendReceipt_FromDisplayName(t *testing.T) {
	f, stdout, _, reg := mailShortcutTestFactoryWithSendScope(t)
	reg.Register(&httpmock.Stub{
		Method: "GET",
		URL:    "/user_mailboxes/me/messages/msg_rcpt_1",
		Body: map[string]interface{}{
			"code": 0,
			"data": map[string]interface{}{
				"message": map[string]interface{}{
					"message_id":      "msg_rcpt_1",
					"smtp_message_id": "<orig@smtp.example.com>",
					"subject":         "Contract",
					"label_ids":       []interface{}{"READ_RECEIPT_REQUEST"},
					"head_from": map[string]interface{}{
						"mail_address": "alice@example.com",
						"name":         "Alice",
					},
					"internal_date": "1700000000000",
				},
			},
		},
	})
	stubMailboxProfile(reg, "me@example.com")
	stubSendAsAddresses(reg, "me", []map[string]interface{}{
		{"email_address": "me@example.com", "email_type": "USER_PRIMARY", "name": "Me Example"},
	})
	createStub := registerDraftCaptureStubs(reg)

	if err := runMountedMailShortcut(t, MailSendReceipt, []string{
		"+send-receipt",
		"--message-id", "msg_rcpt_1",
		"--yes",
	}, f, stdout); err != nil {
		t.Fatalf("+send-receipt failed: %v", err)
	}

	eml := decodeCapturedRawEML(t, createStub.CapturedBody)
	from := parseCapturedFromHeader(t, eml)
	if from.Name != "Me Example" || from.Address != "me@example.com" {
		t.Fatalf("From = %+v, want Name=%q Address=%q", from, "Me Example", "me@example.com")
	}
}
