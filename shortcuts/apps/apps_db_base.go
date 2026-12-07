// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package apps

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/larksuite/cli/errs"
	"github.com/larksuite/cli/internal/recovery"
	"github.com/larksuite/cli/internal/validate"
	"github.com/larksuite/cli/shortcuts/common"
)

func appDBBasePath(appID, action string) string {
	return apiBasePath + "/apps/" + validate.EncodePathSegment(appID) + "/db_base/" + action
}

const appBaseSQLMaxSize = 1048576

// Pointers on required wire fields distinguish an omitted value from false,
// zero, an empty string or an empty collection. The same typed projection is
// emitted only after its required fields have been checked.
type appBaseError struct {
	Code    *string `json:"code"`
	Message *string `json:"message"`
}
type appBaseTable struct {
	TableID   *string `json:"table_id"`
	TableName *string `json:"table_name"`
}
type appBaseBinding struct {
	BaseToken *string         `json:"base_token"`
	BaseName  *string         `json:"base_name,omitempty"`
	Tables    *[]appBaseTable `json:"tables"`
}
type appBaseListResult struct {
	Bindings *[]appBaseBinding `json:"bindings"`
}
type appBaseTableDDLRequest struct {
	BaseToken string   `json:"base_token"`
	TableIDs  []string `json:"table_ids"`
}
type appBaseTableDDL struct {
	TableID   *string `json:"table_id"`
	TableName *string `json:"table_name"`
	DDL       *string `json:"ddl"`
}
type appBaseTableDDLResult struct {
	Tables *[]appBaseTableDDL `json:"tables"`
}
type appBaseCreateResult struct {
	BaseToken      *string       `json:"base_token,omitempty"`
	Name           *string       `json:"name,omitempty"`
	URL            *string       `json:"url,omitempty"`
	DefaultTableID *string       `json:"default_table_id,omitempty"`
	Bound          *bool         `json:"bound,omitempty"`
	BindingError   *appBaseError `json:"binding_error,omitempty"`
}
type appBaseBindingResult struct {
	Changed *bool         `json:"changed"`
	Error   *appBaseError `json:"error,omitempty"`
}
type appBaseChangeResponse struct {
	Result *appBaseBindingResult `json:"result"`
}
type appBaseChangeOutput struct {
	APIError        error                `json:"api_error,omitempty"`
	AppID           string               `json:"app_id"`
	BaseToken       string               `json:"base_token"`
	TableIDs        []string             `json:"table_ids,omitempty"`
	RemoveWholeBase bool                 `json:"remove_whole_base,omitempty"`
	Result          appBaseBindingResult `json:"result"`
}
type appBaseChangeRequest struct {
	BaseToken       string   `json:"base_token"`
	TableIDs        []string `json:"table_ids,omitempty"`
	RemoveWholeBase bool     `json:"remove_whole_base,omitempty"`
}
type appBaseCreateRequest struct {
	Name *string `json:"name,omitempty"`
}
type appBaseSQLRequest struct {
	SQL string `json:"sql"`
}

// The gateway may encode i64 fields as JSON strings. Decode them without a
// float conversion and keep integer values in the CLI output.
type appBaseSQLInt64 int64

func (n *appBaseSQLInt64) UnmarshalJSON(data []byte) error {
	var number json.Number
	if err := json.Unmarshal(data, &number); err != nil {
		return err
	}
	value, err := number.Int64()
	if err != nil {
		return err
	}
	*n = appBaseSQLInt64(value)
	return nil
}

type appBaseSQLStatement struct {
	StatementType *string          `json:"statement_type"`
	Data          *string          `json:"data"`
	AffectedRows  *appBaseSQLInt64 `json:"affected_rows,omitempty"`
	RecordCount   *appBaseSQLInt64 `json:"record_count,omitempty"`
	Error         *appBaseError    `json:"error,omitempty"`
}
type appBaseSQLResult struct {
	Results             *[]appBaseSQLStatement `json:"results"`
	ErrorStatementIndex *appBaseSQLInt64       `json:"error_statement_index,omitempty"`
	Error               *appBaseError          `json:"error,omitempty"`
}

