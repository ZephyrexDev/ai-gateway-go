// SPDX-License-Identifier: AGPL-3.0-or-later

// Package toon implements the TOON v3.2 (Token-Optimized Object Notation) encoder
// for compressing JSON tool responses. Tabular arrays of uniform objects use the
// compact header+rows form; scalars and mixed structures fall back to indented
// key-value / list form.
package toon

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const indent = "  "

var needsQuote = regexp.MustCompile(`^$|^[+-]?\d|[:\"\\\[\]{}]|[\x00-\x1f]|^[-#]|^(true|false|null)$`)

// Encode encodes a JSON-compatible Go value as TOON text.
func Encode(data any) string {
	var lines []string
	encodeValue(data, &lines, 0, nil)
	return strings.Join(lines, "\n")
}

// MaybeEncodeJSON converts text from JSON to TOON when enabled; non-JSON passes through unchanged.
func MaybeEncodeJSON(text string, enabled bool) string {
	if !enabled {
		return text
	}
	var data any
	if err := json.Unmarshal([]byte(text), &data); err != nil {
		return text
	}
	return Encode(data)
}

func quote(v string) string {
	if v == "" || needsQuote.MatchString(v) || strings.ContainsRune(v, ',') {
		r := strings.NewReplacer(
			`\`, `\\`,
			`"`, `\"`,
			"\n", `\n`,
			"\r", `\r`,
			"\t", `\t`,
		)
		return `"` + r.Replace(v) + `"`
	}
	return v
}

func scalar(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case bool:
		if x {
			return "true"
		}
		return "false"
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return "null"
		}
		if x == 0 {
			return "0"
		}
		s := strconv.FormatFloat(x, 'f', -1, 64)
		return s
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case json.Number:
		return x.String()
	case string:
		return quote(x)
	default:
		return quote(fmt.Sprint(x))
	}
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func uniformCols(items []map[string]any) []string {
	if len(items) == 0 {
		return nil
	}
	cols := sortedKeys(items[0])
	for _, item := range items[1:] {
		if len(item) != len(cols) {
			return nil
		}
		for _, c := range cols {
			if _, ok := item[c]; !ok {
				return nil
			}
		}
	}
	return cols
}

func isComposite(v any) bool {
	switch v.(type) {
	case map[string]any, []any:
		return true
	default:
		return false
	}
}

func allScalar(items []map[string]any, cols []string) bool {
	for _, item := range items {
		for _, c := range cols {
			if isComposite(item[c]) {
				return false
			}
		}
	}
	return true
}

func encodeValue(v any, lines *[]string, depth int, key *string) {
	prefix := strings.Repeat(indent, depth)
	keyPrefix := ""
	if key != nil {
		keyPrefix = *key + ": "
	}

	switch x := v.(type) {
	case map[string]any:
		if len(x) == 0 {
			*lines = append(*lines, prefix+keyPrefix)
			return
		}
		keys := sortedKeys(x)
		if key != nil {
			*lines = append(*lines, prefix+*key+":")
			for _, k := range keys {
				kCopy := k
				encodeValue(x[k], lines, depth+1, &kCopy)
			}
		} else {
			for _, k := range keys {
				kCopy := k
				encodeValue(x[k], lines, depth, &kCopy)
			}
		}

	case []any:
		if len(x) == 0 {
			*lines = append(*lines, prefix+keyPrefix+"[]")
			return
		}

		// Try uniform tabular array of scalar objects.
		dicts := make([]map[string]any, 0, len(x))
		allDicts := true
		for _, elem := range x {
			m, ok := elem.(map[string]any)
			if !ok {
				allDicts = false
				break
			}
			dicts = append(dicts, m)
		}
		if allDicts {
			if cols := uniformCols(dicts); cols != nil && allScalar(dicts, cols) {
				hdr := fmt.Sprintf("%s[%d]{%s}:", prefix, len(dicts), strings.Join(cols, ","))
				if key != nil {
					hdr = fmt.Sprintf("%s%s[%d]{%s}:", prefix, *key, len(dicts), strings.Join(cols, ","))
				}
				*lines = append(*lines, hdr)
				for _, item := range dicts {
					row := make([]string, len(cols))
					for i, c := range cols {
						row[i] = scalar(item[c])
					}
					*lines = append(*lines, prefix+indent+strings.Join(row, ","))
				}
				return
			}
		}

		// Try inline scalar array.
		allPrimitives := true
		for _, elem := range x {
			if isComposite(elem) {
				allPrimitives = false
				break
			}
		}
		if allPrimitives {
			vals := make([]string, len(x))
			for i, elem := range x {
				vals[i] = scalar(elem)
			}
			if key != nil {
				*lines = append(*lines, fmt.Sprintf("%s%s[%d]: %s", prefix, *key, len(x), strings.Join(vals, ",")))
			} else {
				*lines = append(*lines, fmt.Sprintf("%s[%d]: %s", prefix, len(x), strings.Join(vals, ",")))
			}
			return
		}

		// Mixed/nested list.
		if key != nil {
			*lines = append(*lines, fmt.Sprintf("%s%s[%d]:", prefix, *key, len(x)))
		} else {
			*lines = append(*lines, fmt.Sprintf("%s[%d]:", prefix, len(x)))
		}
		for _, elem := range x {
			if m, ok := elem.(map[string]any); ok {
				first := true
				for _, k2 := range sortedKeys(m) {
					v2 := m[k2]
					itemPrefix := prefix + indent + "  "
					if first {
						itemPrefix = prefix + indent + "- "
						first = false
					}
					if isComposite(v2) {
						*lines = append(*lines, itemPrefix+k2+":")
						encodeValue(v2, lines, depth+3, nil)
					} else {
						*lines = append(*lines, fmt.Sprintf("%s%s: %s", itemPrefix, k2, scalar(v2)))
					}
				}
			} else {
				*lines = append(*lines, prefix+indent+"- "+scalar(elem))
			}
		}

	default:
		*lines = append(*lines, prefix+keyPrefix+scalar(v))
	}
}
