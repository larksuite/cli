// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package im

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/larksuite/cli/shortcuts/common"
	"github.com/spf13/cobra"
)

func TestImMessagesSearchSupportsUserAndBotIdentity(t *testing.T) {
	if !stringSliceContains(ImMessagesSearch.AuthTypes, "user") {
		t.Fatalf("ImMessagesSearch.AuthTypes = %v, want user support", ImMessagesSearch.AuthTypes)
	}
	if !stringSliceContains(ImMessagesSearch.AuthTypes, "bot") {
		t.Fatalf("ImMessagesSearch.AuthTypes = %v, want bot support for tenant access token", ImMessagesSearch.AuthTypes)
	}
}

func newMessagesSearchRuntime(t *testing.T, stringFlags map[string]string, boolFlags map[string]bool, rt http.RoundTripper) *common.RuntimeContext {
	t.Helper()

	runtime := newBotShortcutRuntime(t, rt)
	cmd := &cobra.Command{Use: "test"}

	stringFlagNames := []string{"query", "page-token", "at-chatter-ids"}
	for _, name := range stringFlagNames {
		cmd.Flags().String(name, "", "")
	}
	cmd.Flags().Int("page-size", 20, "")
	cmd.Flags().Int("page-limit", 20, "")
	boolFlagNames := []string{"page-all", "no-reactions"}
	for _, name := range boolFlagNames {
		cmd.Flags().Bool(name, false, "")
	}
	if err := cmd.ParseFlags(nil); err != nil {
		t.Fatalf("ParseFlags() error = %v", err)
	}
	for name, value := range stringFlags {
		if err := cmd.Flags().Set(name, value); err != nil {
			t.Fatalf("Flags().Set(%q) error = %v", name, err)
		}
	}
	for name, value := range boolFlags {
		if err := cmd.Flags().Set(name, map[bool]string{true: "true", false: "false"}[value]); err != nil {
			t.Fatalf("Flags().Set(%q) error = %v", name, err)
		}
	}
	runtime.Cmd = cmd
	runtime.Format = "pretty"
	return runtime
}

func TestImMessagesSearchExecuteAutoPaginationBatches(t *testing.T) {
	var (
		searchPageTokens []string
		mgetBatchSizes   []int
		mgetIDs          []string
		chatBatchSizes   []int
	)

	runtime := newMessagesSearchRuntime(t, map[string]string{
		"query":      "incident",
		"page-limit": "2",
	}, map[string]bool{
		"page-all": true,
	}, shortcutRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case strings.Contains(req.URL.Path, "/open-apis/im/v1/messages/search"):
			pageToken := req.URL.Query().Get("page_token")
			searchPageTokens = append(searchPageTokens, pageToken)
			switch pageToken {
			case "":
				return shortcutJSONResponse(200, map[string]interface{}{
					"code": 0,
					"data": map[string]interface{}{
						"items":      buildSearchResultItems(1, 50),
						"has_more":   true,
						"page_token": "tok_p2",
					},
				}), nil
			case "tok_p2":
				// Page two repeats the last ID of the first mget batch.
				return shortcutJSONResponse(200, map[string]interface{}{
					"code": 0,
					"data": map[string]interface{}{
						"items":      buildSearchResultItems(50, 55),
						"has_more":   true,
						"page_token": "tok_p3",
					},
				}), nil
			default:
				return nil, fmt.Errorf("unexpected search page_token: %q", pageToken)
			}
		case strings.Contains(req.URL.Path, "/open-apis/im/v1/messages/mget"):
			ids := req.URL.Query()["message_ids"]
			mgetBatchSizes = append(mgetBatchSizes, len(ids))
			mgetIDs = append(mgetIDs, ids...)
			return shortcutJSONResponse(200, map[string]interface{}{
				"code": 0,
				"data": map[string]interface{}{
					"items": buildMessageDetails(ids),
				},
			}), nil
		case strings.Contains(req.URL.Path, "/open-apis/im/v1/chats/batch_query"):
			var body struct {
				ChatIDs []string `json:"chat_ids"`
			}
			rawBody, err := io.ReadAll(req.Body)
			if err != nil {
				t.Fatalf("ReadAll() error = %v", err)
			}
			if err := json.Unmarshal(rawBody, &body); err != nil {
				t.Fatalf("json.Unmarshal() error = %v", err)
			}
			chatBatchSizes = append(chatBatchSizes, len(body.ChatIDs))
			return shortcutJSONResponse(200, map[string]interface{}{
				"code": 0,
				"data": map[string]interface{}{
					"items": buildChatContexts(body.ChatIDs),
				},
			}), nil
		default:
			return nil, fmt.Errorf("unexpected request: %s", req.URL.String())
		}
	}))

	if err := ImMessagesSearch.Execute(context.Background(), runtime); err != nil {
		t.Fatalf("ImMessagesSearch.Execute() error = %v", err)
	}

	if !reflect.DeepEqual(searchPageTokens, []string{"", "tok_p2"}) {
		t.Fatalf("search page tokens = %#v, want %#v", searchPageTokens, []string{"", "tok_p2"})
	}
	if !reflect.DeepEqual(mgetBatchSizes, []int{50, 5}) {
		t.Fatalf("mget batch sizes = %#v, want %#v", mgetBatchSizes, []int{50, 5})
	}
	for i, id := range mgetIDs {
		if want := fmt.Sprintf("om_%03d", i+1); id != want {
			t.Fatalf("mget ID at index %d = %q, want %q", i, id, want)
		}
	}
	if !reflect.DeepEqual(chatBatchSizes, []int{50, 5}) {
		t.Fatalf("chat batch sizes = %#v, want %#v", chatBatchSizes, []int{50, 5})
	}

	outBuf, _ := runtime.Factory.IOStreams.Out.(*bytes.Buffer)
	if outBuf == nil {
		t.Fatal("stdout buffer missing")
	}
	output := outBuf.String()
	if !strings.Contains(output, "55 search result(s)") {
		t.Fatalf("stdout = %q, want search results summary", output)
	}
	if !strings.Contains(output, `Pagination: incomplete (2 page(s), 55 item(s)); resume token: "tok_p3"`) {
		t.Fatalf("missing pagination summary in %q", output)
	}
}