// APIError is a CLI-owned error projection for a response which also contains
// a committed outcome. Keep the IDL business error fields unchanged.
type appBaseCreateOutput struct {
	appBaseCreateResult
	APIError error `json:"api_error,omitempty"`
}
type appBaseSQLOutput struct {
	appBaseSQLResult
	APIError error `json:"api_error,omitempty"`
}

func appBaseResponseError(format string, args ...any) *errs.InternalError {
	return errs.NewInternalError(errs.SubtypeInvalidResponse, "Base API response: "+format, args...)
}
func decodeAppBaseData(data map[string]any, dst any) error {
	if data == nil {
		return appBaseResponseError("data is missing")
	}
	b, err := json.Marshal(data)
	if err != nil {
		return appBaseResponseError("cannot encode data: %v", err).WithCause(err)
	}
	if err = json.Unmarshal(b, dst); err != nil {
		return appBaseResponseError("unexpected field type: %v", err).WithCause(err)
	}
	return nil
}
func validateAppBaseError(e *appBaseError) error {
	if e != nil && (e.Code == nil || e.Message == nil) {
		return appBaseResponseError("error requires code and message")
	}
	return nil
}
func validateAppBaseID(param, value string, limit int) error {
	if strings.TrimSpace(value) == "" || (limit > 0 && len(value) > limit) {
		return appsValidationParamError(param, "%s must be non-empty and within the API length limit", param)
	}
	return nil
}
func validateAppBaseApp(r *common.RuntimeContext, limit int) error {
	appID := r.Str("app-id")
	if err := validateAppBaseID("--app-id", appID, limit); err != nil {
		return err
	}
	return validateRealAppID(appID)
}
func validateAppBaseTables(r *common.RuntimeContext, unbind bool) error {
	if err := validateAppBaseApp(r, 256); err != nil {
		return err
	}
	if err := validateAppBaseID("--base-token", r.Str("base-token"), 512); err != nil {
		return err
	}
	ids := r.StrSlice("table-ids")
	if unbind && r.Bool("whole-base") {
		if r.Changed("table-ids") {
			return appsValidationParamError("--whole-base", "--whole-base and --table-ids are mutually exclusive")
		}
		return nil
	}
	if len(ids) == 0 || len(ids) > 1000 {
		return appsValidationParamError("--table-ids", "provide between 1 and 1000 table IDs")
	}
	for _, id := range ids {
		if err := validateAppBaseID("--table-ids", id, 512); err != nil {
			return err
		}
	}
	return nil
}

var AppsDBBaseList = common.Shortcut{
	Service: appsService, Command: "+db-base-list", Description: "List the Base tables bound to an app", Risk: "read",
	Scopes: []string{"spark:app:read"}, AuthTypes: []string{"user"}, HasFormat: true,
	Flags:    []common.Flag{{Name: "app-id", Desc: "Miaoda application ID", Required: true}},
	Validate: func(_ context.Context, r *common.RuntimeContext) error { return validateAppBaseApp(r, 256) },
	DryRun: func(_ context.Context, r *common.RuntimeContext) *common.DryRunAPI {
		return common.NewDryRunAPI().POST(appDBBasePath(r.Str("app-id"), "list"))
	},
	Execute: func(_ context.Context, r *common.RuntimeContext) error {
		data, err := r.CallAPITyped("POST", appDBBasePath(r.Str("app-id"), "list"), nil, nil)
		if err != nil {
			return err
		}
		var out appBaseListResult
		if err = decodeAppBaseData(data, &out); err != nil {
			return err
		}
		if out.Bindings == nil {
			return appBaseResponseError("bindings is missing or null")
		}
		for _, binding := range *out.Bindings {
			if binding.BaseToken == nil || binding.Tables == nil {
				return appBaseResponseError("binding requires base_token and tables")
			}
			for _, table := range *binding.Tables {
				if table.TableID == nil || table.TableName == nil {
					return appBaseResponseError("table requires table_id and table_name")
				}
			}
		}
		r.OutFormat(out, nil, func(w io.Writer) {
			for _, binding := range *out.Bindings {
				fmt.Fprintln(w, *binding.BaseToken, appBaseString(binding.BaseName))
				for _, table := range *binding.Tables {
					fmt.Fprintf(w, "  %s\t%s\n", *table.TableID, *table.TableName)
				}
			}
		})
		return nil
	},
}

