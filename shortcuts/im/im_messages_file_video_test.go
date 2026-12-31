// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package im

import (
	"bytes"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path"
	"reflect"
	"testing"

	"github.com/larksuite/cli/internal/cmdutil"
	"github.com/larksuite/cli/internal/core"
	"github.com/larksuite/cli/internal/httpmock"
	"github.com/larksuite/cli/shortcuts/common"
	"github.com/spf13/cobra"
)

// mockDownloadTransport implements transport.RoundTripperDecorator so the
// hardened download client can rebuild its transport graph while every request
// is still answered by the mock registry instead of the network.
type mockDownloadTransport struct{ *httpmock.Registry }

func (mockDownloadTransport) BaseRoundTripper() http.RoundTripper { return &http.Transport{} }

func (t mockDownloadTransport) WithBaseRoundTripper(http.RoundTripper) http.RoundTripper { return t }

func parseUploadForm(t *testing.T, stub *httpmock.Stub) (fields map[string]string, file []byte) {
	t.Helper()
	_, params, err := mime.ParseMediaType(stub.CapturedHeaders.Get("Content-Type"))
	if err != nil {
		t.Fatalf("ParseMediaType() error = %v", err)
	}
	fields = map[string]string{}
	reader := multipart.NewReader(bytes.NewReader(stub.CapturedBody), params["boundary"])
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			return fields, file
		}
		if err != nil {
			t.Fatalf("NextPart() error = %v", err)
		}
		data, err := io.ReadAll(part)
		if err != nil {
			t.Fatalf("ReadAll(part) error = %v", err)
		}
		if part.FormName() == "file" {
			file = data
			continue
		}
		fields[part.FormName()] = string(data)
	}
}

