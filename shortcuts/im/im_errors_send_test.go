// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package im

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/larksuite/cli/errs"
	"github.com/larksuite/cli/internal/cmdutil"
	"github.com/larksuite/cli/internal/core"
	"github.com/larksuite/cli/internal/recovery"
	"github.com/larksuite/cli/internal/surface"
	"github.com/larksuite/cli/shortcuts/common"
)

// attachShortcutCmd mounts every flag of s on a throwaway command, sets the
// given values and points rt at it so s.Execute can read them.
func attachShortcutCmd(t *testing.T, rt *common.RuntimeContext, s common.Shortcut, values map[string]string) {
	t.Helper()
	cmd := &cobra.Command{Use: "test"}
	for _, fl := range s.Flags {
		switch fl.Type {
		case "string_slice":
			cmd.Flags().StringSlice(fl.Name, nil, "")
		case "bool":
			cmd.Flags().Bool(fl.Name, false, "")
		default:
			cmd.Flags().String(fl.Name, fl.Default, "")
		}
	}
	if err := cmd.ParseFlags(nil); err != nil {
		t.Fatalf("ParseFlags() error = %v", err)
	}
	for name, val := range values {
		setFlag(t, cmd, name, val)
	}
	rt.Cmd = cmd
	rt.Format = "json"
}

type imSendStub struct {
	sendResp map[string]any // response to the send/reply POST
	chatResp map[string]any // response to GET /im/v1/chats/:id; nil = unexpected
	paths    []string
}

func (s *imSendStub) roundTrip(req *http.Request) (*http.Response, error) {
	s.paths = append(s.paths, req.Method+" "+req.URL.Path)
	switch {
	case req.Method == http.MethodPost && (req.URL.Path == "/open-apis/im/v1/messages" ||
		strings.HasSuffix(req.URL.Path, "/reply")):
		return shortcutJSONResponse(200, s.sendResp), nil
	case req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, "/open-apis/im/v1/chats/") && s.chatResp != nil:
		return shortcutJSONResponse(200, s.chatResp), nil
	}
	return nil, fmt.Errorf("unexpected request: %s %s", req.Method, req.URL.Path)
}

var (
	resp230027 = map[string]any{"code": 230027, "msg": "operation unauthorized"}
	resp230038 = map[string]any{"code": 230038, "msg": "cross tenant p2p chat operate forbid."}
)

func chatResp(external bool) map[string]any {
	return map[string]any{"code": 0, "data": map[string]any{"chat_id": "oc_xxx", "external": external}}
}

func runSend(t *testing.T, bot bool, stub *imSendStub, flags map[string]string) error {
	t.Helper()
	err, _ := runSendRT(t, bot, stub, flags)
	return err
}

func runSendRT(t *testing.T, bot bool, stub *imSendStub, flags map[string]string) (error, *common.RuntimeContext) {
	t.Helper()
	var rt *common.RuntimeContext
	if bot {
		rt = newBotShortcutRuntime(t, shortcutRoundTripFunc(stub.roundTrip))
	} else {
		rt = newUserShortcutRuntime(t, shortcutRoundTripFunc(stub.roundTrip))
	}
	attachShortcutCmd(t, rt, ImMessagesSend, flags)
	return ImMessagesSend.Execute(context.Background(), rt), rt
}

// present runs err through the root presenter the way the CLI does before
// writing the envelope, with the command's declared user scopes.
func present(t *testing.T, err error, identity core.Identity, plan *surface.Plan) *errs.Problem {
	t.Helper()
	f := &cmdutil.Factory{ResolvedIdentity: identity}
	out := f.PresentError(err, cmdutil.ErrorPresentationOptions{
		Projector: recovery.NewProjector(func() *surface.Plan { return plan }),
		Identity:  identity,
		DeclaredScopes: func() []string {
			return imMessageWriteUserScopes
		},
	})
	p, ok := errs.ProblemOf(out)
	if !ok {
		t.Fatalf("presented error = %T, want typed", out)
	}
	return p
}

