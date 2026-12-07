// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package apps

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/larksuite/cli/errs"
	"github.com/larksuite/cli/internal/validate"
	"github.com/larksuite/cli/shortcuts/common"
)

// featureEnableMaxWait is a variable only so tests can shorten it; production
// always uses featureEnableWaitLimit.
var featureEnableMaxWait = featureEnableWaitLimit

type appFeatureSelectionKey struct{}

// AppsFeatureEnable submits app business features as one enable operation and
// reports the committed switches. The request body carries only the idempotent
// key, which also names the operation for later queries. It never edits local files, splits an
// existing database, restarts local processes, pushes code, or publishes.
var AppsFeatureEnable = common.Shortcut{
	Service:     appsService,
	Command:     "+feature-enable",
	Description: "Enable one or more app business features on the server",
	Risk:        "write",
	// Resuming and waiting read the operation through the features endpoint,
	// so the command declares both scopes; the enable endpoint itself only
	// needs spark:app:write.
	Scopes:    []string{"spark:app:read", "spark:app:write"},
	AuthTypes: []string{"user"},
	HasFormat: true,
	Flags: []common.Flag{
		{Name: "feature", Type: "string_array", Desc: "feature names returned by +features (comma-separated for multiple names, or repeat --feature)", Required: true},
		{Name: "app-id", Desc: "app ID", Required: true},
		{Name: "idempotent-key", Desc: "UUID of an earlier attempt to resume the same request (default: a new UUID)"},
	},
	Validate: func(ctx context.Context, rctx *common.RuntimeContext) error {
		names, err := parseFeatureEnableNames(rctx.StrArray("feature"))
		if err != nil {
			return err
		}
		seen := make(map[string]bool, len(names))
		for _, name := range names {
			if name == "" || strings.TrimSpace(name) != name || name == "." || strings.ContainsAny(name, ",/\\") {
				return appsValidationParamError("--feature", "pass feature names from +features without empty items or surrounding whitespace")
			}
			if err := validate.ResourceName(name, "--feature"); err != nil {
				return appsValidationParamError("--feature", "%s", err)
			}
			if seen[name] {
				return appsValidationParamError("--feature", "feature name %q is repeated", name)
			}
			seen[name] = true
		}
		appID := strings.TrimSpace(rctx.Str("app-id"))
		if appID == "" {
			return appsValidationParamError("--app-id", "--app-id is required")
		}
		if err := validateRealAppID(appID); err != nil {
			return err
		}
		if err := validateIdempotentKeyFlag(rctx); err != nil {
			return err
		}
		rctx.Cmd.SetContext(context.WithValue(ctx, appFeatureSelectionKey{}, strings.Join(names, ",")))
		return nil
	},
	DryRun: func(_ context.Context, rctx *common.RuntimeContext) *common.DryRunAPI {
		appID := strings.TrimSpace(rctx.Str("app-id"))
		key := canonicalIdempotentKey(rctx.Str("idempotent-key"))
		dr := common.NewDryRunAPI().Desc("Submit the requested app features in one enable operation")
		if key == "" {
			key = "<generated at execution time>"
		} else {
			dr.GET(appFeaturesPath(appID)).
				Desc("Check whether this idempotent_key is still available; the same-key POST validates the requested feature before following its operation").
				Params(map[string]any{"operation_ref": key})
		}
		return dr.
			POST(appFeatureEnablePath(appID, rctx.Cmd.Context().Value(appFeatureSelectionKey{}).(string))).
			Desc("Submit the enable; network failures replay the same idempotent_key").
			Body(map[string]any{"idempotent_key": key}).
			Set("wait", fmt.Sprintf("only when the server answers operation.state=running: poll GET %s?operation_ref=<idempotent_key> for at most %s", appFeaturesPath(appID), featureEnableWaitLimit))
	},
	Execute: func(_ context.Context, rctx *common.RuntimeContext) error {
		feature := rctx.Cmd.Context().Value(appFeatureSelectionKey{}).(string)
		return runFeatureEnable(rctx, strings.TrimSpace(rctx.Str("app-id")), feature, resolveIdempotentKey(rctx), rctx.Changed("idempotent-key"))
	},
}

func parseFeatureEnableNames(values []string) ([]string, error) {
	if len(values) == 0 || (len(values) == 1 && values[0] == "") {
		return nil, appsValidationParamError("--feature", "pass at least one feature name from +features")
	}
	var names []string
	for _, raw := range values {
		if raw == "" || strings.ContainsAny(raw, "\r\n") {
			return nil, appsValidationParamError("--feature", "pass a non-empty, single-line value for each --feature")
		}
		fields, err := csv.NewReader(strings.NewReader(raw)).Read()
		if err != nil {
			return nil, appsValidationParamError("--feature", "invalid feature list: %v", err).WithCause(err)
		}
		names = append(names, fields...)
	}
	return names, nil
}

