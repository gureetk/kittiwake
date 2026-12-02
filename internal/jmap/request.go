package jmap

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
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

	// created maps the creation ids of this request to the ids the server
	// gave the objects (RFC 8620, section 3.3). It is shared by the calls
	// of one request.
	created map[string]string

	// followers are the responses of implicit calls, which come after the
	// call's own.
	followers []follower
}

type follower struct {
	name   string
	result any
	err    error
}

// Implicit returns a call to another method, made on behalf of this one,
// as EmailSubmission/set makes an implicit Email/set (RFC 8621, 7.5). It
// has the same call id, user and capabilities, and shares the request's
// creation ids. Its result goes to Follow.
func (c *Call) Implicit(name string, args any) (*Call, error) {
	raw, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	return &Call{Name: name, ID: c.ID, Args: raw, User: c.User, Using: c.Using, created: c.created}, nil
}

// Follow adds the response of an implicit call: result, or err as an
// error response. It comes after the call's own response, and only if the
// call itself succeeds.
func (c *Call) Follow(name string, result any, err error) {
	c.followers = append(c.followers, follower{name: name, result: result, err: err})
}

// Created records the id the server gave an object the call created under
// a creation id, so that later calls in the request can refer to it as
// "#" and the creation id, and the response's createdIds holds it.
func (c *Call) Created(creationID, id string) {
	if c.created != nil {
		c.created[creationID] = id
	}
}

