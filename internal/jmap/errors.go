package jmap

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
)

// MethodError is a JMAP method-level error (RFC 8620, section 3.6.2). It
// becomes an "error" response to the one call, and the request goes on.
type MethodError struct {
	Type        string
	Description string

	// Extra holds further properties some error types carry.
	Extra map[string]any
}

func (e *MethodError) Error() string {
	if e.Description == "" {
		return e.Type
	}
	return e.Type + ": " + e.Description
}

// MarshalJSON writes the error as a JMAP error object.
func (e *MethodError) MarshalJSON() ([]byte, error) {
	obj := make(map[string]any, len(e.Extra)+2)
	for k, v := range e.Extra {
		obj[k] = v
	}
	obj["type"] = e.Type
	if e.Description != "" {
		obj["description"] = e.Description
	}
	return json.Marshal(obj)
}

// SetError is a JMAP SetError (RFC 8620, section 5.3), with the extra
// properties some types carry (RFC 8621, 7.5).
type SetError struct {
	Type        string   `json:"type"`
	Description string   `json:"description,omitempty"`
	Properties  []string `json:"properties,omitempty"`

	MaxSize           int64    `json:"maxSize,omitempty"`
	MaxRecipients     int      `json:"maxRecipients,omitempty"`
	InvalidRecipients []string `json:"invalidRecipients,omitempty"`
}

// InvalidProperty returns the SetError for an object with a bad value of
// property.
func InvalidProperty(property, format string, args ...any) *SetError {
	return &SetError{Type: "invalidProperties", Properties: []string{property}, Description: fmt.Sprintf(format, args...)}
}

// Method-level errors used across methods.
func errInvalidArguments(format string, args ...any) *MethodError {
	return &MethodError{Type: "invalidArguments", Description: fmt.Sprintf(format, args...)}
}

var (
	errAccountNotFound = &MethodError{Type: "accountNotFound"}
	errUnknownMethod   = &MethodError{Type: "unknownMethod"}
	errServerFail      = &MethodError{Type: "serverFail", Description: "the server could not complete the call"}
)

// ErrorFor returns the method error to answer with for err: the one it is
// or wraps, and otherwise a serverFail, which says nothing about the cause.
// Causes go to the log, not to the client.
func ErrorFor(err error) *MethodError {
	var me *MethodError
	if errors.As(err, &me) {
		return me
	}
	return errServerFail
}

// Because returns err, a method error for the client, wrapping cause, which
// is logged and not sent.
func Because(err *MethodError, cause error) error {
	return &wrapped{me: err, cause: cause}
}

type wrapped struct {
	me    *MethodError
	cause error
}

func (w *wrapped) Error() string { return w.me.Type + ": " + w.cause.Error() }
func (w *wrapped) Unwrap() []error {
	return []error{w.me, w.cause}
}

// problem is a request-level error (RFC 8620, section 3.6.1), written as
// an RFC 7807 problem document.
type problem struct {
	Type   string `json:"type"`
	Status int    `json:"status"`
	Detail string `json:"detail,omitempty"`
	Limit  string `json:"limit,omitempty"`
}

func writeProblem(w http.ResponseWriter, p problem) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(p.Status)
	json.NewEncoder(w).Encode(p)
}

const errPrefix = "urn:ietf:params:jmap:error:"

func problemNotJSON(detail string) problem {
	return problem{Type: errPrefix + "notJSON", Status: http.StatusBadRequest, Detail: detail}
}

func problemNotRequest(detail string) problem {
	return problem{Type: errPrefix + "notRequest", Status: http.StatusBadRequest, Detail: detail}
}

func problemUnknownCapability(capability string) problem {
	return problem{Type: errPrefix + "unknownCapability", Status: http.StatusBadRequest,
		Detail: fmt.Sprintf("the server does not support %q", capability)}
}

func problemLimit(limit, detail string) problem {
	return problem{Type: errPrefix + "limit", Status: http.StatusBadRequest, Limit: limit, Detail: detail}
}
