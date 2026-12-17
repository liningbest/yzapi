package gateway

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"

	"yzapi/internal/model"
)

// GatewayError is returned to clients in OpenAI or Anthropic error format.
type GatewayError struct {
	Status  int    `json:"-"`
	Type    string `json:"type"`
	Code    string `json:"code"`
	Message string `json:"message"`
	Param   string `json:"param,omitempty"`
}

func (e *GatewayError) Error() string { return e.Message }

func newErr(status int, code, msg string) *GatewayError {
	t := "invalid_request_error"
	switch {
	case status == 401:
		t = "authentication_error"
	case status == 403:
		t = "permission_error"
	case status == 404:
		t = "not_found_error"
	case status == 429:
		t = "rate_limit_error"
	case status >= 500:
		t = "api_error"
	}
	return &GatewayError{Status: status, Type: t, Code: code, Message: msg}
}

var (
	ErrUnauthorized           = newErr(401, "invalid_api_key", "Invalid or missing API key")
	ErrKeyDisabled            = newErr(401, "api_key_disabled", "API key is disabled")
	ErrKeyExpired             = newErr(401, "api_key_expired", "API key has expired")
	ErrKeyModelDenied         = newErr(403, "key_model_not_allowed", "This API key is not allowed to use this model")
	ErrRateLimited            = newErr(429, "rate_limited", "Requests per minute limit reached")
	ErrTokenRateLimited       = newErr(429, "token_rate_limited", "Tokens per minute limit reached")
	ErrUserDisabled           = newErr(403, "user_disabled", "User account is disabled")
	ErrUserExpired            = newErr(403, "user_expired", "User account has expired")
	ErrInsufficientBalance    = newErr(402, "insufficient_balance", "Account balance is exhausted")
	ErrBalanceUnavailable     = newErr(503, "balance_unavailable", "Prepaid balance ledger is temporarily unavailable")
	ErrWindow5hQuotaExceeded  = newErr(429, "window_5h_quota_exceeded", "5-hour spending limit reached")
	ErrWindow24hQuotaExceeded = newErr(429, "window_24h_quota_exceeded", "24-hour spending limit reached")
	ErrGroupDisabled          = newErr(403, "group_disabled", "User group is disabled")
	ErrModelNotFound          = newErr(404, "model_not_found", "The requested model does not exist")
	ErrModelNotAllowed        = newErr(403, "model_not_allowed", "Your group is not allowed to use this model")
	ErrQuotaExceeded          = newErr(429, "quota_exceeded", "Token quota for your group has been exhausted")
	ErrMoneyQuotaExceeded     = newErr(429, "money_quota_exceeded", "Monthly spending limit for your group has been reached")
	ErrUserQuotaExceeded      = newErr(429, "user_quota_exceeded", "Your monthly token quota has been exhausted")
	ErrUserMoneyQuotaExceeded = newErr(429, "user_money_quota_exceeded", "Your monthly spending limit has been reached")
	ErrUnpricedModel          = newErr(403, "model_unpriced", "This model has no price configured and a spending limit applies to you")
	ErrGatewayBusy            = newErr(429, "gateway_busy", "Gateway concurrency limit reached, request queue is full")
	ErrQueueTimeout           = newErr(429, "queue_timeout", "Request timed out while waiting in the gateway queue")
	ErrGroupBusy              = newErr(429, "group_rate_limited", "User group concurrency limit reached")
	ErrKeyBusy                = newErr(429, "key_rate_limited", "API key concurrency limit reached")
	ErrNoUpstream             = newErr(503, "no_available_upstream", "No healthy upstream account can serve this model")
	ErrEndpointNotFound       = newErr(404, "not_found", "not found")
	ErrBodyTooLarge           = newErr(413, "request_too_large", "Request body exceeds the configured limit")
	ErrBadJSON                = newErr(400, "invalid_json", "Request body is not valid JSON")
	ErrDuplicateJSONKey       = newErr(400, "duplicate_json_key", "Request body contains duplicate JSON keys")
	ErrRequestTimeout         = newErr(408, "request_timeout", "Timed out reading request body")
	ErrClientDisconnected     = newErr(499, "client_disconnected", "Client disconnected while reading request body")
	ErrContentBlocked         = newErr(400, "content_blocked", "Request blocked by content compliance policy")
	ErrConversionFailed       = newErr(400, "protocol_conversion_failed", "Request could not be converted to a protocol supported by the upstream")
	ErrMemoryBudget           = newErr(503, "gateway_overloaded", "Gateway request-body memory budget exhausted, try again later")
	ErrComplianceDown         = newErr(503, "compliance_unavailable", "Content compliance service is unavailable and the policy requires blocking")
)