// ResolveID returns the id an id argument stands for: the id itself, or
// for one written as "#" and a creation id, the id of the object created
// under it earlier in the request. It reports false for a creation id it
// does not know.
func (c *Call) ResolveID(id string) (string, bool) {
	creation, ok := strings.CutPrefix(id, "#")
	if !ok {
		return id, true
	}
	got, ok := c.created[creation]
	return got, ok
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

// maxAnswers is how many bytes of responses one request may hold. Every
// response is kept until the last call is done, since a later call may
// refer to it, and a request may make 32 calls. Once the responses so far
// come to more, the calls left are refused. It leaves room for an Email/get
// at its own limits, 32 MiB of body values and 32 MiB of header text, twice
// over for what JSON adds, and for some calls after it.
const maxAnswers = 128 << 20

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

	// Read once, into the request's own shape: a list that is given, even
	// an empty one, is not nil afterwards.
	var req request
	var syntax *json.SyntaxError
	switch err := json.Unmarshal(buf.Bytes(), &req); {
	case errors.As(err, &syntax):
		writeProblem(w, problemNotJSON("the request is not valid JSON"))
		return
	case err != nil || req.Using == nil || req.MethodCalls == nil:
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

	created := make(map[string]string, len(req.CreatedIDs))
	for k, v := range req.CreatedIDs {
		created[k] = v
	}
	responses := []*response{}
	var names []string
	var held int64                       // bytes of responses so far
	decodable := s.limits.MaxSizeRequest // bytes of responses that references may still decode
	for _, c := range calls {
		names = append(names, c.name)
		if held > s.answers {
			responses = append(responses, errorResponse(c.id, &MethodError{Type: "requestTooLarge",
				Description: fmt.Sprintf("the calls before this one answered with more than %d bytes; make the rest in another request", s.answers)}))
			continue
		}
		args, err := resolveReferences(c.args, responses, s.limits.MaxSizeRequest, &decodable)
		var answered []*response
		if err == nil {
			call := &Call{Name: c.name, ID: c.id, Args: args, User: u, Using: req.Using, created: created}
			answered = s.dispatch(r.Context(), call)
		} else {
			answered = []*response{errorResponse(c.id, ErrorFor(err))}
		}
		for _, a := range answered {
			held += int64(len(a.args))
		}
		responses = append(responses, answered...)
	}

	out := map[string]any{
		"methodResponses": responses,
		"sessionState":    s.session(u)["state"],
	}
	if req.CreatedIDs != nil {
		out["createdIds"] = created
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
		return []*response{s.failed(call.Name, call.ID, err)}
	}
	first, ok := s.answer(call.Name, call.ID, result)
	if !ok {
		return []*response{first}
	}
	out = []*response{first}
	for _, f := range call.followers {
		if f.err != nil {
			out = append(out, s.failed(f.name, call.ID, f.err))
			continue
		}
		r, _ := s.answer(f.name, call.ID, f.result)
		out = append(out, r)
	}
	return out
}

// failed is the response for a method that failed.
func (s *Server) failed(name, id string, err error) *response {
	// A method error on its own is the client's business. Anything else,
	// or a method error with a cause behind it, is logged.
	if me, plain := err.(*MethodError); !plain || me == nil {
		s.log.Warn("a method failed", "method", name, "error", err)
	}
	return errorResponse(id, ErrorFor(err))
}

// answer is the response for a method that succeeded, or serverFail if
// its answer cannot be written.
func (s *Server) answer(name, id string, result any) (*response, bool) {
	args, err := json.Marshal(result)
	if err != nil {
		s.log.Error("a method's answer could not be written", "method", name, "error", err)
		return errorResponse(id, errServerFail), false
	}
	return &response{name: name, id: id, args: args}, true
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
// value its reference points to. The arguments that result may be at most
// limit bytes, as a whole request may: a reference can take in all of an
// earlier result, so a request of a few calls that each take the one before
// twice over would otherwise grow without bound.
//
// A response referred to is decoded once and the result kept for the rest
// of the request, at several times the size of its JSON. decodable is how
// many bytes of JSON the request may still have decoded; a reference that
// needs more fails.
func resolveReferences(args json.RawMessage, earlier []*response, limit int64, decodable *int64) (json.RawMessage, error) {
	// A key that starts with "#" starts with one of these, written plainly
	// or as an escape.
	if !bytes.Contains(args, []byte(`"#`)) && !bytes.Contains(args, []byte(`"\u0023`)) {
		return args, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(args, &fields); err != nil {
		return nil, errInvalidArguments("the arguments cannot be read")
	}
	tooBig := &MethodError{Type: "invalidResultReference",
		Description: fmt.Sprintf("with its references resolved, a call's arguments come to more than %d bytes, the most a request may be", limit)}
	// The names are taken before any is changed, so a resolved name that
	// itself starts with "#" is not taken for another reference; and in
	// order, so that where several references would fail, the same one
	// does each time.
	changed := false
	var size int64
	for _, key := range slices.Sorted(maps.Keys(fields)) {
		value := fields[key]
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
			if *decodable -= int64(len(target.args)); *decodable < 0 {
				return nil, &MethodError{Type: "invalidResultReference",
					Description: "the results this request refers to come to more than it may hold at once; refer to fewer, or to smaller ones"}
			}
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
		// Every resolved value ends up whole in the arguments, so once
		// they come to more than the limit there is no need to go on.
		if size += int64(len(encoded)); size > limit {
			return nil, tooBig
		}
		delete(fields, key)
		fields[name] = encoded
		changed = true
	}
	if !changed {
		return args, nil
	}
	out, err := json.Marshal(fields)
	if err != nil {
		return nil, errServerFail
	}
	if int64(len(out)) > limit {
		return nil, tooBig
	}
	return out, nil
}

// IsNull reports whether a value in a request is null.
func IsNull(raw json.RawMessage) bool { return bytes.Equal(bytes.TrimSpace(raw), []byte("null")) }

// NullIfEmpty returns m, or nil for a response to show as null when m has
// nothing in it, as the parts of a /set response do (RFC 8620, 5.3).
func NullIfEmpty[V any](m map[string]V) any {
	if len(m) == 0 {
		return nil
	}
	return m
}

// NullIfEmptyList is NullIfEmpty for a list.
func NullIfEmptyList(list []string) any {
	if len(list) == 0 {
		return nil
	}
	return list
}
