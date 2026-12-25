// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package im

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/larksuite/cli/internal/event"
	"github.com/larksuite/cli/internal/event/processing"
)

func TestCardActionTriggerRegistered(t *testing.T) {
	def, ok := lookupCompiledDef(t, "card.action.trigger")
	if !ok {
		t.Fatal("card.action.trigger should be registered via Keys()")
	}
	if def.Schema.Custom == nil {
		t.Error("card.action.trigger must set Schema.Custom")
	}
	if def.Process == nil {
		t.Error("card.action.trigger must set Process")
	}
	if len(def.Scopes) == 0 {
		t.Error("Scopes must not be empty")
	}
	if len(def.Params) != 1 {
		t.Fatalf("len(Params) = %d, want 1", len(def.Params))
	}
	p := def.Params[0]
	if p.Name != paramFetchCardContent || p.Type != event.ParamBool || p.Required || p.SubscriptionKey || p.Default != "true" {
		t.Errorf("fetch_card_content param = %+v, want optional non-subscription-key bool defaulting to true", p)
	}
}

func TestProcessCardAction_Button(t *testing.T) {
	payload := `{
		"schema": "2.0",
		"header": {
			"event_id": "ev_btn_001",
			"event_type": "card.action.trigger",
			"create_time": "1776409469273"
		},
		"event": {
			"operator": {"open_id": "ou_operator"},
			"token": "c-token-btn",
			"host": "im_message",
			"action": {
				"tag": "button",
				"value": {"key": "approve"},
				"name": "approve_btn",
				"form_value": {},
				"options": [],
				"checked": false
			},
			"context": {
				"open_message_id": "om_msg_001",
				"open_chat_id": "oc_chat_001"
			}
		}
	}`
	out := runCardAction(t, payload, nil)

	if out.Type != "card.action.trigger" {
		t.Errorf("Type = %q, want card.action.trigger", out.Type)
	}
	if out.EventID != "ev_btn_001" {
		t.Errorf("EventID = %q", out.EventID)
	}
	if out.OperatorID != "ou_operator" {
		t.Errorf("OperatorID = %q", out.OperatorID)
	}
	if out.ActionTag != "button" {
		t.Errorf("ActionTag = %q, want button", out.ActionTag)
	}
	if out.ActionValue != `{"key":"approve"}` {
		t.Errorf("ActionValue = %q", out.ActionValue)
	}
	if out.ActionName != "approve_btn" {
		t.Errorf("ActionName = %q", out.ActionName)
	}
	if out.Token != "c-token-btn" {
		t.Errorf("Token = %q", out.Token)
	}
	if out.MessageID != "om_msg_001" {
		t.Errorf("MessageID = %q", out.MessageID)
	}
	if out.ChatID != "oc_chat_001" {
		t.Errorf("ChatID = %q", out.ChatID)
	}
	if out.Host != "im_message" {
		t.Errorf("Host = %q", out.Host)
	}
	if out.Timestamp != "1776409469273" {
		t.Errorf("Timestamp = %q", out.Timestamp)
	}
}

func TestProcessCardAction_FormSubmit(t *testing.T) {
	payload := `{
		"schema": "2.0",
		"header": {
			"event_id": "ev_form_001",
			"event_type": "card.action.trigger",
			"create_time": "1776409469274"
		},
		"event": {
			"operator": {"open_id": "ou_form_user"},
			"token": "c-token-form",
			"host": "im_message",
			"action": {
				"tag": "button",
				"value": {},
				"name": "submit_btn",
				"form_value": {"name": "test-user", "reason": "testing"},
				"options": [],
				"checked": false
			},
			"context": {
				"open_message_id": "om_form_001",
				"open_chat_id": "oc_chat_002"
			}
		}
	}`
	out := runCardAction(t, payload, nil)

	if out.FormValue != `{"name":"test-user","reason":"testing"}` {
		t.Errorf("FormValue = %q", out.FormValue)
	}
	if out.ActionTag != "button" {
		t.Errorf("ActionTag = %q, want button", out.ActionTag)
	}
}