func requirePermission230027(t *testing.T, err error) {
	t.Helper()
	var pe *errs.PermissionError
	if !errors.As(err, &pe) {
		t.Fatalf("err = %T (%v), want *errs.PermissionError", err, err)
	}
	if pe.Code != 230027 || pe.Subtype != errs.SubtypeUserUnauthorized || pe.Category != errs.CategoryAuthorization {
		t.Fatalf("classification = %s/%s/%d, want authorization/user_unauthorized/230027", pe.Category, pe.Subtype, pe.Code)
	}
}

func TestMessagesSend_CrossTenantP2P230038(t *testing.T) {
	stub := &imSendStub{sendResp: resp230038}
	err := runSend(t, false, stub, map[string]string{"user-id": "ou_xxx", "text": "hi"})

	var ae *errs.APIError
	if !errors.As(err, &ae) {
		t.Fatalf("err = %T (%v), want *errs.APIError", err, err)
	}
	if ae.Code != 230038 || ae.Subtype != errs.SubtypeCrossTenant || ae.Category != errs.CategoryAPI {
		t.Fatalf("classification = %s/%s/%d, want api/cross_tenant/230038", ae.Category, ae.Subtype, ae.Code)
	}
	if got := present(t, err, core.AsUser, nil).Hint; got != imCrossTenantP2PHint {
		t.Fatalf("hint = %q, want %q", got, imCrossTenantP2PHint)
	}
	if len(stub.paths) != 1 {
		t.Fatalf("requests = %v, want only the send", stub.paths)
	}
}

func TestMessagesSend_230027ExternalChat(t *testing.T) {
	for _, tc := range []struct {
		name         string
		bot          bool
		identity     core.Identity
		want         string
		wantRecovery bool
	}{
		{"user", false, core.AsUser, imExternalChatUserHint, false},
		{"bot", true, core.AsBot, imExternalChatBotHint, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &imSendStub{sendResp: resp230027, chatResp: chatResp(true)}
			err := runSend(t, tc.bot, stub, map[string]string{"chat-id": "oc_xxx", "text": "hi"})
			requirePermission230027(t, err)
			got := present(t, err, tc.identity, nil).Hint
			if tc.wantRecovery {
				// External is confirmed, but the bot recovery (permissions /
				// install / resource access) must stay available after the lead.
				if !strings.HasPrefix(got, tc.want+"; ") || !strings.Contains(got, "bot permissions") {
					t.Fatalf("hint = %q, want external bot note plus bot recovery", got)
				}
			} else if got != tc.want {
				t.Fatalf("hint = %q, want %q", got, tc.want)
			}
			if strings.Contains(got, "auth login") {
				t.Fatalf("external-chat hint must not suggest re-auth: %q", got)
			}
			if len(stub.paths) != 2 || stub.paths[1] != "GET /open-apis/im/v1/chats/oc_xxx" {
				t.Fatalf("requests = %v, want send then one chat lookup", stub.paths)
			}
		})
	}
}