// featureEnableOutput is the success payload: the enabled features plus
// the key that identifies this request and the local steps still required.
type featureEnableOutput struct {
	AppID         string               `json:"app_id"`
	Features      []appFeatureStatus   `json:"features"`
	Operation     *appFeatureOperation `json:"operation,omitempty"`
	IdempotentKey string               `json:"idempotent_key"`
	NextSteps     []string             `json:"next_steps"`
}

// runFeatureEnable performs one logical enable. resume is true when the caller
// passed --idempotent-key: the key is checked first, then the same-key POST
// validates the requested feature. A GET operation has no feature identity,
// regardless of the names or number of features in its accompanying list.
func runFeatureEnable(rctx *common.RuntimeContext, appID, feature, key string, resume bool) error {
	if resume {
		err := checkFeatureOperationKey(rctx.Ctx(), rctx, appID, feature, key)
		if err != nil {
			if confirmFeatureAPIMissing(rctx, appID, err) {
				return explainFeatureAPIMissing(err, appID, feature)
			}
			return err
		}
	}

	body := map[string]any{"idempotent_key": key}
	data, attempts, err := callWithIdempotentReplayAttempts(rctx.Ctx(), rctx, "POST", appFeatureEnablePath(appID, feature), nil, body)
	if err != nil {
		if confirmFeatureAPIMissing(rctx, appID, err) {
			return explainFeatureAPIMissing(err, appID, feature)
		}
		// Neither a conflict nor an invalid POST answer verifies which feature
		// owns the key. A GET cannot supply that identity, so it cannot turn
		// either failure into a successful enable.
		if isInvalidFeatureResponse(err) {
			return withUnverifiedAnswerHint(err, appID, feature, key)
		}
		// A rate limit says only that this request did nothing. After a
		// network replay, or on a resume, the key may already name an
		// operation. Only the server's explicit "not kept" answer allows
		// advice to drop it; a GET operation cannot verify its feature.
		if featureStudioCode(problemCode(err)) == featureCodeRateLimited && (resume || attempts > 1) {
			readErr := checkFeatureOperationKey(rctx.Ctx(), rctx, appID, feature, key)
			if readErr == nil || !isFeatureKeyNotKept(readErr) {
				return explainRateLimitedKeptKey(err, appID, feature, key)
			}
		}
		return setFeatureRecoveryHint(err, appID, feature, key)
	}
	result, err := parseFeatureEnableResult(data, feature)
	if err == nil {
		err = checkEnableOperationIdentity(result.AppID, result.Operation, appID, key)
	}
	if err != nil {
		return withUnverifiedAnswerHint(err, appID, feature, key)
	}

	if result.Operation != nil && result.Operation.State == "running" {
		result, err = waitFeatureOperation(rctx, appID, feature, key)
		if err != nil {
			return err
		}
	}
	return finishFeatureEnable(rctx, result, feature, key)
}

func problemCode(err error) int {
	if p, ok := errs.ProblemOf(err); ok {
		return p.Code
	}
	return 0
}

// checkFeatureOperationKey checks the requested app and key against the read
// response. Its operation has no feature identity and cannot be projected as
// an enable result; only a matching POST can establish ownership.
func checkFeatureOperationKey(ctx context.Context, rctx *common.RuntimeContext, appID, feature, key string) error {
	data, err := callWithIdempotentReplay(ctx, rctx, "GET", appFeaturesPath(appID), map[string]any{"operation_ref": key}, nil)
	if err != nil {
		return setKeptOperationReadHint(err, appID, feature, key)
	}
	current, err := parseFeaturesResult(data)
	if err != nil {
		return err
	}
	if _, err := selectEnableFeatures(current.Features, feature); err != nil {
		return err
	}
	return checkEnableOperationIdentity(current.AppID, current.Operation, appID, key)
}