func TestProcessCardAction_MultiSelect(t *testing.T) {
	payload := `{
		"schema": "2.0",
		"header": {
			"event_id": "ev_ms_001",
			"event_type": "card.action.trigger",
			"create_time": "1776409469275"
		},
		"event": {
			"operator": {"open_id": "ou_ms_user"},
			"token": "c-token-ms",
			"host": "im_message",
			"action": {
				"tag": "multi_select_static",
				"value": {},
				"name": "multi_select",
				"options": ["opt_1", "opt_3"],
				"checked": false
			},
			"context": {
				"open_message_id": "om_ms_001",
				"open_chat_id": "oc_chat_003"
			}
		}
	}`
	out := runCardAction(t, payload, nil)

	if out.Options != "opt_1,opt_3" {
		t.Errorf("Options = %q, want opt_1,opt_3", out.Options)
	}
	if out.ActionTag != "multi_select_static" {
		t.Errorf("ActionTag = %q", out.ActionTag)
	}
}

func TestProcessCardAction_Input(t *testing.T) {
	payload := `{
		"schema": "2.0",
		"header": {
			"event_id": "ev_input_001",
			"event_type": "card.action.trigger",
			"create_time": "1776409469276"
		},
		"event": {
			"operator": {"open_id": "ou_input_user"},
			"token": "c-token-input",
			"host": "im_message",
			"action": {
				"tag": "input",
				"value": {},
				"name": "text_input",
				"input_value": "hello world",
				"options": [],
				"checked": false
			},
			"context": {
				"open_message_id": "om_input_001",
				"open_chat_id": "oc_chat_004"
			}
		}
	}`
	out := runCardAction(t, payload, nil)

	if out.InputValue != "hello world" {
		t.Errorf("InputValue = %q", out.InputValue)
	}
	if out.ActionTag != "input" {
		t.Errorf("ActionTag = %q", out.ActionTag)
	}
}

func TestProcessCardAction_DatePicker(t *testing.T) {
	payload := `{
		"schema": "2.0",
		"header": {
			"event_id": "ev_date_001",
			"event_type": "card.action.trigger",
			"create_time": "1776409469277"
		},
		"event": {
			"operator": {"open_id": "ou_date_user"},
			"token": "c-token-date",
			"host": "im_message",
			"action": {
				"tag": "date_picker",
				"value": {},
				"name": "date_selector",
				"option": "2024-04-01 +0800",
				"timezone": "Asia/Shanghai",
				"options": [],
				"checked": false
			},
			"context": {
				"open_message_id": "om_date_001",
				"open_chat_id": "oc_chat_005"
			}
		}
	}`
	out := runCardAction(t, payload, nil)

	if out.Option != "2024-04-01 +0800" {
		t.Errorf("Option = %q", out.Option)
	}
	if out.Timezone != "Asia/Shanghai" {
		t.Errorf("Timezone = %q", out.Timezone)
	}
}

func TestProcessCardAction_MalformedPayload(t *testing.T) {
	raw := &event.RawEvent{
		EventID:   "ev_bad",
		EventType: "card.action.trigger",
		Payload:   json.RawMessage(`not json`),
		Timestamp: time.Now(),
	}
	got, err := processCardAction(context.Background(), nil, raw, nil)
	if !processing.IsDropMalformed(err) {
		t.Fatalf("malformed payload must be dropped with a malformed marker, got err=%v", err)
	}
	if got != nil {
		t.Errorf("malformed payload must be dropped without output, got %q", string(got))
	}
}

func TestProcessCardAction_MessageGetSuccess(t *testing.T) {
	payload := `{
		"schema": "2.0",
		"header": {
			"event_id": "ev_mg_ok",
			"event_type": "card.action.trigger",
			"create_time": "1776409469278"
		},
		"event": {
			"operator": {"open_id": "ou_mg_user"},
			"token": "c-token-mg",
			"host": "im_message",
			"action": {
				"tag": "button",
				"value": {"key": "click"},
				"name": "btn",
				"form_value": {},
				"options": [],
				"checked": false
			},
			"context": {
				"open_message_id": "om_mg_001",
				"open_chat_id": "oc_chat_mg"
			}
		}
	}`
	cardContent := `{"header":{"title":{"tag":"plain_text","content":"A card"}}}`
	mock := &mockAPIClient{resp: `{
		"code": 0,
		"msg": "success",
		"data": {
			"items": [{
				"body": {"content": "` + escapeJSON(cardContent) + `"}
			}]
		}
	}`}
	out := runCardAction(t, payload, mock)

	if mock.calls != 1 {
		t.Errorf("CallAPI calls = %d, want 1", mock.calls)
	}
	if out.CardContent == "" {
		t.Error("CardContent should not be empty when message get succeeds")
	}
}

