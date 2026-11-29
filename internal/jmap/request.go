package jmap

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// Call is one method call in a request.
type Call struct {
	Name string
	ID   string

	// Args holds the call's arguments, with back-references resolved.
	Args json.RawMessage

	User  *User
	Using []string
}

// Decode reads the call's arguments into v. Arguments of the wrong type
// give an invalidArguments error; arguments the method does not know are
// ignored, so that a client sending more than this server uses still works.
func (c *Call) Decode(v any) error {
	if err := json.Unmarshal(c.Args, v); err != nil {
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) && typeErr.Field != "" {
			return errInvalidArguments("%s has the wrong type", typeErr.Field)
		}
		return errInvalidArguments("the arguments cannot be read")
	}
	return nil
}

// Account returns the account with the given id, or an accountNotFound
// error if the user has no such account.
func (c *Call) Account(id string) (*Account, error) {
	if a, ok := c.User.Account(id); ok {
		return a, nil
	}
	return nil, errAccountNotFound
}

// request is the JMAP request object (RFC 8620, section 3.3).
type request struct {
	Using       []string          `json:"using"`
	MethodCalls []json.RawMessage `json:"methodCalls"`
	CreatedIDs  map[string]string `json:"createdIds,omitempty"`
}

// response is one entry in methodResponses, kept so that later calls can
// refer to it.
type response struct {
	name, id string
	args     json.RawMessage
	decoded  any // args decoded, when a later call has needed them
}

func (r *response) MarshalJSON() ([]byte, error) {
	name, _ := json.Marshal(r.name)
	id, _ := json.Marshal(r.id)
	return []byte("[" + string(name) + "," + string(r.args) + "," + string(id) + "]"), nil
}

func (s *Server) serveAPI(w http.ResponseWriter, r *http.Request, u *User) {
	started := time.Now()
	body := http.MaxBytesReader(w, r.Body, s.limits.MaxSizeRequest)
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(body); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeProblem(w, problemLimit("maxSizeRequest", fmt.Sprintf("a request may be at most %d bytes", s.limits.MaxSizeRequest)))
			return
		}
		return // the client went away
	}

	var raw any
	if err := json.Unmarshal(buf.Bytes(), &raw); err != nil {
		writeProblem(w, problemNotJSON("the request is not valid JSON"))
		return
	}
	var req request
	obj, isObject := raw.(map[string]any)
	if !isObject || obj["using"] == nil || obj["methodCalls"] == nil || json.Unmarshal(buf.Bytes(), &req) != nil {
		writeProblem(w, problemNotRequest("a request is an object with \"using\" and \"methodCalls\""))
		return
	}
	for _, c := range req.Using {
		if _, ok := s.capabilities[c]; !ok {
			writeProblem(w, problemUnknownCapability(c))
			return
		}
	}
	if len(req.MethodCalls) > s.limits.MaxCallsInRequest {
		writeProblem(w, problemLimit("maxCallsInRequest", fmt.Sprintf("a request may make at most %d calls", s.limits.MaxCallsInRequest)))
		return
	}

	type invocation struct {
		name string
		args json.RawMessage
		id   string
	}
	calls := make([]invocation, len(req.MethodCalls))
	for i, rawCall := range req.MethodCalls {
		var parts []json.RawMessage
		if json.Unmarshal(rawCall, &parts) != nil || len(parts) != 3 ||
			json.Unmarshal(parts[0], &calls[i].name) != nil || json.Unmarshal(parts[2], &calls[i].id) != nil ||
			!bytes.HasPrefix(bytes.TrimSpace(parts[1]), []byte("{")) {
			writeProblem(w, problemNotRequest("each method call is [name, arguments, call id]"))
			return
		}
		calls[i].args = parts[1]
	}

	responses := []*response{}
	var names []string
	for _, c := range calls {
		names = append(names, c.name)
		args, err := resolveReferences(c.args, responses)
		if err == nil {
			call := &Call{Name: c.name, ID: c.id, Args: args, User: u, Using: req.Using}
			responses = append(responses, s.dispatch(r.Context(), call)...)
			continue
		}
		responses = append(responses, errorResponse(c.id, ErrorFor(err)))
	}

	out := map[string]any{
		"methodResponses": responses,
		"sessionState":    s.session(u)["state"],
	}
	if req.CreatedIDs != nil {
		out["createdIds"] = req.CreatedIDs
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(out); err != nil {
		return // the client went away
	}
	s.log.Debug("jmap request", "account", u.account.Name, "device", u.device, "methods", strings.Join(names, ","),
		"took", time.Since(started).Round(time.Millisecond).String())
}

