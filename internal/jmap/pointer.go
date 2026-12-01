package jmap

import (
	"strconv"
	"strings"
)

// evaluate follows a JSON Pointer (RFC 6901) through a decoded JSON value,
// with the extension of RFC 8620, section 3.7: a "*" where an array is
// found applies the rest of the pointer to every item, and the results are
// gathered into one array, with arrays among them flattened.
func evaluate(value any, pointer string) (any, bool) {
	if pointer == "" {
		return value, true
	}
	if !strings.HasPrefix(pointer, "/") {
		return nil, false
	}
	parts := strings.Split(pointer[1:], "/")
	for i, p := range parts {
		parts[i] = strings.ReplaceAll(strings.ReplaceAll(p, "~1", "/"), "~0", "~")
	}
	return walk(value, parts)
}

func walk(value any, parts []string) (any, bool) {
	if len(parts) == 0 {
		return value, true
	}
	part, rest := parts[0], parts[1:]
	switch v := value.(type) {
	case map[string]any:
		next, ok := v[part]
		if !ok {
			return nil, false
		}
		return walk(next, rest)
	case []any:
		if part == "*" {
			out := []any{}
			for _, item := range v {
				got, ok := walk(item, rest)
				if !ok {
					return nil, false
				}
				if list, isList := got.([]any); isList {
					out = append(out, list...)
				} else {
					out = append(out, got)
				}
			}
			return out, true
		}
		i, err := strconv.Atoi(part)
		if err != nil || i < 0 || i >= len(v) || strconv.Itoa(i) != part {
			return nil, false
		}
		return walk(v[i], rest)
	default:
		return nil, false
	}
}