func TestImMessagesSearchExecuteExplicitPageLimitWithoutPageAll(t *testing.T) {
	var searchCalls int

	runtime := newMessagesSearchRuntime(t, map[string]string{
		"query":      "incident",
		"page-limit": "2",
	}, map[string]bool{"no-reactions": true}, shortcutRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case strings.Contains(req.URL.Path, "/open-apis/im/v1/messages/search"):
			searchCalls++
			pageToken := req.URL.Query().Get("page_token")
			if searchCalls == 1 {
				if pageToken != "" {
					return nil, fmt.Errorf("unexpected first page token: %q", pageToken)
				}
				return shortcutJSONResponse(200, map[string]interface{}{
					"code": 0,
					"data": map[string]interface{}{
						"items":      buildSearchResultItems(1, 1),
						"has_more":   true,
						"page_token": "tok_p2",
					},
				}), nil
			}
			if pageToken != "tok_p2" {
				return nil, fmt.Errorf("unexpected second page token: %q", pageToken)
			}
			return shortcutJSONResponse(200, map[string]interface{}{
				"code": 0,
				"data": map[string]interface{}{
					"items":      buildSearchResultItems(2, 2),
					"has_more":   false,
					"page_token": "",
				},
			}), nil
		case strings.Contains(req.URL.Path, "/open-apis/im/v1/messages/mget"):
			ids := req.URL.Query()["message_ids"]
			return shortcutJSONResponse(200, map[string]interface{}{
				"code": 0,
				"data": map[string]interface{}{
					"items": buildMessageDetails(ids),
				},
			}), nil
		case strings.Contains(req.URL.Path, "/open-apis/im/v1/chats/batch_query"):
			var body struct {
				ChatIDs []string `json:"chat_ids"`
			}
			rawBody, err := io.ReadAll(req.Body)
			if err != nil {
				t.Fatalf("ReadAll() error = %v", err)
			}
			if err := json.Unmarshal(rawBody, &body); err != nil {
				t.Fatalf("json.Unmarshal() error = %v", err)
			}
			return shortcutJSONResponse(200, map[string]interface{}{
				"code": 0,
				"data": map[string]interface{}{
					"items": buildChatContexts(body.ChatIDs),
				},
			}), nil
		default:
			return nil, fmt.Errorf("unexpected request: %s", req.URL.String())
		}
	}))

	runtime.Format = "json"
	if err := ImMessagesSearch.Execute(context.Background(), runtime); err != nil {
		t.Fatalf("ImMessagesSearch.Execute() error = %v", err)
	}
	assertListPaginationMeta(t, runtime, true, 2, 2, "")
	if stderr := runtime.IO().ErrOut.(*bytes.Buffer).String(); stderr != "" {
		t.Fatalf("completed search wrote to stderr: %q", stderr)
	}
	if searchCalls != 2 {
		t.Fatalf("searchCalls = %d, want 2", searchCalls)
	}
}

