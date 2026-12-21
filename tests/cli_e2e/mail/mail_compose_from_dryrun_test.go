// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package mail

import (
	"context"
	"strconv"
	"testing"
	"time"

	clie2e "github.com/larksuite/cli/tests/cli_e2e"
	"github.com/stretchr/testify/require"
)

func setMailComposeFromDryRunEnv(t *testing.T) {
	t.Helper()
	t.Setenv("LARKSUITE_CLI_CONFIG_DIR", t.TempDir())
	t.Setenv("LARKSUITE_CLI_APP_ID", "mail_compose_from_dryrun_test")
	t.Setenv("LARKSUITE_CLI_APP_SECRET", "mail_compose_from_dryrun_secret")
	t.Setenv("LARKSUITE_CLI_BRAND", "feishu")
}

func TestMail_ComposeDryRunExtractsBareEmailFromDisplayNameFrom(t *testing.T) {
	setMailComposeFromDryRunEnv(t)

	cases := []struct {
		name      string
		args      []string
		wantCount int64
		wantURLs  []string
	}{
		{
			name: "+send with display-name --from uses bare email as mailbox",
			args: []string{
				"mail", "+send",
				"--from", "Me Example <me@example.com>",
				"--to", "bob@example.com",
				"--subject", "Hello",
				"--body", "World",
				"--dry-run",
			},
			wantCount: 1,
			wantURLs: []string{
				"/open-apis/mail/v1/user_mailboxes/me@example.com/drafts",
			},
		},
		{
			name: "+send default resolves profile and send_as before drafts",
			args: []string{
				"mail", "+send",
				"--to", "bob@example.com",
				"--subject", "Hello",
				"--body", "World",
				"--dry-run",
			},
			wantCount: 3,
			wantURLs: []string{
				"/open-apis/mail/v1/user_mailboxes/me/profile",
				"/open-apis/mail/v1/user_mailboxes/me/settings/send_as",
				"/open-apis/mail/v1/user_mailboxes/me/drafts",
			},
		},
		{
			name: "+draft-create with display-name --from uses bare email as mailbox",
			args: []string{
				"mail", "+draft-create",
				"--from", `"Me, Example" <me@example.com>`,
				"--subject", "Draft",
				"--body", "Body",
				"--dry-run",
			},
			wantCount: 1,
			wantURLs: []string{
				"/open-apis/mail/v1/user_mailboxes/me@example.com/drafts",
			},
		},
		{
			name: "+reply with display-name --from uses bare email in message and draft paths",
			args: []string{
				"mail", "+reply",
				"--message-id", "msg_123",
				"--from", "Me <me@example.com>",
				"--body", "Reply",
				"--dry-run",
			},
			wantCount: 2,
			wantURLs: []string{
				"/open-apis/mail/v1/user_mailboxes/me@example.com/messages/msg_123",
				"/open-apis/mail/v1/user_mailboxes/me@example.com/drafts",
			},
		},
		{
			name: "+reply-all with bare alias --from and --mailbox resolves send_as on mailbox",
			args: []string{
				"mail", "+reply-all",
				"--message-id", "msg_123",
				"--mailbox", "me",
				"--from", "alias@example.com",
				"--body", "Reply all",
				"--dry-run",
			},
			wantCount: 3,
			wantURLs: []string{
				"/open-apis/mail/v1/user_mailboxes/me/messages/msg_123",
				"/open-apis/mail/v1/user_mailboxes/me/settings/send_as",
				"/open-apis/mail/v1/user_mailboxes/me/drafts",
			},
		},
		{
			name: "+forward with display-name --from uses bare email as mailbox",
			args: []string{
				"mail", "+forward",
				"--message-id", "msg_123",
				"--from", "Me <me@example.com>",
				"--to", "dave@example.com",
				"--dry-run",
			},
			wantCount: 2,
			wantURLs: []string{
				"/open-apis/mail/v1/user_mailboxes/me@example.com/messages/msg_123",
				"/open-apis/mail/v1/user_mailboxes/me@example.com/drafts",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			t.Cleanup(cancel)

			result, err := clie2e.RunCmd(ctx, clie2e.Request{
				Args:      tc.args,
				DefaultAs: "user",
			})
			require.NoError(t, err)
			result.AssertExitCode(t, 0)

			require.Equal(t, tc.wantCount, clie2e.DryRunGet(result.Stdout, "api.#").Int(), "stdout:\n%s", result.Stdout)
			for i, wantURL := range tc.wantURLs {
				idx := strconv.Itoa(i)
				require.Equal(t, wantURL, clie2e.DryRunGet(result.Stdout, "api."+idx+".url").String(), "stdout:\n%s", result.Stdout)
			}
		})
	}
}

func TestMail_ComposeDryRunRejectsMalformedFrom(t *testing.T) {
	setMailComposeFromDryRunEnv(t)

	for _, tc := range []struct {
		name string
		from string
	}{
		{name: "empty angle brackets", from: "Me <>"},
		{name: "multiple addresses", from: "Alice <alice@example.com>, Bob <bob@example.com>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			t.Cleanup(cancel)

			result, err := clie2e.RunCmd(ctx, clie2e.Request{
				Args: []string{
					"mail", "+send",
					"--from", tc.from,
					"--to", "bob@example.com",
					"--subject", "Hello",
					"--body", "World",
					"--dry-run",
				},
				DefaultAs: "user",
			})
			require.NoError(t, err)
			result.AssertExitCode(t, 2)
			require.Contains(t, result.Stderr, "--from")
		})
	}
}
