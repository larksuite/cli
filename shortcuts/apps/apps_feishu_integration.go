// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package apps

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/larksuite/cli/errs"
	"github.com/larksuite/cli/internal/output"
	"github.com/larksuite/cli/internal/validate"
	"github.com/larksuite/cli/shortcuts/common"
)

const (
	feishuIntegrationPath        = apiBasePath + "/apps/%s/feishu-integration"
	feishuIntegrationAppsPath    = apiBasePath + "/feishu-integration/available-apps"
	feishuIntegrationBindingPath = feishuIntegrationPath + "/bindings"
)

const feishuLarkAppIDHint = "pass the Feishu/Lark app's client ID (cli_...); find it with `lark-cli apps +lark-integration-list --keyword <name>`"

// AppsFeishuIntegrationList searches the self-built Feishu/Lark apps the user can bind.
var AppsFeishuIntegrationList = common.Shortcut{
	Service:     appsService,
	Command:     "+lark-integration-list",
	Description: "Search the self-built Feishu/Lark apps the user can bind to a Miaoda app",
	Risk:        "read",
	Tips: []string{
		"Example: lark-cli apps +lark-integration-list --keyword <name>",
		"Example (next page): lark-cli apps +lark-integration-list --page-token <page_token>",
		"Lists only self-built apps the current user can see; each status is enabled, pending (no released version yet), disabled or deleted.",
	},
	Scopes:    []string{"spark:app:read"},
	AuthTypes: []string{"user"},
	HasFormat: true,
	Flags: []common.Flag{
		{Name: "keyword", Desc: "match Feishu/Lark app names"},
		{Name: "page-size", Type: "int", Desc: "page size (server default: 15)"},
		{Name: "page-token", Desc: "page_token from the previous response; pass unchanged"},
	},
	Validate: func(ctx context.Context, rctx *common.RuntimeContext) error {
		if rctx.Changed("page-size") && rctx.Int("page-size") < 1 {
			return appsValidationParamError("--page-size", "--page-size must be a positive integer")
		}
		return nil
	},
	DryRun: func(ctx context.Context, rctx *common.RuntimeContext) *common.DryRunAPI {
		return common.NewDryRunAPI().GET(feishuIntegrationAppsPath).
			Desc("Search bindable Feishu/Lark apps").Params(feishuIntegrationListParams(rctx))
	},
	Execute: func(ctx context.Context, rctx *common.RuntimeContext) error {
		data, err := rctx.CallAPITyped("GET", feishuIntegrationAppsPath, feishuIntegrationListParams(rctx), nil)
		if err != nil {
			return err
		}
		var result feishuIntegrationListResult
		if err := decodeFeishuIntegration(data, &result); err != nil {
			return err
		}
		if result.Apps == nil {
			result.Apps = []feishuIntegrationApp{}
		}
		meta := &output.Meta{Pagination: &output.PaginationMeta{
			Complete: !result.HasMore, NextToken: result.PageToken,
			Pages: 1, Items: len(result.Apps),
		}}
		rctx.OutFormat(data, meta, func(w io.Writer) { renderFeishuIntegrationList(w, result) })
		return nil
	},
}

// AppsFeishuIntegrationGet reads the Feishu/Lark app bound to the dev and online environments.
var AppsFeishuIntegrationGet = common.Shortcut{
	Service:     appsService,
	Command:     "+lark-integration-get",
	Description: "Get the Feishu/Lark app bound to a Miaoda app (dev and online)",
	Risk:        "read",
	Tips: []string{
		"Example: lark-cli apps +lark-integration-get --app-id <app_id>",
		"dev is the binding used while developing; online is the one the published app uses. has_unpublished_change=true means dev takes effect online only after the next release.",
	},
	Scopes:    []string{"spark:app:read"},
	AuthTypes: []string{"user"},
	HasFormat: true,
	Flags: []common.Flag{
		{Name: "app-id", Desc: "Miaoda app ID (app_...)", Required: true},
	},
	Validate: func(ctx context.Context, rctx *common.RuntimeContext) error {
		return validateFeishuIntegrationAppID(rctx)
	},
	DryRun: func(ctx context.Context, rctx *common.RuntimeContext) *common.DryRunAPI {
		return common.NewDryRunAPI().GET(feishuIntegrationURL(feishuIntegrationPath, rctx)).
			Desc("Get Feishu integration bindings")
	},
	Execute: func(ctx context.Context, rctx *common.RuntimeContext) error {
		data, err := rctx.CallAPITyped("GET", feishuIntegrationURL(feishuIntegrationPath, rctx), nil, nil)
		if err != nil {
			return withAppsHint(err, appIDListHint)
		}
		var result feishuIntegrationState
		if err := decodeFeishuIntegration(data, &result); err != nil {
			return err
		}
		rctx.OutFormat(data, nil, func(w io.Writer) { renderFeishuIntegrationState(w, result) })
		return nil
	},
}

