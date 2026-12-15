// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package im

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"

	"github.com/larksuite/cli/shortcuts/common"
)

type messageMentionCase struct {
	name string
	flag string
	raw  string
}

var messageMentionCases = []messageMentionCase{
	{
		name: "text",
		flag: "text",
		raw:  `<at user_id=ou_xxx>name</at> hello`,
	},
	{
		name: "markdown",
		flag: "markdown",
		raw:  `<at id=ou_xxx>name</at> hello`,
	},
	{
		name: "content",
		flag: "content",
		raw:  `{"text":"<at user_id=ou_xxx>name</at> hello"}`,
	},
}

type messageMentionTarget struct {
	name  string
	short common.Shortcut
	base  map[string]string
}

func messageMentionTargets() []messageMentionTarget {
	return []messageMentionTarget{
		{
			name:  "send",
			short: ImMessagesSend,
			base:  map[string]string{"chat-id": "oc_123", "msg-type": "text"},
		},
		{
			name:  "reply",
			short: ImMessagesReply,
			base:  map[string]string{"message-id": "om_123", "msg-type": "text"},
		},
		{
			name:  "edit",
			short: ImMessagesEdit,
			base:  map[string]string{"message-id": "om_123", "msg-type": "text"},
		},
	}
}

func flagsForMessageMention(base map[string]string, flag, raw string) map[string]string {
	flags := make(map[string]string, len(base)+1)
	for key, value := range base {
		flags[key] = value
	}
	flags[flag] = raw
	return flags
}

func contentFromDryRunObject(t *testing.T, shortcut common.Shortcut, flags map[string]string) string {
	t.Helper()

	raw := mustMarshalDryRun(t, shortcut.DryRun(context.Background(), newTestRuntimeContext(t, flags, nil)))
	var rendered struct {
		API []struct {
			Body map[string]any `json:"body"`
		} `json:"api"`
	}
	if err := json.Unmarshal([]byte(raw), &rendered); err != nil {
		t.Fatalf("unmarshal dry-run output %s: %v", raw, err)
	}
	if len(rendered.API) != 1 {
		t.Fatalf("dry-run calls = %d, want 1: %s", len(rendered.API), raw)
	}
	content, ok := rendered.API[0].Body["content"].(string)
	if !ok {
		t.Fatalf("dry-run content missing or not a string: %s", raw)
	}
	return content
}

func assertMentionContent(t *testing.T, tc messageMentionCase, content string) {
	t.Helper()

	var parsed map[string]any
	if err := json.Unmarshal([]byte(content), &parsed); err != nil {
		t.Fatalf("content is not valid JSON: %q: %v", content, err)
	}
	if tc.flag == "content" {
		if content != tc.raw {
			t.Fatalf("--content changed: got %q, want verbatim %q", content, tc.raw)
		}
		return
	}

	got, ok := textFromMessageContent(tc.flag, parsed)
	if !ok {
		t.Fatalf("could not find text in %q", content)
	}
	want := `<at user_id="ou_xxx">name</at> hello`
	if got != want {
		t.Fatalf("normalized text = %q, want %q", got, want)
	}
}

func textFromMessageContent(flag string, parsed map[string]any) (string, bool) {
	if flag == "text" {
		text, ok := parsed["text"].(string)
		return text, ok
	}

	zhCN, _ := parsed["zh_cn"].(map[string]any)
	paragraphs, _ := zhCN["content"].([]any)
	if len(paragraphs) == 0 {
		return "", false
	}
	nodes, _ := paragraphs[0].([]any)
	if len(nodes) == 0 {
		return "", false
	}
	node, _ := nodes[0].(map[string]any)
	text, ok := node["text"].(string)
	return text, ok
}

func TestImMessageMentionDryRun(t *testing.T) {
	for _, target := range messageMentionTargets() {
		for _, tc := range messageMentionCases {
			if target.name == "edit" && tc.flag == "content" {
				continue
			}
			t.Run(target.name+"/"+tc.name, func(t *testing.T) {
				content := contentFromDryRunObject(t, target.short, flagsForMessageMention(target.base, tc.flag, tc.raw))
				assertMentionContent(t, tc, content)
			})
		}
	}
}

func TestImMessageMentionExecute(t *testing.T) {
	for _, target := range messageMentionTargets() {
		for _, tc := range messageMentionCases {
			t.Run(target.name+"/"+tc.name, func(t *testing.T) {
				var gotContent string
				rt := newBotShortcutRuntime(t, shortcutRoundTripFunc(func(req *http.Request) (*http.Response, error) {
					body, err := io.ReadAll(req.Body)
					if err != nil {
						return nil, fmt.Errorf("read request body: %w", err)
					}
					var payload map[string]any
					if err := json.Unmarshal(body, &payload); err != nil {
						return nil, fmt.Errorf("decode request body %q: %w", body, err)
					}
					gotContent, _ = payload["content"].(string)
					return shortcutJSONResponse(http.StatusOK, map[string]any{
						"code": 0,
						"data": map[string]any{
							"message_id":  "om_reply",
							"chat_id":     "oc_123",
							"create_time": "1700000000",
							"update_time": "1700000000",
						},
					}), nil
				}))
				rt.Cmd = newTestRuntimeContext(t, flagsForMessageMention(target.base, tc.flag, tc.raw), nil).Cmd

				if err := target.short.Execute(context.Background(), rt); err != nil {
					t.Fatalf("Execute() error = %v", err)
				}
				if gotContent == "" {
					t.Fatal("Execute() did not send message content")
				}
				assertMentionContent(t, tc, gotContent)
			})
		}
	}
}
