package modelrelay

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

// Class is the closed set of ways a model call fails (harness design 10.1, without
// process_exited, which only a child-process transport can produce).
type Class string

const (
	RateLimit       Class = "rate_limit"
	Overloaded      Class = "overloaded"
	ContextOverflow Class = "context_overflow"
	PayloadTooLarge Class = "payload_too_large"
	InvalidRequest  Class = "invalid_request"
	Auth            Class = "auth"
	ContentFilter   Class = "content_filter"
	Provider        Class = "provider"
	Timeout         Class = "timeout"
	Network         Class = "network"
	Protocol        Class = "protocol"
)

// Classes lists every class, for exhaustive tables.
func Classes() []Class {
	return []Class{RateLimit, Overloaded, ContextOverflow, PayloadTooLarge, InvalidRequest, Auth,
		ContentFilter, Provider, Timeout, Network, Protocol}
}

// Hint is what an operator can do about a class. This package makes one attempt per call;
// whether to send it again is the caller's decision.
func (c Class) Hint() string {
	switch c {
	case RateLimit:
		return "the endpoint is limiting this key; wait, then run again"
	case Overloaded:
		return "the endpoint is overloaded; run again later"
	case ContextOverflow:
		return "the conversation no longer fits the model; use a smaller task or a larger window"
	case PayloadTooLarge:
		return "the endpoint refused the request size; use a smaller task"
	case InvalidRequest:
		return "the endpoint rejected the request; check the model name and its tool support"
	case Auth:
		return "check the API key and the account behind it"
	case ContentFilter:
		return "the endpoint's content filter stopped the answer"
	case Provider:
		return "the endpoint failed internally; run again later"
	case Timeout:
		return "the endpoint stopped answering in time"
	case Network:
		return "the connection failed or was cut; check the base URL and the network"
	case Protocol:
		return "the endpoint's stream is not a complete chat-completions stream"
	}
	return ""
}

// Failure is a typed model-call failure. Its text never contains the API key.
type Failure struct {
	Class      Class
	Status     int    // HTTP status, 0 when none was received
	RetryAfter string // the endpoint's Retry-After header, verbatim and bounded
	Message    string
}

func (f *Failure) Error() string {
	s := "model call failed (" + string(f.Class)
	if f.Status != 0 {
		s += ", HTTP " + strconv.Itoa(f.Status)
	}
	s += "): " + f.Message
	if f.RetryAfter != "" {
		s += " (retry after " + f.RetryAfter + ")"
	}
	return s
}

func failf(c Class, format string, args ...any) *Failure {
	return &Failure{Class: c, Message: fmt.Sprintf(format, args...)}
}

// apiError is the error object of an error body or an in-stream error chunk. Code is a
// string at some endpoints and a number at others.
type apiError struct {
	Message string          `json:"message"`
	Type    string          `json:"type"`
	Code    json.RawMessage `json:"code"`
}

func (e *apiError) code() string { return strings.Trim(string(e.Code), `"`) }

// parseAPIError reads {"error":{...}}, {"error":"text"} and {"message":"text"}.
func parseAPIError(body []byte) apiError {
	var wrap struct {
		Error   json.RawMessage `json:"error"`
		Message string          `json:"message"`
	}
	if json.Unmarshal(body, &wrap) != nil {
		return apiError{Message: strings.TrimSpace(string(body))}
	}
	var e apiError
	if json.Unmarshal(wrap.Error, &e) != nil {
		_ = json.Unmarshal(wrap.Error, &e.Message)
	}
	if e.Message == "" {
		e.Message = wrap.Message
	}
	if e.Message == "" {
		e.Message = strings.TrimSpace(string(body))
	}
	return e
}

// classify maps an HTTP status and the endpoint's error object to a class. The error
// object is consulted first where a status is ambiguous: endpoints answer 400 for a
// full context, a filtered prompt and a malformed request alike.
func classify(status int, e apiError) Class {
	text := strings.ToLower(e.code() + " " + e.Type + " " + e.Message)
	has := func(subs ...string) bool {
		for _, s := range subs {
			if strings.Contains(text, s) {
				return true
			}
		}
		return false
	}
	switch status {
	case http.StatusTooManyRequests:
		return RateLimit
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusPaymentRequired:
		return Auth // 402 too: only the account's owner can clear it
	case http.StatusRequestTimeout, http.StatusGatewayTimeout:
		return Timeout
	case http.StatusRequestEntityTooLarge:
		return PayloadTooLarge
	case http.StatusServiceUnavailable, 529: // 529: overloaded at several gateways
		return Overloaded
	}
	switch {
	case status >= 500:
		return Provider
	case status >= 300 && status < 400:
		return Protocol
	case has("context_length_exceeded", "context length", "context window", "maximum context", "prompt is too long"):
		return ContextOverflow
	case has("content_filter", "content filter", "content_policy"):
		return ContentFilter
	case status >= 400:
		return InvalidRequest
	case has("rate_limit", "rate limit"):
		return RateLimit
	case has("overloaded"):
		return Overloaded
	}
	return Provider
}