// AppsFeishuIntegrationBind binds (or rebinds) a Feishu/Lark app to the dev environment.
var AppsFeishuIntegrationBind = common.Shortcut{
	Service:     appsService,
	Command:     "+lark-integration-bind",
	Description: "Bind a Feishu/Lark app to a Miaoda app's dev environment (rebinding replaces it)",
	Risk:        "write",
	Tips: []string{
		"Example: lark-cli apps +lark-integration-bind --app-id <app_id> --lark-app-id <cli_xxx>",
		"Binding the same Feishu/Lark app again refreshes its stored credentials. The online app keeps its binding until the next release.",
	},
	Scopes:    []string{"spark:app:write"},
	AuthTypes: []string{"user"},
	HasFormat: true,
	Flags: []common.Flag{
		{Name: "app-id", Desc: "Miaoda app ID (app_...)", Required: true},
		{Name: "lark-app-id", Desc: "Feishu/Lark app client ID (cli_...)", Required: true},
	},
	Validate: func(ctx context.Context, rctx *common.RuntimeContext) error {
		if err := validateFeishuIntegrationAppID(rctx); err != nil {
			return err
		}
		larkAppID := strings.TrimSpace(rctx.Str("lark-app-id"))
		if larkAppID == "" {
			return appsValidationParamError("--lark-app-id", "--lark-app-id is required").WithHint(feishuLarkAppIDHint)
		}
		if !strings.HasPrefix(larkAppID, "cli_") {
			return appsValidationParamError("--lark-app-id", `--lark-app-id must be a Feishu/Lark app client ID starting with "cli_"`).
				WithHint(feishuLarkAppIDHint)
		}
		return nil
	},
	DryRun: func(ctx context.Context, rctx *common.RuntimeContext) *common.DryRunAPI {
		return common.NewDryRunAPI().POST(feishuIntegrationURL(feishuIntegrationBindingPath, rctx)).
			Desc("Bind a Feishu/Lark app to the dev environment").Body(feishuIntegrationBindBody(rctx))
	},
	Execute: func(ctx context.Context, rctx *common.RuntimeContext) error {
		data, err := rctx.CallAPITyped("POST", feishuIntegrationURL(feishuIntegrationBindingPath, rctx), nil, feishuIntegrationBindBody(rctx))
		if err != nil {
			return withAppsHint(err, "verify --app-id and --lark-app-id; "+feishuLarkAppIDHint)
		}
		var result feishuIntegrationBindResult
		if err := decodeFeishuIntegration(data, &result); err != nil {
			return err
		}
		rctx.OutFormat(data, nil, func(w io.Writer) {
			if result.Binding != nil {
				fmt.Fprintf(w, "bound %s (%s) to %s\n", validate.SanitizeForTerminal(result.Binding.Name), validate.SanitizeForTerminal(result.Binding.LarkAppID), validate.SanitizeForTerminal(feishuEnvOrDev(result.Env)))
			}
		})
		return nil
	},
}

// AppsFeishuIntegrationUnbind removes the dev environment's Feishu/Lark app binding.
var AppsFeishuIntegrationUnbind = common.Shortcut{
	Service:     appsService,
	Command:     "+lark-integration-unbind",
	Description: "Unbind the Feishu/Lark app from a Miaoda app's dev environment",
	Risk:        "write",
	Tips: []string{
		"Example: lark-cli apps +lark-integration-unbind --app-id <app_id>",
		"Only the dev binding is removed; the online app keeps its binding until the next release.",
	},
	Scopes:    []string{"spark:app:write"},
	AuthTypes: []string{"user"},
	HasFormat: true,
	Flags: []common.Flag{
		{Name: "app-id", Desc: "Miaoda app ID (app_...)", Required: true},
	},
	Validate: func(ctx context.Context, rctx *common.RuntimeContext) error {
		return validateFeishuIntegrationAppID(rctx)
	},
	DryRun: func(ctx context.Context, rctx *common.RuntimeContext) *common.DryRunAPI {
		return common.NewDryRunAPI().DELETE(feishuIntegrationURL(feishuIntegrationBindingPath, rctx)).
			Desc("Unbind the Feishu/Lark app from the dev environment")
	},
	Execute: func(ctx context.Context, rctx *common.RuntimeContext) error {
		data, err := rctx.CallAPITyped("DELETE", feishuIntegrationURL(feishuIntegrationBindingPath, rctx), nil, nil)
		if err != nil {
			return withAppsHint(err, appIDListHint)
		}
		rctx.OutFormat(data, nil, func(w io.Writer) {
			fmt.Fprintln(w, "unbound the Feishu/Lark app from dev")
		})
		return nil
	},
}

type feishuIntegrationApp struct {
	LarkAppID  string `json:"lark_app_id"`
	Name       string `json:"name"`
	AvatarURL  string `json:"avatar_url"`
	AppStatus  string `json:"app_status"`
	ConsoleURL string `json:"console_url"`
}