var AppsDBBaseTableGet = common.Shortcut{
	Service: appsService, Command: "+db-base-table-get", Description: "Get the table DDL for one or more Base tables bound to an app", Risk: "read",
	Scopes: []string{"spark:app:read"}, AuthTypes: []string{"user"}, HasFormat: true,
	Flags: []common.Flag{
		{Name: "app-id", Desc: "Miaoda application ID", Required: true},
		{Name: "base-token", Desc: "Target Base token", Required: true},
		{Name: "table-ids", Type: "string_slice", Desc: "Table IDs to query, comma-separated or repeated (1-1000 IDs)", Required: true},
	},
	Validate: func(_ context.Context, r *common.RuntimeContext) error { return validateAppBaseTables(r, false) },
	DryRun: func(_ context.Context, r *common.RuntimeContext) *common.DryRunAPI {
		return common.NewDryRunAPI().POST(appDBBasePath(r.Str("app-id"), "table_ddl")).Body(appBaseTableDDLBody(r))
	},
	Execute: func(_ context.Context, r *common.RuntimeContext) error {
		data, err := r.CallAPITyped("POST", appDBBasePath(r.Str("app-id"), "table_ddl"), nil, appBaseTableDDLBody(r))
		if err != nil {
			return err
		}
		var out appBaseTableDDLResult
		if err = decodeAppBaseData(data, &out); err != nil {
			return err
		}
		if out.Tables == nil {
			return appBaseResponseError("tables is missing or null")
		}
		for _, table := range *out.Tables {
			if table.TableID == nil || table.TableName == nil || table.DDL == nil {
				return appBaseResponseError("table requires table_id, table_name, and ddl")
			}
		}
		r.OutFormat(out, nil, func(w io.Writer) {
			for _, table := range *out.Tables {
				fmt.Fprintln(w, *table.DDL)
			}
		})
		return nil
	},
}

func appBaseTableDDLBody(r *common.RuntimeContext) appBaseTableDDLRequest {
	return appBaseTableDDLRequest{BaseToken: r.Str("base-token"), TableIDs: r.StrSlice("table-ids")}
}

var AppsDBBaseCreate = common.Shortcut{
	Service: appsService, Command: "+db-base-create", Description: "Create a Base and bind its default table to an app", Risk: "high-risk-write",
	Scopes: []string{"spark:app:write"}, AuthTypes: []string{"user"}, HasFormat: true,
	Flags:    []common.Flag{{Name: "app-id", Desc: "Miaoda application ID", Required: true}, {Name: "name", Desc: "Base name; omitted to use the server default"}},
	Validate: func(_ context.Context, r *common.RuntimeContext) error { return validateAppBaseApp(r, 0) },
	DryRun: func(_ context.Context, r *common.RuntimeContext) *common.DryRunAPI {
		return common.NewDryRunAPI().POST(appDBBasePath(r.Str("app-id"), "create")).Body(appBaseCreateBody(r))
	},
	Execute: func(_ context.Context, r *common.RuntimeContext) error {
		data, apiErr := r.CallAPITyped("POST", appDBBasePath(r.Str("app-id"), "create"), nil, appBaseCreateBody(r))
		var out appBaseCreateResult
		decodeErr := decodeAppBaseData(data, &out)
		if decodeErr == nil {
			decodeErr = validateAppBaseError(out.BindingError)
		}
		if decodeErr == nil && out.BaseToken != nil && *out.BaseToken != "" && out.Bound != nil {
			if out.BindingError != nil || !*out.Bound || apiErr != nil {
				return r.OutPartialFailure(appBaseCreateOutput{appBaseCreateResult: out, APIError: appBasePartialAPIError(apiErr)}, nil)
			}
			r.OutFormat(out, nil, func(w io.Writer) {
				fmt.Fprintf(w, "Base %s table=%s bound=%t\n%s\n", *out.BaseToken, appBaseString(out.DefaultTableID), *out.Bound, appBaseString(out.URL))
			})
			return nil
		}
		if apiErr == nil {
			apiErr = decodeErr
			if apiErr == nil {
				apiErr = appBaseResponseError("base_token or bound is missing")
			}
		}
		return appBaseUnknownWrite(apiErr, appBaseCreateRecovery(out))
	},
}