// setKeptOperationReadHint replaces the hint of a failed kept-operation read.
// The message stays as the server or transport reported it. Only the server's
// explicit operation_unavailable answer (40915, or 40913 led by that reason)
// says the key is not kept, so only it may point to a new attempt; any other
// failure leaves the operation's outcome unknown and keeps the caller on the
// same key. Authentication, authorization and local validation failures keep
// their own guidance, as in setFeatureRecoveryHint.
func setKeptOperationReadHint(err error, appID, feature, key string) error {
	p, ok := errs.ProblemOf(err)
	if !ok {
		return err
	}
	if authErr, ok := featureAuthFailure(err); ok {
		return withFeatureAuthRecovery(authErr)
	}
	switch p.Category {
	case errs.CategoryAuthorization, errs.CategoryConfig, errs.CategoryValidation, errs.CategoryPolicy:
		return err
	}
	if explainFeatureKeyNotKept(err, appID, feature, key) {
		return err
	}
	if featureStudioCode(p.Code) == featureCodeKeyConflict {
		switch {
		case strings.Contains(p.Message, featureReasonOperationUnavailable):
			p.Subtype = errs.SubtypeConflict
			p.Hint = featureKeyNotKeptHint(appID, feature, key)
			return err
		case !strings.Contains(p.Message, featureReasonOperationInProgress):
			// Without the in-progress reason (including the gateway's fixed
			// label) the same key may never be answered differently, so the
			// hint must not send the caller round the same request again.
			p.Subtype = errs.SubtypeConflict
			p.Hint = featureConflictHint(appID, feature, key)
			return err
		}
	}
	p.Hint = fmt.Sprintf("reading the operation of idempotent_key=%s failed, so its outcome is unknown; retry %s with the same key, or check it with `%s`; do not start a new request with another key while it is unknown", key, featureEnableCommand(appID, feature, key), featureQueryCommand(appID, key))
	return err
}

func checkEnableOperationIdentity(gotApp string, op *appFeatureOperation, appID, key string) error {
	if gotApp != appID {
		return featureResponseError("app_id %q does not match the requested app %q", gotApp, appID)
	}
	if op != nil && op.Ref != key {
		return featureResponseError("operation.ref %q does not match idempotent_key %q", op.Ref, key)
	}
	return nil
}

// withUnverifiedAnswerHint keeps an invalid-response classification but tells
// the caller the request itself may have been applied, so the key stays the
// way to find out and to resume.
func withUnverifiedAnswerHint(err error, appID, feature, key string) error {
	if p, ok := errs.ProblemOf(err); ok {
		p.Hint = fmt.Sprintf("the enable request was sent but its answer could not be verified (idempotent_key=%s); check the state with `%s`; to resume the same request run %s; do not start a new request with another key until the state is known", key, featureQueryCommand(appID, key), featureEnableCommand(appID, feature, key))
	}
	return err
}

// waitFeatureOperation polls the read-only features endpoint while the server
// reports the operation as running. It never re-sends the write; stopping
// early leaves the server-side operation untouched. The wait limit covers the
// polls themselves: every read and its network replays run under the wait
// deadline, and an answer that arrives after it is not used, so a slow read
// cannot stretch the wait past the limit.
func waitFeatureOperation(rctx *common.RuntimeContext, appID, feature, key string) (*appFeatureEnableResult, error) {
	waitCtx, cancel := context.WithTimeout(rctx.Ctx(), featureEnableMaxWait)
	defer cancel()
	fmt.Fprintf(rctx.IO().ErrOut, "-> %s enable is running (idempotent_key=%s); waiting up to %s\n", feature, key, featureEnableMaxWait)
	params := map[string]any{"operation_ref": key}
	for {
		select {
		case <-waitCtx.Done():
			return nil, featureWaitStoppedError(waitCtx.Err(), appID, feature, key)
		case <-time.After(featureEnablePollInterval):
		}
		data, err := callWithIdempotentReplay(waitCtx, rctx, "GET", appFeaturesPath(appID), params, nil)
		if waitCtx.Err() != nil {
			return nil, featureWaitStoppedError(waitCtx.Err(), appID, feature, key)
		}
		if err != nil {
			// The operation is already running on the server, so a failed
			// read leaves its outcome unknown rather than rejecting a request.
			return nil, setKeptOperationReadHint(err, appID, feature, key)
		}
		res, err := parseFeaturesResult(data)
		if err != nil {
			return nil, withUnverifiedAnswerHint(err, appID, feature, key)
		}
		targets, err := selectEnableFeatures(res.Features, feature)
		if err != nil {
			return nil, withUnverifiedAnswerHint(err, appID, feature, key)
		}
		op := res.Operation
		if op == nil {
			return nil, errs.NewAPIError(errs.SubtypeUnknown, "operation %s is no longer reported for app %s; its result is unknown", key, appID).
				WithHint("check the current state with `lark-cli apps +features --app-id %s`; do not assume the enable succeeded or was rolled back", appID)
		}
		if err := checkEnableOperationIdentity(res.AppID, op, appID, key); err != nil {
			return nil, withUnverifiedAnswerHint(err, appID, feature, key)
		}
		if op.State == "running" {
			continue
		}
		return &appFeatureEnableResult{AppID: res.AppID, Features: targets, Operation: op}, nil
	}
}