func TestProcessCardAction_SkipCardFetch(t *testing.T) {
	payload := `{
		"schema": "2.0",
		"header": {
			"event_id": "ev_skip_001",
			"event_type": "card.action.trigger",
			"create_time": "1776409469282"
		},
		"event": {
			"operator": {"open_id": "ou_skip_user"},
			"token": "c-token-skip",
			"host": "im_message",
			"action": {
				"tag": "button",
				"value": {"key": "approve"},
				"name": "approve_btn",
				"form_value": {"note": "fast"},
				"input_value": "typed",
				"option": "opt_1",
				"options": ["opt_1", "opt_2"],
				"checked": true,
				"timezone": "Asia/Shanghai"
			},
			"context": {
				"open_message_id": "om_skip_001",
				"open_chat_id": "oc_chat_skip"
			}
		}
	}`
	for _, val := range []string{"false", " FALSE "} {
		t.Run(val, func(t *testing.T) {
			mock := &mockAPIClient{resp: `{"code":0,"msg":"success","data":{"items":[{"body":{"content":"should-not-be-fetched"}}]}}`}
			out, rawJSON := runCardActionRawWithParams(t, payload, mock, map[string]string{paramFetchCardContent: val})

			if mock.calls != 0 {
				t.Errorf("CallAPI calls = %d, want 0 when %s=%q", mock.calls, paramFetchCardContent, val)
			}
			if out.CardContent != "" {
				t.Errorf("CardContent = %q, want empty when fetch skipped", out.CardContent)
			}
			if bytes.Contains(rawJSON, []byte(`"card_content"`)) {
				t.Errorf("raw JSON should omit card_content key when fetch skipped, got %s", string(rawJSON))
			}
			var rawFields map[string]any
			if err := json.Unmarshal(rawJSON, &rawFields); err != nil {
				t.Fatalf("unmarshal raw JSON: %v", err)
			}
			if _, exists := rawFields["card_content"]; exists {
				t.Errorf("raw JSON object must not contain card_content key when fetch skipped, got %s", string(rawJSON))
			}
			if out.Type != "card.action.trigger" || out.EventID != "ev_skip_001" || out.Timestamp != "1776409469282" {
				t.Errorf("header fields altered: type=%q event_id=%q timestamp=%q", out.Type, out.EventID, out.Timestamp)
			}
			if out.OperatorID != "ou_skip_user" || out.MessageID != "om_skip_001" || out.ChatID != "oc_chat_skip" || out.Host != "im_message" || out.Token != "c-token-skip" {
				t.Errorf("context fields altered: %+v", out)
			}
			if out.ActionTag != "button" || out.ActionValue != `{"key":"approve"}` || out.ActionName != "approve_btn" ||
				out.FormValue != `{"note":"fast"}` || out.InputValue != "typed" || out.Option != "opt_1" ||
				out.Options != "opt_1,opt_2" || !out.Checked || out.Timezone != "Asia/Shanghai" {
				t.Errorf("action fields altered: %+v", out)
			}
		})
	}
}

func TestProcessCardAction_FetchCardContentExplicitTrue(t *testing.T) {
	payload := `{
		"schema": "2.0",
		"header": {
			"event_id": "ev_true_001",
			"event_type": "card.action.trigger",
			"create_time": "1776409469283"
		},
		"event": {
			"operator": {"open_id": "ou_true_user"},
			"token": "c-token-true",
			"host": "im_message",
			"action": {
				"tag": "button",
				"value": {"key": "click"},
				"name": "btn"
			},
			"context": {
				"open_message_id": "om_true_001",
				"open_chat_id": "oc_chat_true"
			}
		}
	}`
	cardContent := `{"header":{"title":{"tag":"plain_text","content":"A card"}}}`
	mock := &mockAPIClient{resp: `{"code":0,"msg":"success","data":{"items":[{"body":{"content":"` + escapeJSON(cardContent) + `"}}]}}`}
	out := runCardActionWithParams(t, payload, mock, map[string]string{paramFetchCardContent: "true"})

	if mock.calls != 1 {
		t.Errorf("CallAPI calls = %d, want 1", mock.calls)
	}
	if out.CardContent != cardContent {
		t.Errorf("CardContent = %q, want %q", out.CardContent, cardContent)
	}
}