// TestMessagesMediaUploadMatchesMessageType runs the real send and reply
// commands over a mock transport and checks the upload file_type together with
// the final msg_type. The server rejects mismatched pairs (code 230055), such as
// an mp4 upload sent as a file message.
func TestMessagesMediaUploadMatchesMessageType(t *testing.T) {
	commands := []struct {
		name     string
		shortcut common.Shortcut
		target   []string
		sendURL  string
	}{
		{"send", ImMessagesSend, []string{"--chat-id", "oc_123"}, "/open-apis/im/v1/messages?receive_id_type=chat_id"},
		{"reply", ImMessagesReply, []string{"--message-id", "om_123"}, "/open-apis/im/v1/messages/om_123/reply"},
	}
	const fileContent = `{"file_key":"file_uploaded"}`
	const videoContent = `{"file_key":"file_uploaded","image_key":"img_cover"}`
	const urlPrefix = "https://1.1.1.1/"
	tests := []struct {
		name         string
		flag         string
		value        string
		cover        string
		wantFileType string
		wantDuration string
		wantMsgType  string
		wantContent  string
	}{
		{name: "file mov", flag: "--file", value: "clip.mov", wantFileType: "stream", wantMsgType: "file", wantContent: fileContent},
		{name: "file mp4", flag: "--file", value: "clip.mp4", wantFileType: "stream", wantMsgType: "file", wantContent: fileContent},
		{name: "file uppercase MOV", flag: "--file", value: "clip.MOV", wantFileType: "stream", wantMsgType: "file", wantContent: fileContent},
		{name: "file mov URL", flag: "--file", value: urlPrefix + "clip.mov", wantFileType: "stream", wantMsgType: "file", wantContent: fileContent},
		{name: "file mp4 URL", flag: "--file", value: urlPrefix + "clip.mp4", wantFileType: "stream", wantMsgType: "file", wantContent: fileContent},
		{name: "file pdf", flag: "--file", value: "report.pdf", wantFileType: "pdf", wantMsgType: "file", wantContent: fileContent},
		{name: "file docx", flag: "--file", value: "report.docx", wantFileType: "doc", wantMsgType: "file", wantContent: fileContent},
		{name: "file zip", flag: "--file", value: "archive.zip", wantFileType: "stream", wantMsgType: "file", wantContent: fileContent},
		{name: "video mp4 with cover key", flag: "--video", value: "clip.mp4", cover: "img_cover", wantFileType: "mp4", wantDuration: "5000", wantMsgType: "media", wantContent: videoContent},
		{name: "video mov with local cover", flag: "--video", value: "clip.mov", cover: "cover.png", wantFileType: "mp4", wantDuration: "5000", wantMsgType: "media", wantContent: videoContent},
		{name: "video mp4 URL", flag: "--video", value: urlPrefix + "clip.mp4", cover: "img_cover", wantFileType: "mp4", wantDuration: "5000", wantMsgType: "media", wantContent: videoContent},
		{name: "audio opus", flag: "--audio", value: "voice.opus", wantFileType: "opus", wantMsgType: "audio", wantContent: fileContent},
	}

	for _, command := range commands {
		for _, tt := range tests {
			t.Run(command.name+"/"+tt.name, func(t *testing.T) {
				t.Setenv("LARKSUITE_CLI_CONFIG_DIR", t.TempDir())
				cmdutil.TestChdir(t, t.TempDir())
				factory, _, _, reg := cmdutil.TestFactory(t, &core.CliConfig{AppID: "test-app", AppSecret: "test-secret", Brand: core.BrandFeishu})
				factory.HttpClient = func() (*http.Client, error) {
					return &http.Client{Transport: mockDownloadTransport{reg}}, nil
				}

				payload := wrapInMoov(buildMvhdBox(0, 1000, 5000))
				fileName := path.Base(tt.value)
				if isURL(tt.value) {
					reg.Register(&httpmock.Stub{Method: http.MethodGet, URL: tt.value, RawBody: payload})
				} else if err := os.WriteFile(fileName, payload, 0o600); err != nil {
					t.Fatalf("WriteFile() error = %v", err)
				}

				args := append([]string{command.shortcut.Command, "--as", "bot", tt.flag, tt.value}, command.target...)
				if tt.cover != "" {
					args = append(args, "--video-cover", tt.cover)
				}
				if tt.cover == "cover.png" {
					if err := os.WriteFile(tt.cover, []byte("png"), 0o600); err != nil {
						t.Fatalf("WriteFile() error = %v", err)
					}
					reg.Register(&httpmock.Stub{Method: http.MethodPost, URL: "/open-apis/im/v1/images", Body: map[string]interface{}{
						"code": 0, "data": map[string]interface{}{"image_key": "img_cover"},
					}})
				}

				upload := &httpmock.Stub{Method: http.MethodPost, URL: "/open-apis/im/v1/files", Body: map[string]interface{}{
					"code": 0, "data": map[string]interface{}{"file_key": "file_uploaded"},
				}}
				send := &httpmock.Stub{Method: http.MethodPost, URL: command.sendURL, Body: map[string]interface{}{
					"code": 0, "data": map[string]interface{}{"message_id": "om_sent", "chat_id": "oc_123"},
				}}
				reg.Register(upload)
				reg.Register(send)

				parent := &cobra.Command{Use: "im", SilenceErrors: true, SilenceUsage: true}
				command.shortcut.Mount(parent, factory)
				parent.SetArgs(args)
				if err := parent.Execute(); err != nil {
					t.Fatalf("Execute(%v) error = %v", args, err)
				}

				wantFields := map[string]string{"file_type": tt.wantFileType, "file_name": fileName}
				if tt.wantDuration != "" {
					wantFields["duration"] = tt.wantDuration
				}
				fields, file := parseUploadForm(t, upload)
				if !reflect.DeepEqual(fields, wantFields) {
					t.Errorf("upload fields = %v, want %v", fields, wantFields)
				}
				if !bytes.Equal(file, payload) {
					t.Errorf("uploaded file = %q, want %q", file, payload)
				}

				var message struct {
					MsgType string `json:"msg_type"`
					Content string `json:"content"`
				}
				if err := json.Unmarshal(send.CapturedBody, &message); err != nil {
					t.Fatalf("Unmarshal(message) error = %v", err)
				}
				if message.MsgType != tt.wantMsgType || message.Content != tt.wantContent {
					t.Errorf("message = %+v, want msg_type %q content %s", message, tt.wantMsgType, tt.wantContent)
				}
			})
		}
	}
}