func appBasePartialAPIError(err error) error {
	if err != nil {
		return appBaseUnknownWrite(err, "review the returned outcome before another write; do not replay committed work")
	}
	return nil
}

func appBaseCreateBody(r *common.RuntimeContext) appBaseCreateRequest {
	out := appBaseCreateRequest{}
	if r.Changed("name") {
		name := r.Str("name")
		out.Name = &name
	}
	return out
}
func appBaseCreateRecovery(out appBaseCreateResult) string {
	if out.BaseToken != nil {
		return fmt.Sprintf("the Base may already exist (base_token=%s, default_table_id=%s); verify its state before binding it; do not create it again", *out.BaseToken, appBaseString(out.DefaultTableID))
	}
	return "the creation outcome is unknown; verify whether a Base was created before making another create request"
}
func appBaseUnknownWrite(err error, hint string) error {
	if p, ok := errs.ProblemOf(err); ok {
		p.Retryable = false
		// Clear any transport-provided retry delay without replacing its typed
		// classification, upstream code, log ID or cause.
		var network *errs.NetworkError
		if errors.As(err, &network) {
			network.RetryAfterSeconds = 0
		}
		var api *errs.APIError
		if errors.As(err, &api) {
			api.RetryAfterSeconds = 0
		}
		switch p.Category {
		case errs.CategoryAuthentication, errs.CategoryAuthorization, errs.CategoryValidation, errs.CategoryConfig, errs.CategoryPolicy:
			return err
		}
		p.Hint = hint
	}
	return err
}

var AppsDBBaseBind = common.Shortcut{
	Service: appsService, Command: "+db-base-bind", Description: "Bind a specified set of Base tables to an app", Risk: "high-risk-write",
	Scopes: []string{"spark:app:write"}, AuthTypes: []string{"user"}, HasFormat: true,
	Flags:    []common.Flag{{Name: "app-id", Desc: "Miaoda application ID", Required: true}, {Name: "base-token", Desc: "Target Base token", Required: true}, {Name: "table-ids", Type: "string_slice", Desc: "Table IDs to add; comma-separated or repeated, 1-1000 IDs", Required: true}},
	Validate: func(_ context.Context, r *common.RuntimeContext) error { return validateAppBaseTables(r, false) },
	DryRun: func(_ context.Context, r *common.RuntimeContext) *common.DryRunAPI {
		return common.NewDryRunAPI().POST(appDBBasePath(r.Str("app-id"), "bind")).Body(appBaseChangeBody(r, false))
	},
	Execute: func(_ context.Context, r *common.RuntimeContext) error { return executeAppBaseChange(r, false) },
}
var AppsDBBaseUnbind = common.Shortcut{
	Service: appsService, Command: "+db-base-unbind", Description: "Remove selected table bindings or an entire Base binding from an app", Risk: "high-risk-write",
	Scopes: []string{"spark:app:write"}, AuthTypes: []string{"user"}, HasFormat: true,
	Flags:    []common.Flag{{Name: "app-id", Desc: "Miaoda application ID", Required: true}, {Name: "base-token", Desc: "Target Base token", Required: true}, {Name: "table-ids", Type: "string_slice", Desc: "Table IDs to remove; mutually exclusive with --whole-base"}, {Name: "whole-base", Type: "bool", Desc: "Remove the complete Base binding; mutually exclusive with --table-ids"}},
	Validate: func(_ context.Context, r *common.RuntimeContext) error { return validateAppBaseTables(r, true) },
	DryRun: func(_ context.Context, r *common.RuntimeContext) *common.DryRunAPI {
		return common.NewDryRunAPI().POST(appDBBasePath(r.Str("app-id"), "unbind")).Body(appBaseChangeBody(r, true))
	},
	Execute: func(_ context.Context, r *common.RuntimeContext) error { return executeAppBaseChange(r, true) },
}