func featureWaitStoppedError(cause error, appID, feature, key string) error {
	query := featureQueryCommand(appID, key)
	resume := featureEnableCommand(appID, feature, key)
	if errors.Is(cause, context.DeadlineExceeded) {
		return errs.NewNetworkError(errs.SubtypeNetworkTimeout,
			"%s enable (idempotent_key=%s) is still running after %s; its result is not known yet", feature, key, featureEnableMaxWait).
			WithHint("the operation was not cancelled or rolled back; check it with `%s`, or resume waiting with %s", query, resume).
			WithCause(cause)
	}
	return errs.NewNetworkError(errs.SubtypeNetworkTransport,
		"stopped waiting for %s enable (idempotent_key=%s): %v", feature, key, cause).
		WithHint("the server-side operation was not cancelled or rolled back; check it with `%s`", query).
		WithCause(cause)
}

func finishFeatureEnable(rctx *common.RuntimeContext, result *appFeatureEnableResult, feature, key string) error {
	appID, op := result.AppID, result.Operation
	if op != nil {
		query := featureQueryCommand(appID, key)
		reason := reasonOrUnknown(op.ErrorReason)
		switch op.State {
		case "failed":
			e := errs.NewAPIError(errs.SubtypeUnknown, "%s enable failed for app %s: %s", feature, appID, reason)
			if op.Retryable != nil && *op.Retryable {
				return e.WithRetryable().WithHint("the feature was not committed (idempotent_key=%s); resume the same request with %s", key, featureEnableCommand(appID, feature, key))
			}
			return e.WithHint("the feature was not committed (idempotent_key=%s); check the state with `%s`", key, query)
		case "unknown":
			return errs.NewAPIError(errs.SubtypeUnknown, "%s enable result is unknown for app %s: %s", feature, appID, reason).
				WithHint("the resource request outcome is unknown (idempotent_key=%s); check it with `%s`; do not start a new request with another key while it is unknown", key, query)
		case "conflicted":
			return errs.NewAPIError(errs.SubtypeConflict, "%s enable conflicted with a newer change for app %s: %s", feature, appID, reason).
				WithHint("the app's features changed concurrently (idempotent_key=%s); review `lark-cli apps +features --app-id %s` and decide again; nothing was overwritten", key, appID)
		}
	}
	out := &featureEnableOutput{
		AppID:         appID,
		Features:      result.Features,
		Operation:     op,
		IdempotentKey: key,
		NextSteps:     []string{},
	}
	for _, status := range result.Features {
		if !status.Enabled {
			return withUnverifiedAnswerHint(featureResponseError("the enable answered success but feature %s is not enabled", status.Name), appID, feature, key)
		}
		out.NextSteps = append(out.NextSteps, featureEnableNextSteps(appID, status.Name)...)
	}
	rctx.OutFormat(out, nil, func(w io.Writer) {
		fmt.Fprintf(w, "✓ %s enabled on the server for %s\n", feature, appID)
		if len(out.NextSteps) == 0 {
			return
		}
		fmt.Fprintln(w, "Next:")
		for _, step := range out.NextSteps {
			fmt.Fprintf(w, "  - %s\n", step)
		}
	})
	return nil
}

// envKeyMiaodaAuthnCode carries the credential the Miaoda sandbox build of
// lark-cli authenticates with. Every Miaoda sandbox has it and a local install
// does not, which makes it the marker for where this command runs.
const envKeyMiaodaAuthnCode = "MIAODA_AUTHN_CODE"

func inMiaodaSandbox() bool {
	return strings.TrimSpace(os.Getenv(envKeyMiaodaAuthnCode)) != ""
}

// featureEnableNextSteps keeps Base workflow guidance in its skill. For
// PostgreSQL, in a Miaoda sandbox the platform applies the new database to the app, and the
// sandbox build has no +env-pull. Locally the commit alone never makes a
// running process use the database, and an enabled switch does not mean a dev
// database exists for local development: +env-pull reports that through the
// env API.
func featureEnableNextSteps(appID, feature string) []string {
	if feature == featureBase {
		return []string{"for Base setup and development, read lark-apps/references/lark-apps-db-base.md"}
	}
	if feature != featurePG {
		return []string{}
	}
	if inMiaodaSandbox() {
		return []string{
			"in a Miaoda sandbox the platform applies the new database settings to the app by itself; nothing needs to be pulled or restarted by hand",
			"wait a moment, then verify one real database read/write; if the database is not reachable yet, wait a little and try again before reporting a problem",
		}
	}
	return []string{
		fmt.Sprintf("in the local project run `lark-cli apps +env-pull --app-id %s`", appID),
		"restart the whole local dev process yourself (stop it, then `npm run dev`) so the new database settings are loaded; nothing restarts it automatically",
		fmt.Sprintf("if +env-pull reports the app has no dev database environment, do not use the online database locally; creating dev splits the existing database and is irreversible, so only after the user confirms, preview `lark-cli apps +db-env-create --app-id %s --environment dev --dry-run`", appID),
		"verify one real database read/write before reporting the database as ready",
	}
}

func reasonOrUnknown(reason string) string {
	if strings.TrimSpace(reason) == "" {
		return "no reason given"
	}
	return reason
}