func TestProcessCardAction_MessageGetErrorCode(t *testing.T) {
	payload := `{
		"schema": "2.0",
		"header": {
			"event_id": "ev_mg_ec",
			"event_type": "card.action.trigger",
			"create_time": "1776409469279"
		},
		"event": {
			"operator": {"open_id": "ou_mg_user2"},
			"token": "c-token-mg2",
			"host": "im_message",
			"action": {
				"tag": "button",
				"value": {},
				"name": "btn",
				"form_value": {},
				"options": [],
				"checked": false
			},
			"context": {
				"open_message_id": "om_mg_002",
				"open_chat_id": "oc_chat_mg2"
			}
		}
	}`
	mock := &mockAPIClient{resp: `{"code": 1, "msg": "error", "data": {"items": []}}`}
	out := runCardAction(t, payload, mock)

	if out.CardContent != "" {
		t.Errorf("CardContent should be empty when code != 0, got %q", out.CardContent)
	}
}

func TestProcessCardAction_MessageGetFailure(t *testing.T) {
	payload := `{
		"schema": "2.0",
		"header": {
			"event_id": "ev_mg_fail",
			"event_type": "card.action.trigger",
			"create_time": "1776409469280"
		},
		"event": {
			"operator": {"open_id": "ou_mg_user3"},
			"token": "c-token-mg3",
			"host": "im_message",
			"action": {
				"tag": "button",
				"value": {},
				"name": "btn",
				"form_value": {},
				"options": [],
				"checked": false
			},
			"context": {
				"open_message_id": "om_mg_003",
				"open_chat_id": "oc_chat_mg3"
			}
		}
	}`
	mock := &mockAPIClient{errResp: true}
	out := runCardAction(t, payload, mock)

	if out.CardContent != "" {
		t.Errorf("CardContent should be empty when message get fails, got %q", out.CardContent)
	}
}

func TestProcessCardAction_EmptyMessageID(t *testing.T) {
	payload := `{
		"schema": "2.0",
		"header": {
			"event_id": "ev_no_msg",
			"event_type": "card.action.trigger",
			"create_time": "1776409469281"
		},
		"event": {
			"operator": {"open_id": "ou_no_msg"},
			"token": "c-token-nm",
			"host": "im_message",
			"action": {
				"tag": "button",
				"value": {},
				"name": "btn",
				"form_value": {},
				"options": [],
				"checked": false
			},
			"context": {
				"open_message_id": "",
				"open_chat_id": "oc_chat_nm"
			}
		}
	}`
	out := runCardAction(t, payload, nil)

	if out.CardContent != "" {
		t.Errorf("CardContent should be empty when message_id is absent, got %q", out.CardContent)
	}
}

type mockAPIClient struct {
	resp    string
	errResp bool
	calls   int
}

func (m *mockAPIClient) CallAPI(_ context.Context, _, _ string, _ interface{}) (json.RawMessage, error) {
	m.calls++
	if m.errResp {
		return nil, context.DeadlineExceeded
	}
	return json.RawMessage(m.resp), nil
}

func runCardAction(t *testing.T, payload string, rt event.APIClient) CardActionTriggerOutput {
	t.Helper()
	return runCardActionWithParams(t, payload, rt, nil)
}

func runCardActionWithParams(t *testing.T, payload string, rt event.APIClient, params map[string]string) CardActionTriggerOutput {
	t.Helper()
	out, _ := runCardActionRawWithParams(t, payload, rt, params)
	return out
}

func runCardActionRawWithParams(t *testing.T, payload string, rt event.APIClient, params map[string]string) (CardActionTriggerOutput, json.RawMessage) {
	t.Helper()
	raw := &event.RawEvent{
		EventID:   "ev_test",
		EventType: "card.action.trigger",
		Payload:   json.RawMessage(payload),
		Timestamp: time.Now(),
	}
	fillCanonicalFromHeader(t, raw)
	got, err := processCardAction(context.Background(), rt, raw, params)
	if err != nil {
		t.Fatalf("Process error: %v", err)
	}
	var out CardActionTriggerOutput
	if err := json.Unmarshal(got, &out); err != nil {
		t.Fatalf("Process output is not valid CardActionTriggerOutput JSON: %v\nraw=%s", err, string(got))
	}
	return out, got
}

func escapeJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b[1 : len(b)-1])
}