func appBaseChangeBody(r *common.RuntimeContext, unbind bool) appBaseChangeRequest {
	body := appBaseChangeRequest{BaseToken: r.Str("base-token")}
	if unbind && r.Bool("whole-base") {
		body.RemoveWholeBase = true
	} else {
		body.TableIDs = r.StrSlice("table-ids")
	}
	return body
}
func executeAppBaseChange(r *common.RuntimeContext, unbind bool) error {
	action := "bind"
	if unbind {
		action = "unbind"
	}
	appID := r.Str("app-id")
	request := appBaseChangeBody(r, unbind)
	data, apiErr := r.CallAPITyped("POST", appDBBasePath(appID, action), nil, request)
	// An API error can accompany a valid binding result.
	result, parseErr := decodeAppBaseChangeResult(data)
	if parseErr != nil {
		if apiErr != nil {
			parseErr = apiErr
		}
		lookup := recovery.InlineCode("lark-cli apps +db-base-list --app-id " + recovery.ShellQuote(appID))
		return appBaseUnknownWrite(parseErr, "the binding outcome is unknown; check it with "+lookup+" before issuing another write")
	}
	out := appBaseChangeOutput{AppID: appID, BaseToken: request.BaseToken, TableIDs: request.TableIDs, RemoveWholeBase: request.RemoveWholeBase, Result: result}
	if result.Error != nil || apiErr != nil {
		out.APIError = appBasePartialAPIError(apiErr)
		return r.OutPartialFailure(out, nil)
	}
	r.OutFormat(out, nil, func(w io.Writer) {
		fmt.Fprintf(w, "app=%s Base=%s tables=%v whole_base=%t changed=%t\n", out.AppID, out.BaseToken, out.TableIDs, out.RemoveWholeBase, *out.Result.Changed)
	})
	return nil
}

func decodeAppBaseChangeResult(data map[string]any) (appBaseBindingResult, error) {
	var response appBaseChangeResponse
	if err := decodeAppBaseData(data, &response); err != nil {
		return appBaseBindingResult{}, err
	}
	result := response.Result
	if result == nil || result.Changed == nil {
		return appBaseBindingResult{}, appBaseResponseError("result.changed is missing or null")
	}
	if err := validateAppBaseError(result.Error); err != nil {
		return appBaseBindingResult{}, err
	}
	return *result, nil
}

type appBaseSQLContextKey struct{}