func writeError(w http.ResponseWriter, anthropic bool, e *GatewayError) {
	if anthropic {
		writeErrorProto(w, model.ProtoAnthropicMessages, e)
	} else {
		writeErrorProto(w, model.ProtoOpenAIChat, e)
	}
}

// geminiStatus maps an HTTP status to the google.rpc.Code name Gemini clients expect.
func geminiStatus(status int) string {
	switch status {
	case 400, 413:
		return "INVALID_ARGUMENT"
	case 401:
		return "UNAUTHENTICATED"
	case 403:
		return "PERMISSION_DENIED"
	case 404:
		return "NOT_FOUND"
	case 429:
		return "RESOURCE_EXHAUSTED"
	case 503:
		return "UNAVAILABLE"
	}
	return "INTERNAL"
}

const publicUpstreamMessage = "Request failed. Check the request ID with the service operator before retrying."

var (
	errorIdentifier = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	errorFieldPath  = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*(?:\.[a-zA-Z0-9_]+|\[[0-9]+\])*$`)
)

// Rebuild the client envelope. Upstream messages, debug objects, request IDs
// and other arbitrary fields may contain operator or credential information.
func publicRejection(status int, raw []byte) *GatewayError {
	e := newErr(status, "upstream_rejected", publicUpstreamMessage)
	if status >= 500 {
		return e
	}
	e.Message = "The request was rejected. Check the request parameters."
	var body struct {
		Error struct{ Type, Code, Param string }
	}
	if json.Unmarshal(raw, &body) != nil {
		return e
	}
	detail := body.Error
	if errorIdentifier.MatchString(detail.Type) {
		e.Type = detail.Type
	}
	if errorIdentifier.MatchString(detail.Code) {
		e.Code = detail.Code
	}
	if len(detail.Param) <= 128 && errorFieldPath.MatchString(detail.Param) {
		e.Param = detail.Param
	}
	return e
}

// writeErrorProto writes e in the error shape of the client's wire protocol.
func writeErrorProto(w http.ResponseWriter, proto string, e *GatewayError) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(e.Status)
	detail := map[string]any{"message": e.Message}
	body := map[string]any{"error": detail}
	switch proto {
	case model.ProtoGemini:
		detail["code"], detail["status"] = e.Status, geminiStatus(e.Status)
	case model.ProtoAnthropicMessages:
		body["type"], detail["type"] = "error", e.Type
	default:
		detail["type"], detail["code"], detail["param"] = e.Type, e.Code, nil
	}
	if e.Param != "" {
		detail["param"] = e.Param
	}
	_ = json.NewEncoder(w).Encode(body)
}

var (
	reURL       = regexp.MustCompile(`https?://[^\s"'<>]+`)
	reBearerKey = regexp.MustCompile(`(?i)\b(bearer\s+)[A-Za-z0-9._\-]{8,}`)
	reSecretKey = regexp.MustCompile(`\bsk-[A-Za-z0-9_\-]{12,}\b`)
	reHostPort  = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}(?::\d{1,5})?\b`)
	reDialHost  = regexp.MustCompile(`(?i)\b(dial tcp|lookup)\s+[^\s:;]+(?::\d+)?`)
)

// sanitizeUpstreamError removes upstream URLs, hostnames, IPs, and secret-like
// tokens from error strings before returning them to external callers. Internal
// logs still keep the raw error for operators.
func sanitizeUpstreamError(msg string) string {
	if msg == "" {
		return msg
	}
	s := reURL.ReplaceAllString(msg, "[upstream]")
	s = reDialHost.ReplaceAllString(s, "$1 [upstream]")
	s = reHostPort.ReplaceAllString(s, "[redacted]")
	s = reBearerKey.ReplaceAllString(s, "${1}[redacted]")
	s = reSecretKey.ReplaceAllString(s, "[redacted]")
	return strings.TrimSpace(s)
}