func TestMessagesSend_230027NotKnownExternal(t *testing.T) {
	for _, tc := range []struct {
		name     string
		chatResp map[string]any
	}{
		{"internal chat", chatResp(false)},
		{"lookup denied", map[string]any{"code": 230027, "msg": "operation unauthorized"}},
		{"lookup without external field", map[string]any{"code": 0, "data": map[string]any{"chat_id": "oc_xxx"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &imSendStub{sendResp: resp230027, chatResp: tc.chatResp}
			err, rt := runSendRT(t, false, stub, map[string]string{"chat-id": "oc_xxx", "text": "hi"})
			requirePermission230027(t, err)
			if errOut := rt.Factory.IOStreams.ErrOut.(*bytes.Buffer).String(); errOut != "" {
				t.Fatalf("best-effort lookup must stay silent, stderr = %q", errOut)
			}

			got := present(t, err, core.AsUser, nil).Hint
			if !strings.HasPrefix(got, imMaybeExternalTargetHint+"; ") {
				t.Fatalf("hint must lead with the external-target cause, got %q", got)
			}
			if !strings.Contains(got, `auth login --scope "im:message.send_as_user im:message"`) {
				t.Fatalf("hint lost the declared-scope auth recovery: %q", got)
			}

			concealed := present(t, err, core.AsUser, surface.NewPlan(map[surface.CommandID]surface.CommandState{
				surface.CommandAuthLogin: surface.CommandConcealed,
			})).Hint
			if strings.Contains(concealed, "auth login") || !strings.HasPrefix(concealed, imMaybeExternalTargetHint) {
				t.Fatalf("concealed hint = %q, want external note without auth login", concealed)
			}
		})
	}
}

func TestMessagesSend_230027UserIDSkipsLookup(t *testing.T) {
	stub := &imSendStub{sendResp: resp230027}
	err := runSend(t, false, stub, map[string]string{"user-id": "ou_xxx", "text": "hi"})
	requirePermission230027(t, err)
	if got := present(t, err, core.AsUser, nil).Hint; !strings.HasPrefix(got, imMaybeExternalTargetHint) {
		t.Fatalf("hint = %q, want external-target note first", got)
	}
	if len(stub.paths) != 1 {
		t.Fatalf("requests = %v, want no lookup without a chat id", stub.paths)
	}
}

func TestMessagesSend_230027BotNotKnownExternal(t *testing.T) {
	stub := &imSendStub{sendResp: resp230027, chatResp: chatResp(false)}
	err := runSend(t, true, stub, map[string]string{"chat-id": "oc_xxx", "text": "hi"})
	requirePermission230027(t, err)
	got := present(t, err, core.AsBot, nil).Hint
	if !strings.HasPrefix(got, imMaybeExternalTargetBotHint+"; ") || !strings.Contains(got, "bot permissions") {
		t.Fatalf("hint = %q, want bot external note plus bot recovery", got)
	}
	if strings.Contains(got, "auth login") {
		t.Fatalf("bot hint must not suggest user auth login: %q", got)
	}
}

func TestMessagesSend_SuccessMakesNoLookup(t *testing.T) {
	stub := &imSendStub{sendResp: map[string]any{"code": 0, "data": map[string]any{"message_id": "om_xxx", "chat_id": "oc_xxx"}}}
	if err := runSend(t, false, stub, map[string]string{"chat-id": "oc_xxx", "text": "hi"}); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if len(stub.paths) != 1 {
		t.Fatalf("requests = %v, want only the send", stub.paths)
	}
}

func TestMessagesReply_ExternalTargetHints(t *testing.T) {
	for _, tc := range []struct {
		name string
		bot  bool
		resp map[string]any
		want func(string) bool
	}{
		{"230038", false, resp230038, func(h string) bool { return h == imCrossTenantP2PHint }},
		{"230027 user", false, resp230027, func(h string) bool { return strings.HasPrefix(h, imMaybeExternalTargetHint+"; ") }},
		{"230027 bot", true, resp230027, func(h string) bool {
			return strings.HasPrefix(h, imMaybeExternalTargetBotHint+"; ") && !strings.Contains(h, "auth login")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &imSendStub{sendResp: tc.resp}
			rt := newUserShortcutRuntime(t, shortcutRoundTripFunc(stub.roundTrip))
			identity := core.AsUser
			if tc.bot {
				rt = newBotShortcutRuntime(t, shortcutRoundTripFunc(stub.roundTrip))
				identity = core.AsBot
			}
			attachShortcutCmd(t, rt, ImMessagesReply, map[string]string{"message-id": "om_xxx", "text": "hi"})
			err := ImMessagesReply.Execute(context.Background(), rt)
			if p, ok := errs.ProblemOf(err); !ok || p.Code != tc.resp["code"] {
				t.Fatalf("err = %v, want code %v", err, tc.resp["code"])
			}
			if got := present(t, err, identity, nil).Hint; !tc.want(got) {
				t.Fatalf("hint = %q", got)
			}
			if len(stub.paths) != 1 {
				t.Fatalf("requests = %v, want only the reply", stub.paths)
			}
		})
	}
}