var AppsDBBaseExecute = common.Shortcut{
	Service: appsService, Command: "+db-base-execute", Description: "Execute SQL against an app's bound Base tables as the current user", Risk: "high-risk-write",
	Scopes: []string{"spark:app:write"}, AuthTypes: []string{"user"}, HasFormat: true,
	Flags: []common.Flag{{Name: "app-id", Desc: "Miaoda application ID", Required: true}, {Name: "sql", Desc: "SQL text, or - to read stdin; mutually exclusive with --file", Input: []string{common.Stdin}}, {Name: "file", Desc: "SQL input file; mutually exclusive with --sql"}},
	Validate: func(ctx context.Context, r *common.RuntimeContext) error {
		if err := validateAppBaseApp(r, 256); err != nil {
			return err
		}
		if r.Changed("sql") && r.Changed("file") {
			return appsValidationParamError("--file", "--file and --sql are mutually exclusive")
		}
		sql, err := resolveExecuteSQL(r)
		if err != nil {
			return appsValidationParamError("--file", "cannot read SQL file: %v", err).WithCause(err)
		}
		if strings.TrimSpace(sql) == "" || len(sql) > appBaseSQLMaxSize {
			return appsValidationParamError("--sql", "provide non-empty SQL up to 1048576 bytes using --sql or --file")
		}
		// Use the validated bytes for both preview and execution. Keep file
		// contents out of command flags and avoid opening the file twice.
		r.Cmd.SetContext(context.WithValue(ctx, appBaseSQLContextKey{}, appBaseSQLRequest{SQL: sql}))
		return nil
	},
	DryRun: func(_ context.Context, r *common.RuntimeContext) *common.DryRunAPI {
		request := r.Cmd.Context().Value(appBaseSQLContextKey{}).(appBaseSQLRequest)
		return common.NewDryRunAPI().POST(appDBBasePath(r.Str("app-id"), "sql")).Body(request)
	},
	Execute: func(_ context.Context, r *common.RuntimeContext) error {
		request := r.Cmd.Context().Value(appBaseSQLContextKey{}).(appBaseSQLRequest)
		data, apiErr := r.CallAPITyped("POST", appDBBasePath(r.Str("app-id"), "sql"), nil, request)
		var out appBaseSQLResult
		parseErr := decodeAppBaseData(data, &out)
		if parseErr == nil {
			parseErr = validateAppBaseSQLResult(&out)
		}
		if parseErr != nil {
			if apiErr != nil {
				parseErr = apiErr
			}
			return appBaseUnknownWrite(parseErr, "the SQL outcome could not be verified; inspect its effects before issuing another write; do not replay the SQL batch")
		}
		partial := out.Error != nil
		for _, result := range *out.Results {
			partial = partial || result.Error != nil
		}
		if partial || (apiErr != nil && len(*out.Results) > 0) {
			return r.OutPartialFailure(appBaseSQLOutput{appBaseSQLResult: out, APIError: appBasePartialAPIError(apiErr)}, nil)
		}
		if apiErr != nil {
			return appBaseUnknownWrite(apiErr, "the SQL outcome is unknown; inspect its effects before issuing another write; do not replay the SQL batch")
		}
		r.OutFormat(out, nil, func(w io.Writer) {
			for i, result := range *out.Results {
				fmt.Fprintf(w, "%d %s", i, *result.StatementType)
				if result.AffectedRows != nil {
					fmt.Fprintf(w, " affected_rows=%d", *result.AffectedRows)
				}
				if result.RecordCount != nil {
					fmt.Fprintf(w, " record_count=%d", *result.RecordCount)
				}
				fmt.Fprintf(w, "\n%s\n", *result.Data)
			}
		})
		return nil
	},
}

func validateAppBaseSQLResult(out *appBaseSQLResult) error {
	if out.Results == nil {
		return appBaseResponseError("results is missing or null")
	}
	for _, result := range *out.Results {
		if result.StatementType == nil || result.Data == nil {
			return appBaseResponseError("statement requires statement_type and data")
		}
		if err := validateAppBaseError(result.Error); err != nil {
			return err
		}
	}
	if (out.Error == nil) != (out.ErrorStatementIndex == nil) {
		return appBaseResponseError("statement failure requires error and error_statement_index")
	}
	if out.ErrorStatementIndex != nil && int64(*out.ErrorStatementIndex) != int64(len(*out.Results)) {
		return appBaseResponseError("error_statement_index does not follow the committed result prefix")
	}
	return validateAppBaseError(out.Error)
}
func appBaseString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
