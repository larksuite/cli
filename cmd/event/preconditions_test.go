// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package event

import (
	"context"
	"errors"
	"testing"

	"github.com/larksuite/cli/internal/appmeta"
	"github.com/larksuite/cli/internal/core"
	eventlib "github.com/larksuite/cli/internal/event"
	appconsume "github.com/larksuite/cli/internal/event/application/consume"
)

func preconditionByName(list []appconsume.Precondition, name string) *appconsume.Precondition {
	for i := range list {
		if list[i].Name == name {
			return &list[i]
		}
	}
	return nil
}

// An unusable credential blocks the decision and carries the exact error a
// real run would have returned, so both paths refuse for the same reason.
func TestReadPreconditions_TokenErrorBlocksWithTheSameError(t *testing.T) {
	tokenErr := errors.New("no tenant token available")
	pf := &preflightCtx{
		appID:    "cli_test",
		identity: core.AsBot,
		keyDef:   &eventlib.KeyDefinition{Key: "demo.thing.updated_v1"},
	}
	got := readPreconditions(context.Background(), pf, nil, tokenErr)

	cred := preconditionByName(got, "credentials_available")
	if cred == nil {
		t.Fatal("credentials_available precondition missing")
	}
	if cred.Status != appconsume.PreconditionBlocked || !errors.Is(cred.BlockErr, tokenErr) {
		t.Errorf("token failure must block with the original error, got %+v", cred)
	}
}

// A scope ledger nobody could read is reported as unknown — never as ok.
func TestReadPreconditions_UnreadableScopesAreUnknown(t *testing.T) {
	pf := &preflightCtx{
		appID:    "cli_test",
		identity: core.AsBot,
		keyDef: &eventlib.KeyDefinition{
			Key:    "demo.thing.updated_v1",
			Scopes: []string{"demo:read"},
		},
		appVer: nil, // no published version: the bot scope ledger is unreadable
	}
	got := readPreconditions(context.Background(), pf, nil, nil)

	scopes := preconditionByName(got, "scopes_granted")
	if scopes == nil {
		t.Fatal("scopes_granted precondition missing")
	}
	if scopes.Status != appconsume.PreconditionUnknown {
		t.Errorf("an unreadable ledger must report unknown, got %q", scopes.Status)
	}
}

// The published app_versions ledger only lists bot-identity event
// subscriptions. A user-identity EventKey (vc.note.generated_v1,
// minutes.minute.generated_v1, …) never appears there even when it is
// subscribed in the console, so the console check cannot be answered from that
// ledger: report unknown and let the stream open instead of refusing it.
func TestReadPreconditions_UserIdentityEventsAreUnknownNotBlocked(t *testing.T) {
	appVer := &appmeta.AppVersion{EventTypes: []string{"im.message.receive_v1"}}
	keyDef := &eventlib.KeyDefinition{
		Key:                   "vc.note.generated_v1",
		RequiredConsoleEvents: []string{"vc.note.generated_v1"},
	}

	user := readPreconditions(context.Background(), &preflightCtx{appID: "cli_test", identity: core.AsUser, keyDef: keyDef, appVer: appVer}, nil, nil)
	console := preconditionByName(user, "console_event_published")
	if console == nil {
		t.Fatal("console_event_published precondition missing")
	}
	if console.Status != appconsume.PreconditionUnknown || console.BlockErr != nil {
		t.Errorf("user-identity events must report unknown without a blocking error, got %+v", console)
	}

	// Bot-identity events are covered by the ledger: a missing subscription still blocks.
	bot := readPreconditions(context.Background(), &preflightCtx{appID: "cli_test", identity: core.AsBot, keyDef: keyDef, appVer: appVer}, nil, nil)
	if got := preconditionByName(bot, "console_event_published"); got == nil || got.Status != appconsume.PreconditionBlocked {
		t.Errorf("bot-identity events missing from the ledger must still block, got %+v", got)
	}
}
