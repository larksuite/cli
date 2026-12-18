// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package im

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/larksuite/cli/errs"
	"github.com/larksuite/cli/internal/errclass"
	"github.com/larksuite/cli/internal/output"
	"github.com/larksuite/cli/internal/recovery"
	"github.com/larksuite/cli/internal/validate"
	"github.com/larksuite/cli/shortcuts/common"
)

// wrapIMNetworkErr returns err unchanged when it is already a typed errs.*
// error (preserving its subtype / code / log_id from the runtime boundary),
// and only wraps a raw, unclassified error as a transport-level network error.
func wrapIMNetworkErr(err error, format string, args ...any) error {
	if _, ok := errs.ProblemOf(err); ok {
		return err
	}
	return errs.NewNetworkError(errs.SubtypeNetworkTransport, format, args...).WithCause(err)
}

func withIMValidationParam(err error, param string) error {
	if err == nil || param == "" {
		return err
	}
	var ve *errs.ValidationError
	if errors.As(err, &ve) && ve.Param == "" {
		ve.WithParam(param)
	}
	return err
}

// appendIMRecoveryHint attaches a recovery hint to err. A typed error keeps its
// classification (category/subtype/code/log_id); only the hint is appended to
// p.Hint (newline-joined when a hint already exists), and err is returned
// unchanged. An unclassified error falls back to a typed internal error.
func appendIMRecoveryHint(err error, hint string) error {
	if err == nil {
		return nil
	}
	if p, ok := errs.ProblemOf(err); ok {
		if strings.TrimSpace(p.Hint) != "" {
			p.Hint = p.Hint + "\n" + hint
		} else {
			p.Hint = hint
		}
		return err
	}
	return errs.NewInternalError(errs.SubtypeSDKError, "%s", err.Error()).WithHint(hint).WithCause(err)
}

// imMessageWriteUserScopes are the user scopes declared by +messages-send and
// +messages-reply.
var imMessageWriteUserScopes = []string{"im:message.send_as_user", "im:message"}

// Hints for send/reply failures whose real cause is a cross-tenant (external)
// target. These codes look like authorization problems, but neither extra
// scopes nor re-authorization can fix them, so the generic "run auth login"
// recovery sends agents into a re-auth loop.
const (
	imCrossTenantP2PHint = "Lark does not allow sending to a cross-tenant (external) user's one-to-one chat through the API, whatever the identity or scopes; re-authorizing will not help; send the message from the Lark client instead"

	imExternalChatUserHint = "the target is an external (cross-tenant) chat; sending to external chats with user identity through the API is not supported, whatever scopes are granted, so re-authorizing will not help; send the message from the Lark client instead"
	imExternalChatBotHint  = "the target is an external (cross-tenant) chat; a bot can operate in external chats only after the app's external sharing capability (对外共享) is enabled in the developer console, and some brands (e.g. Lark international) do not support this operation in external chats at all; adding scopes or re-authorizing will not help"

	imMaybeExternalTargetHint    = "the target may be an external (cross-tenant) chat or user, which the API does not allow sending to; re-authorizing will not fix that, so if the required scopes are already granted, send the message from the Lark client instead"
	imMaybeExternalTargetBotHint = "the target may be an external (cross-tenant) chat or user; a bot can operate in external chats only after the app's external sharing capability (对外共享) is enabled in the developer console, and cross-tenant one-to-one chats cannot be sent to at all; adding scopes will not fix that"
)

// explainIMSendError replaces the generic recovery hint on IM send/reply
// failures caused by cross-tenant targets:
//
//   - 230038 (cross-tenant one-to-one chat): always an external target.
//   - 230027 (access denied): when chatID is known and a best-effort chat
//     lookup reports external=true, say so; otherwise keep the authorization
//     recovery but lead with the external-target possibility.
//
// The extra chat lookup happens only after a 230027 failure, never on the
// success path. Any lookup failure leaves the static wording in place.
// userScopes are the command's declared user scopes, used for the
// authorization recovery because the server does not report missing scopes
// for 230027.
func explainIMSendError(rt *common.RuntimeContext, err error, chatID string, userScopes []string) error {
	p, ok := errs.ProblemOf(err)
	if !ok {
		return err
	}
	switch p.Code {
	case output.LarkErrCrossTenantP2PForbidden:
		return recovery.Attach(err, recovery.Join("", recovery.Text(imCrossTenantP2PHint)))
	case output.LarkErrUserNotAuthorized:
		if p.Subtype != errs.SubtypeUserUnauthorized {
			return err
		}
		bot := rt.IsBot()
		if chatID != "" && imChatIsExternal(rt, chatID) {
			if bot {
				// External is confirmed, but a bot's 230027 can still stem from
				// missing bot permissions, the app not being installed/available
				// to the tenant, or no access to the resource, so keep that
				// recovery alongside the external-sharing (对外共享) lead.
				return recovery.Attach(err, recovery.JoinHints("; ",
					recovery.Join("", recovery.Text(imExternalChatBotHint)),
					errclass.PermissionRecovery(nil, "bot", errs.SubtypeUserUnauthorized, ""),
				))
			}
			return recovery.Attach(err, recovery.Join("", recovery.Text(imExternalChatUserHint)))
		}
		identity, scopes, lead := "user", userScopes, imMaybeExternalTargetHint
		if bot {
			identity, scopes, lead = "bot", nil, imMaybeExternalTargetBotHint
		}
		return recovery.Attach(err, recovery.JoinHints("; ",
			recovery.Join("", recovery.Text(lead)),
			errclass.PermissionRecovery(scopes, identity, errs.SubtypeUserUnauthorized, ""),
		))
	}
	return err
}

// imChatInfo is the subset of GET /open-apis/im/v1/chats/:chat_id used to
// explain send failures.
type imChatInfo struct {
	External *bool `json:"external"`
}

// imChatIsExternal reports whether chatID is known to be an external chat.
// It is best-effort: any lookup or decode failure reports false.
func imChatIsExternal(rt *common.RuntimeContext, chatID string) bool {
	data, err := rt.DoAPIJSONTyped(http.MethodGet, "/open-apis/im/v1/chats/"+validate.EncodePathSegment(chatID), nil, nil)
	if err != nil {
		return false
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return false
	}
	var info imChatInfo
	if err := json.Unmarshal(raw, &info); err != nil || info.External == nil {
		return false
	}
	return *info.External
}
