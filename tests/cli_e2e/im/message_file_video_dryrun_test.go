// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package im

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	clie2e "github.com/larksuite/cli/tests/cli_e2e"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// TestIM_MessagesFileVideoDryRun pins the outgoing message for videos sent with
// --file. Dry-run does not upload, so the multipart file_type is covered by the
// mock-transport test in shortcuts/im.
func TestIM_MessagesFileVideoDryRun(t *testing.T) {
	t.Setenv("LARKSUITE_CLI_CONFIG_DIR", t.TempDir())
	t.Setenv("LARKSUITE_CLI_APP_ID", "im_file_video_dryrun_test")
	t.Setenv("LARKSUITE_CLI_APP_SECRET", "im_file_video_dryrun_secret")
	t.Setenv("LARKSUITE_CLI_BRAND", "feishu")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)

	commands := []struct {
		name string
		args []string
		url  string
	}{
		{"send", []string{"im", "+messages-send", "--chat-id", "oc_test"}, "/open-apis/im/v1/messages"},
		{"reply", []string{"im", "+messages-reply", "--message-id", "om_test"}, "/open-apis/im/v1/messages/om_test/reply"},
	}
	for _, command := range commands {
		for _, file := range []string{"clip.mov", "clip.mp4"} {
			t.Run(command.name+"/"+file, func(t *testing.T) {
				workDir := t.TempDir()
				require.NoError(t, os.WriteFile(filepath.Join(workDir, file), []byte("video"), 0o600))

				args := append(append([]string{}, command.args...), "--file", "./"+file, "--dry-run")
				result, err := clie2e.RunCmd(ctx, clie2e.Request{Args: args, WorkDir: workDir, DefaultAs: "bot"})
				require.NoError(t, err)
				result.AssertExitCode(t, 0)

				request := gjson.Get(result.Stdout, "data.api.0")
				require.Equal(t, http.MethodPost, request.Get("method").String(), result.Stdout)
				require.Equal(t, command.url, request.Get("url").String(), result.Stdout)
				require.Equal(t, "file", request.Get("body.msg_type").String(), result.Stdout)
				require.JSONEq(t, `{"file_key":"file_dryrun_upload"}`, request.Get("body.content").String())
			})
		}
	}
}
