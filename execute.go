package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type execution struct {
	pluginapi.ExecutorRequest
	HostCallbackID string `json:"host_callback_id"`
	StreamID       string `json:"stream_id"`
}
type hostRequest struct {
	pluginapi.HostModelExecutionRequest
	HostCallbackID string `json:"host_callback_id"`
}
type streamOutput struct {
	ID      string    `json:"stream_id"`
	Payload []byte    `json:"payload,omitempty"`
	Error   string    `json:"error,omitempty"`
	Detail  *rpcError `json:"error_detail,omitempty"`
}

func (a *application) execute(raw []byte, stream bool) (any, error) {
	var req execution
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	model := metaString(req.Metadata, requestedModelKey)
	if model == "" {
		model = strings.TrimSpace(req.Model)
	}
	scope := caller(req.Metadata)
	s := a.state.Load()
	if s == nil || !s.allows(scope, model) {
		return nil, rpcFailure(403, "model_access_denied", "This API key cannot call this combo.")
	}
	c, found := s.byName[strings.ToLower(model)]
	if !found || !c.Enabled {
		return nil, rpcFailure(403, "model_access_denied", "This API key cannot call this combo.")
	}
	if (req.SourceFormat != openAI && req.SourceFormat != responses) || req.HostCallbackID == "" {
		return nil, rpcFailure(400, "unsupported", "Combo Access supports OpenAI Chat Completions and Responses requests.")
	}
	payload := req.Payload
	if len(payload) == 0 {
		payload = req.OriginalRequest
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(payload, &body); err != nil || body == nil {
		return nil, rpcFailure(400, "invalid_request", "Expected a JSON model request.")
	}
	plan := s.plans[c.ID]
	if len(plan) != 0 {
		// A failed lookup does not prove a model is gone. Let CPA try the
		// saved plan in that case, with the original provider pins intact.
		if available, err := a.modelAvailability(req.HostCallbackID); err == nil {
			plan = available.filter(plan)
		}
	}
	if len(plan) == 0 {
		return nil, rpcFailure(503, "empty_combo", "This combo has no available models. Check which providers and child combos are enabled.")
	}
	build := func(target candidate) hostRequest {
		body["model"], _ = json.Marshal(target.Model)
		data, _ := json.Marshal(body)
		// The authenticated scope is carried by CPA. Do not forward downstream client authorization.
		headers := req.Headers.Clone()
		headers.Del("Authorization")
		headers.Del("X-Api-Key")
		headers.Del("X-Goog-Api-Key")
		headers.Del("Cookie")
		query := req.Query
		if len(query) > 0 {
			query = make(map[string][]string, len(req.Query))
			for k, v := range req.Query {
				if k != "key" && k != "auth_token" && k != "api_key" {
					query[k] = v
				}
			}
		}
		return hostRequest{HostModelExecutionRequest: pluginapi.HostModelExecutionRequest{EntryProtocol: req.SourceFormat, ExitProtocol: req.SourceFormat, Model: target.Model, ForcedProvider: target.Provider, Body: data, Stream: stream, Headers: headers, Query: query, CallerScope: scope}, HostCallbackID: req.HostCallbackID}
	}
	if !stream {
		var response pluginapi.HostModelExecutionResponse
		err := a.tryCandidates(req.HostCallbackID, c.Name, req.SourceFormat, plan, func(_ context.Context, target candidate, _ func([]byte) error, attempt *attemptObservation) error {
			response = pluginapi.HostModelExecutionResponse{}
			if err := a.call(pluginabi.MethodHostModelExecute, build(target), &response); err != nil {
				return classifyHostQuotaError(err, attempt)
			}
			if response.StatusCode < 200 || response.StatusCode >= 300 {
				return classifyHostQuotaError(statusFailure(response.StatusCode), attempt)
			}
			if len(response.Body) == 0 {
				return rpcFailure(502, "empty_response", "The upstream returned an empty response.")
			}
			return nil
		}, nil)
		if err != nil {
			return nil, err
		}
		return pluginapi.ExecutorResponse{Payload: response.Body, Headers: response.Headers}, nil
	}
	if req.StreamID == "" {
		return nil, rpcFailure(500, "stream_unavailable", "CPA did not create a combo output stream.")
	}
	a.streamMu.Lock()
	if a.draining {
		a.streamMu.Unlock()
		return nil, statusFailure(503)
	}
	a.streams.Add(1)
	a.streamMu.Unlock()
	go func() {
		defer a.streams.Done()
		err := a.tryCandidates(req.HostCallbackID, c.Name, req.SourceFormat, plan, func(ctx context.Context, target candidate, emit func([]byte) error, observation *attemptObservation) error {
			return a.streamCandidate(ctx, build(target), emit, observation)
		}, func(payload []byte) error {
			return a.call(pluginabi.MethodHostStreamEmit, streamOutput{ID: req.StreamID, Payload: payload}, nil)
		})
		close := streamOutput{ID: req.StreamID}
		if err != nil {
			close.Error = err.Error()
			_ = errors.As(err, &close.Detail)
		}
		_ = a.call(pluginabi.MethodHostStreamClose, close, nil)
	}()
	return map[string]any{"headers": http.Header{"Content-Type": {"text/event-stream"}}}, nil
}

const (
	preferredRetryDelay        = 250 * time.Millisecond
	preferredRetryMinRemaining = 10 * time.Second
)

func (a *application) tryCandidates(callbackID, name, protocol string, plan []candidate, run func(context.Context, candidate, func([]byte) error, *attemptObservation) error, emit func([]byte) error) error {
	var err error
	committed := false
	requestStart := time.Now()
	totalDispatches := 0
	attempt := attemptObservation{}
	var target candidate
	var index, dispatch int
	defer func() {
		if totalDispatches == 0 {
			return
		}
		fields := candidateLogFields(name, target, index, len(plan), dispatch, err, &attempt)
		fields["protocol"] = protocol
		fields["stream"] = emit != nil
		fields["dispatches"] = totalDispatches
		fields["total_ms"] = time.Since(requestStart).Milliseconds()
		if !attempt.firstOutput.IsZero() {
			fields["request_first_output_ms"] = attempt.firstOutput.Sub(requestStart).Milliseconds()
		}
		switch {
		case err == nil && emit != nil:
			fields["outcome"] = "ended_cleanly"
		case err == nil:
			fields["outcome"] = "succeeded"
		case committed:
			fields["outcome"] = "failed_after_commit"
		default:
			fields["outcome"] = "failed_before_output"
		}
		a.logRouting(callbackID, "request summary", fields)
	}()
	var send func([]byte) error
	if emit != nil {
		send = func(data []byte) error {
			if len(data) == 0 {
				return nil
			}
			committed = true
			return emit(data)
		}
	}
	for index, target = range plan {
		started := time.Now()
		hasBackup := index < len(plan)-1
		ctx := context.Background()
		cancel := func() {}
		if emit != nil && hasBackup {
			ctx, cancel = context.WithDeadline(ctx, started.Add(comboStartupTimeout))
		}
		runDispatch := func() {
			attempt = attemptObservation{started: time.Now(), stage: "execute"}
			totalDispatches++
			err = run(ctx, target, send, &attempt)
			attempt.elapsed = time.Since(attempt.started)
		}
		dispatch = 1
		runDispatch()
		if index == 0 && !committed && canRetryPreferred(ctx, err) && waitForPreferredRetry(ctx) {
			dispatch++
			a.logCandidate(callbackID, name, target, index, len(plan), dispatch, "retry", err, time.Since(started), &attempt)
			runDispatch()
		}
		if err == nil && emit != nil && !committed {
			err = emptyStream()
		}
		cancel()
		if err == nil {
			return nil
		}
		status := statusCode(err)
		if committed {
			return rpcFailure(status, "combo_stream_failed", "The model stopped before finishing. No further fallback was attempted.")
		}
		if !canTryNextCandidate(status) || !hasBackup {
			if hostHasNoCredentials(err) {
				return rpcFailure(status, "combo_no_usable_credentials", fmt.Sprintf("Combo %q did not complete: CPA has no usable credentials for the final model (attempt %d of %d).", name, index+1, len(plan)))
			}
			if status == http.StatusPaymentRequired {
				return rpcFailure(status, "combo_payment_required", fmt.Sprintf("Combo %q did not complete: the upstream provider requires payment or more credits (attempt %d of %d).", name, index+1, len(plan)))
			}
			return rpcFailure(status, "combo_failed", fmt.Sprintf("Combo %q did not complete (attempt %d of %d, HTTP %d).", name, index+1, len(plan), status))
		}
		a.logCandidate(callbackID, name, target, index, len(plan), dispatch, "fallback", err, time.Since(started), &attempt)
	}
	return rpcFailure(503, "empty_combo", "This combo has no available models.")
}

func canRetryPreferred(ctx context.Context, err error) bool {
	deadline, ok := ctx.Deadline()
	if !ok || time.Until(deadline) < preferredRetryMinRemaining || ctx.Err() != nil {
		return false
	}
	var detail *rpcError
	return errors.As(err, &detail) &&
		(detail.Code == "host_call_failed" || detail.Code == "upstream_failure") &&
		(detail.HTTPStatus == http.StatusBadGateway || detail.HTTPStatus == http.StatusServiceUnavailable)
}

func waitForPreferredRetry(ctx context.Context) bool {
	timer := time.NewTimer(preferredRetryDelay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return ctx.Err() == nil
	}
}

type attemptObservation struct {
	started, firstOutput        time.Time
	elapsed                     time.Duration
	stage, commitReason         string
	quota403, streamFailure     string
	openingChunks, openingBytes int
}

func (a *application) logCandidate(callbackID, combo string, target candidate, index, count, dispatch int, action string, err error, elapsed time.Duration, attempt *attemptObservation) {
	fields := candidateLogFields(combo, target, index, count, dispatch, err, attempt)
	fields["action"] = action
	fields["elapsed_ms"] = elapsed.Milliseconds()
	a.logRouting(callbackID, "candidate routing", fields)
}

func candidateLogFields(combo string, target candidate, index, count, dispatch int, err error, attempt *attemptObservation) map[string]any {
	status := statusCode(err)
	reason := "upstream_error"
	if err == nil {
		status, reason = http.StatusOK, "none"
	}
	switch status {
	case http.StatusPaymentRequired:
		reason = "payment_required"
	case http.StatusTooManyRequests:
		reason = "rate_limited"
	}
	var detail *rpcError
	if errors.As(err, &detail) {
		switch detail.Code {
		case "combo_startup_timeout", "combo_startup_busy", "empty_stream", "empty_response", "stream_unavailable", "upstream_stream_failed":
			reason = detail.Code
		}
	}
	if hostHasNoCredentials(err) {
		reason = "no_usable_credentials"
	}
	provider := target.Provider
	if provider == "" {
		provider = "auto"
	}
	fields := map[string]any{
		"combo": combo, "model": target.Model, "provider": provider,
		"candidate": index + 1, "candidate_count": count, "dispatch": dispatch,
		"status": status, "reason": reason, "attempt_ms": attempt.elapsed.Milliseconds(),
		"stage": attempt.stage, "opening_chunks": attempt.openingChunks, "opening_bytes": attempt.openingBytes,
	}
	if !attempt.firstOutput.IsZero() {
		fields["first_output_ms"] = attempt.firstOutput.Sub(attempt.started).Milliseconds()
	}
	if attempt.commitReason != "" {
		fields["commit"] = attempt.commitReason
	}
	if attempt.quota403 != "" {
		fields["upstream_status"] = http.StatusForbidden
		fields["quota_403"] = attempt.quota403
	}
	if attempt.streamFailure != "" {
		fields["stream_failure"] = attempt.streamFailure
	}
	return fields
}

// CPA flattens typed auth errors at the callback boundary. Match the host's
// credential selection prefix, not text inside a provider JSON error.
func hostHasNoCredentials(err error) bool {
	var detail *rpcError
	return errors.As(err, &detail) && detail.Code == "host_call_failed" &&
		detail.HTTPStatus == http.StatusServiceUnavailable &&
		(strings.HasPrefix(detail.Message, "auth_unavailable: no auth available") ||
			strings.HasPrefix(detail.Message, "auth_not_found: no auth available"))
}

func (a *application) logRouting(callbackID, event string, fields map[string]any) {
	// CPA adds the request ID but drops arbitrary structured fields from its
	// text log, so include the safe fields as JSON in the message itself.
	data, _ := json.Marshal(fields)
	_ = a.call(pluginabi.MethodHostLog, map[string]string{
		"host_callback_id": callbackID, "level": "info", "message": "combo-access: " + event + " " + string(data),
	}, nil)
}

// CPA adds insufficient_quota to generic client-facing 403s. Only inspect
// the original, nested upstream error carried by the model host callback.
func classifyHostQuotaError(err error, attempt *attemptObservation) error {
	var detail *rpcError
	if !errors.As(err, &detail) || detail.HTTPStatus != http.StatusForbidden {
		return err
	}
	// Log only a fixed classification, never the provider's code, type or body.
	attempt.quota403 = "no_usable_code"
	if detail.Code != "host_call_failed" || len(detail.Message) > 16<<10 {
		return err
	}
	var body struct {
		Error struct {
			Code string `json:"code"`
			Type string `json:"type"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(detail.Message), &body) != nil {
		return err
	}
	isQuota := func(value string) bool {
		switch value {
		case "insufficient_quota", "quota_exhausted", "insufficient_funds", "insufficient_credits", "credits_exhausted", "billing_hard_limit_reached", "authz_insufficient_balance":
			return true
		}
		return false
	}
	code, kind := strings.ToLower(body.Error.Code), strings.ToLower(body.Error.Type)
	// Do not override an explicit or unknown conflicting code/type. The
	// common generic categories don't contradict an explicit quota code.
	if isQuota(code) || isQuota(kind) {
		if (code == "" || isQuota(code)) &&
			(kind == "" || kind == "permission_error" || kind == "invalid_request_error" || isQuota(kind)) {
			attempt.quota403 = "confirmed_quota"
			return statusFailure(http.StatusPaymentRequired)
		}
		attempt.quota403 = "conflicting_code"
	} else if code != "" || (kind != "" && kind != "permission_error" && kind != "invalid_request_error") {
		attempt.quota403 = "unrecognized_code"
	}
	return err
}

func canTryNextCandidate(status int) bool {
	switch status {
	case http.StatusPaymentRequired, 429, 500, 502, 503, 504:
		return true
	}
	return false
}
func statusCode(err error) int {
	var detail *rpcError
	if errors.As(err, &detail) && detail.HTTPStatus >= 400 && detail.HTTPStatus <= 599 {
		return detail.HTTPStatus
	}
	return 500
}
func statusFailure(status int) error {
	if status < 400 || status > 599 {
		status = 502
	}
	return rpcFailure(status, "upstream_failure", http.StatusText(status))
}