// dispatch carries out one call.
func (s *Server) dispatch(ctx context.Context, call *Call) (out []*response) {
	m, ok := s.methods[call.Name]
	if !ok || !usingAll(call.Using, m.capability) {
		return []*response{errorResponse(call.ID, errUnknownMethod)}
	}
	defer func() {
		if p := recover(); p != nil {
			s.log.Error("a method failed", "method", call.Name, "panic", fmt.Sprint(p))
			out = []*response{errorResponse(call.ID, errServerFail)}
		}
	}()
	result, err := m.fn(ctx, call)
	if err != nil {
		// A method error on its own is the client's business. Anything
		// else, or a method error with a cause behind it, is logged.
		if me, plain := err.(*MethodError); !plain || me == nil {
			s.log.Warn("a method failed", "method", call.Name, "error", err)
		}
		return []*response{errorResponse(call.ID, ErrorFor(err))}
	}
	args, err := json.Marshal(result)
	if err != nil {
		s.log.Error("a method's answer could not be written", "method", call.Name, "error", err)
		return []*response{errorResponse(call.ID, errServerFail)}
	}
	return []*response{{name: call.Name, id: call.ID, args: args}}
}

func errorResponse(id string, e *MethodError) *response {
	args, _ := json.Marshal(e)
	return &response{name: "error", id: id, args: args}
}

// resultReference is a back-reference to an earlier call's result (RFC
// 8620, section 3.7).
type resultReference struct {
	ResultOf string `json:"resultOf"`
	Name     string `json:"name"`
	Path     string `json:"path"`
}

// resolveReferences replaces every argument written as "#name" with the
// value its reference points to.
func resolveReferences(args json.RawMessage, earlier []*response) (json.RawMessage, error) {
	if !bytes.Contains(args, []byte(`"#`)) {
		return args, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(args, &fields); err != nil {
		return nil, errInvalidArguments("the arguments cannot be read")
	}
	changed := false
	for key, value := range fields {
		if !strings.HasPrefix(key, "#") {
			continue
		}
		name := key[1:]
		if _, both := fields[name]; both {
			return nil, errInvalidArguments("%s is given both directly and by reference", name)
		}
		var ref resultReference
		if err := json.Unmarshal(value, &ref); err != nil || ref.ResultOf == "" || ref.Name == "" {
			return nil, &MethodError{Type: "invalidResultReference", Description: "a reference needs resultOf, name and path"}
		}
		var target *response
		for _, r := range earlier {
			if r.id == ref.ResultOf {
				target = r
				break
			}
		}
		if target == nil || target.name != ref.Name {
			return nil, &MethodError{Type: "invalidResultReference", Description: fmt.Sprintf("no earlier %s response with call id %q", ref.Name, ref.ResultOf)}
		}
		if target.decoded == nil {
			dec := json.NewDecoder(bytes.NewReader(target.args))
			dec.UseNumber()
			if err := dec.Decode(&target.decoded); err != nil {
				return nil, errServerFail
			}
		}
		got, ok := evaluate(target.decoded, ref.Path)
		if !ok {
			return nil, &MethodError{Type: "invalidResultReference", Description: fmt.Sprintf("the path %q leads nowhere", ref.Path)}
		}
		encoded, err := json.Marshal(got)
		if err != nil {
			return nil, errServerFail
		}
		delete(fields, key)
		fields[name] = encoded
		changed = true
	}
	if !changed {
		return args, nil
	}
	return json.Marshal(fields)
}
