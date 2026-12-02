package jmapmail

import (
	"encoding/json"
	"slices"

	"github.com/gureetk/kittiwake/internal/jmap"
)

// filterOperator is a FilterOperator (RFC 8620, 5.5).
type filterOperator struct {
	operator   string
	conditions []json.RawMessage
}

// filterNode reads one node of a filter, depth operators down: an
// operator, which is AND, OR or NOT, or else the fields of a condition.
// Null is a condition with no fields.
func filterNode(raw json.RawMessage, depth int) (*filterOperator, map[string]json.RawMessage, error) {
	if len(raw) == 0 || jmap.IsNull(raw) {
		return nil, nil, nil
	}
	if depth > maxFilterDepth {
		return nil, nil, unsupportedFilter("the filter nests too deeply")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, nil, &jmap.MethodError{Type: "invalidArguments", Description: "a filter is an object"}
	}
	op, ok := fields["operator"]
	if !ok {
		return nil, fields, nil
	}
	var f filterOperator
	if json.Unmarshal(op, &f.operator) != nil || json.Unmarshal(fields["conditions"], &f.conditions) != nil {
		return nil, nil, &jmap.MethodError{Type: "invalidArguments", Description: "a filter operator needs operator and conditions"}
	}
	if f.operator != "AND" && f.operator != "OR" && f.operator != "NOT" {
		return nil, nil, unsupportedFilter("unknown operator " + f.operator)
	}
	return &f, nil, nil
}

// filterMatch reads a filter into a test of one T. condition turns the
// fields of a condition into tests, all of which must pass; operators join
// conditions by AND, OR and NOT.
func filterMatch[T any](raw json.RawMessage, depth int, condition func(map[string]json.RawMessage) ([]func(T) bool, error)) (func(T) bool, error) {
	op, fields, err := filterNode(raw, depth)
	if err != nil {
		return nil, err
	}
	var parts []func(T) bool
	operator := "AND"
	if op == nil {
		if parts, err = condition(fields); err != nil {
			return nil, err
		}
	} else {
		operator = op.operator
		for _, cond := range op.conditions {
			m, err := filterMatch(cond, depth+1, condition)
			if err != nil {
				return nil, err
			}
			parts = append(parts, m)
		}
	}
	some := func(v T) bool { return slices.ContainsFunc(parts, func(p func(T) bool) bool { return p(v) }) }
	switch operator {
	case "OR":
		return some, nil
	case "NOT":
		return func(v T) bool { return !some(v) }, nil
	}
	return func(v T) bool { return !slices.ContainsFunc(parts, func(p func(T) bool) bool { return !p(v) }) }, nil
}