type feishuIntegrationBinding struct {
	LarkAppID   string `json:"lark_app_id"`
	Name        string `json:"name"`
	AppStatus   string `json:"app_status"`
	SecretValid *bool  `json:"secret_valid,omitempty"` // false also when the server could not check
	// LatestVersionStatus is the Feishu/Lark app's newest version: under_audit,
	// reject, wait_publish, ... Empty when the server could not read it, and
	// always empty in the bind response.
	LatestVersionStatus string      `json:"latest_version_status,omitempty"`
	BoundBy             string      `json:"bound_by"`
	BoundAt             json.Number `json:"bound_at"` // epoch ms; number or decimal string on the wire
}

type feishuIntegrationListResult struct {
	Apps      []feishuIntegrationApp `json:"apps"`
	HasMore   bool                   `json:"has_more"`
	PageToken string                 `json:"page_token"`
}

type feishuIntegrationState struct {
	Dev                  *feishuIntegrationBinding `json:"dev,omitempty"`
	Online               *feishuIntegrationBinding `json:"online,omitempty"`
	Consistent           *bool                     `json:"consistent"`
	HasUnpublishedChange *bool                     `json:"has_unpublished_change"`
}

type feishuIntegrationBindResult struct {
	Env     string                    `json:"env"`
	Binding *feishuIntegrationBinding `json:"binding,omitempty"`
}

func validateFeishuIntegrationAppID(rctx *common.RuntimeContext) error {
	appID := strings.TrimSpace(rctx.Str("app-id"))
	if appID == "" {
		return appsValidationParamError("--app-id", "--app-id is required").
			WithHint("list your apps with `lark-cli apps +list`")
	}
	return validateRealAppID(appID)
}

func feishuIntegrationURL(pathFormat string, rctx *common.RuntimeContext) string {
	return fmt.Sprintf(pathFormat, validate.EncodePathSegment(strings.TrimSpace(rctx.Str("app-id"))))
}

func feishuIntegrationListParams(rctx *common.RuntimeContext) map[string]interface{} {
	params := map[string]interface{}{}
	if keyword := rctx.Str("keyword"); keyword != "" {
		params["keyword"] = keyword
	}
	if rctx.Changed("page-size") {
		params["page_size"] = rctx.Int("page-size")
	}
	if token := rctx.Str("page-token"); token != "" {
		params["page_token"] = token
	}
	return params
}

func feishuIntegrationBindBody(rctx *common.RuntimeContext) map[string]interface{} {
	return map[string]interface{}{"lark_app_id": strings.TrimSpace(rctx.Str("lark-app-id"))}
}

func feishuEnvOrDev(env string) string {
	if env == "" {
		return "dev"
	}
	return env
}

func decodeFeishuIntegration(data map[string]interface{}, target interface{}) error {
	raw, err := json.Marshal(data)
	if err == nil {
		err = json.Unmarshal(raw, target)
	}
	if err != nil {
		return errs.NewInternalError(errs.SubtypeInvalidResponse, "invalid Feishu integration response").WithCause(err)
	}
	return nil
}

func renderFeishuIntegrationList(w io.Writer, result feishuIntegrationListResult) {
	if len(result.Apps) == 0 {
		fmt.Fprintln(w, "No bindable Feishu/Lark apps found.")
	} else {
		rows := make([][]string, 0, len(result.Apps))
		for _, app := range result.Apps {
			rows = append(rows, []string{validate.SanitizeForTerminal(app.LarkAppID), validate.SanitizeForTerminal(app.Name), validate.SanitizeForTerminal(app.AppStatus)})
		}
		renderAlignedTable(w, []string{"lark_app_id", "name", "app_status"}, rows)
	}
	if result.HasMore {
		fmt.Fprintf(w, "More apps: repeat with --page-token %q\n", result.PageToken)
	}
}

func formatFeishuStateBool(value *bool) string {
	if value == nil {
		return "unknown"
	}
	return fmt.Sprint(*value)
}

func renderFeishuIntegrationState(w io.Writer, state feishuIntegrationState) {
	missingBinding := "(unknown)"
	if state.Consistent != nil && state.HasUnpublishedChange != nil {
		missingBinding = "(not bound)"
	}
	rows := make([][]string, 0, 2)
	for _, env := range []struct {
		name    string
		binding *feishuIntegrationBinding
	}{{"dev", state.Dev}, {"online", state.Online}} {
		if env.binding == nil {
			rows = append(rows, []string{env.name, "-", missingBinding, "-", "-", "-"})
			continue
		}
		secretValid := formatFeishuStateBool(env.binding.SecretValid)
		versionStatus := env.binding.LatestVersionStatus
		if versionStatus == "" {
			versionStatus = "-"
		}
		rows = append(rows, []string{env.name, validate.SanitizeForTerminal(env.binding.LarkAppID), validate.SanitizeForTerminal(env.binding.Name), validate.SanitizeForTerminal(env.binding.AppStatus), secretValid, validate.SanitizeForTerminal(versionStatus)})
	}
	renderAlignedTable(w, []string{"env", "lark_app_id", "name", "app_status", "secret_valid", "latest_version_status"}, rows)
	fmt.Fprintf(w, "consistent: %s\nhas_unpublished_change: %s\n", formatFeishuStateBool(state.Consistent), formatFeishuStateBool(state.HasUnpublishedChange))
}