func TestMessagesSearchPaginationOutput(t *testing.T) {
	for _, format := range []string{"json", "jq", "pretty", "table", "csv", "ndjson"} {
		t.Run(format, func(t *testing.T) {
			runtime := newMessagesSearchRuntime(t, map[string]string{
				"query": "incident", "page-token": "start", "page-limit": "1",
			}, nil, shortcutRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodPost || req.URL.Query().Get("page_token") != "start" {
					t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
				}
				return shortcutJSONResponse(200, map[string]interface{}{
					"code": 0, "data": map[string]interface{}{
						"items": []interface{}{}, "has_more": true, "next_page_token": "resume",
					},
				}), nil
			}))
			runtime.Format = format
			if format == "jq" {
				runtime.Format = "json"
				runtime.JqExpr = ".data.messages"
			}
			if err := ImMessagesSearch.Execute(context.Background(), runtime); err != nil {
				t.Fatal(err)
			}
			stdout := runtime.IO().Out.(*bytes.Buffer).String()
			stderr := runtime.IO().ErrOut.(*bytes.Buffer).String()
			if format != "csv" && format != "ndjson" {
				const prefix = "[pagination] reached page limit (1) while has_more=true; result is incomplete. Resume with --page-token"
				want := prefix + "."
				if format == "jq" {
					want = prefix + ` "resume".`
				}
				if strings.TrimSpace(stderr) != want {
					t.Fatalf("stderr = %q, want %q", stderr, want)
				}
			}
			switch format {
			case "json":
				assertListPaginationMeta(t, runtime, false, 1, 0, "resume")
				data := listPageAllOutputData(t, runtime)
				if data["has_more"] != true || data["page_token"] != "resume" {
					t.Fatalf("unexpected search data: %v", data)
				}
			case "jq":
				if strings.TrimSpace(stdout) != "[]" {
					t.Fatalf("unexpected filtered output: %q", stdout)
				}
			case "pretty", "table":
				if !strings.Contains(stdout, `Pagination: incomplete (1 page(s), 0 item(s)); resume token: "resume"`) {
					t.Fatalf("missing pagination summary in %q", stdout)
				}
			default:
				if strings.Contains(stdout, "_diagnostic") || strings.Contains(stdout, "next_token") {
					t.Fatalf("pagination leaked into records: %q", stdout)
				}
				var diagnostic map[string]any
				if json.Unmarshal([]byte(stderr), &diagnostic) != nil || diagnostic["_diagnostic"] != "pagination" ||
					diagnostic["complete"] != false || diagnostic["next_token"] != "resume" {
					t.Fatalf("unexpected pagination diagnostic: %q", stderr)
				}
			}
		})
	}
}

func buildSearchResultItems(start, end int) []interface{} {
	items := make([]interface{}, 0, end-start+1)
	for i := start; i <= end; i++ {
		items = append(items, map[string]interface{}{
			"meta_data": map[string]interface{}{
				"message_id": fmt.Sprintf("om_%03d", i),
			},
		})
	}
	return items
}

func buildMessageDetails(ids []string) []interface{} {
	items := make([]interface{}, 0, len(ids))
	for _, id := range ids {
		suffix := strings.TrimPrefix(id, "om_")
		items = append(items, map[string]interface{}{
			"message_id":  id,
			"msg_type":    "text",
			"create_time": "1710000000",
			"chat_id":     "oc_" + suffix,
			"sender": map[string]interface{}{
				"id":          "cli_bot",
				"name":        "Bot",
				"sender_type": "bot",
			},
			"body": map[string]interface{}{
				"content": fmt.Sprintf(`{"text":"message %s"}`, suffix),
			},
		})
	}
	return items
}

func buildChatContexts(chatIDs []string) []interface{} {
	items := make([]interface{}, 0, len(chatIDs))
	for _, chatID := range chatIDs {
		items = append(items, map[string]interface{}{
			"chat_id":   chatID,
			"chat_mode": "group",
			"name":      "Chat " + strings.TrimPrefix(chatID, "oc_"),
		})
	}
	return items
}

func stringSliceContains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
