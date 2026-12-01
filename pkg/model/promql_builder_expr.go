// Copyright (c) 2024 Parseable, Inc
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.

package model

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

var (
	promqlBareName  = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*$`)
	promqlLabelName = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
	promqlNameToken = regexp.MustCompile(`[a-zA-Z_:][a-zA-Z0-9_:]*`)
	promqlGrouping  = regexp.MustCompile(`\b(?:by|without|on|ignoring|group_left|group_right)\s*\([^)]*\)`)
)

type builderSelector struct {
	metric      string
	open, close int // open == -1 for a bare metric
	start, end  int // bare metric span
}

func builderMetricExpr(metric string) string {
	if promqlBareName.MatchString(metric) && !isReservedPromQLToken(metric) {
		return metric
	}
	return "{" + strconv.Quote(metric) + "}"
}

func isReservedPromQLToken(token string) bool {
	switch token {
	case "and", "or", "unless", "atan2", "bool", "offset", "by", "without", "on", "ignoring", "group_left", "group_right", "Inf", "NaN":
		return true
	}
	return false
}

func wrapBuilderPreview(expr string, width int) string {
	runes := []rune(expr)
	var lines []string
	for len(runes) > width {
		lines = append(lines, string(runes[:width]))
		runes = runes[width:]
	}
	return strings.Join(append(lines, string(runes)), "\n")
}

func builderMatcher(label, value string) string {
	return builderMatcherValues(label, []string{value})
}

func builderMatcherValues(label string, values []string) string {
	if !promqlLabelName.MatchString(label) {
		label = strconv.Quote(label)
	}
	if len(values) == 0 {
		return label + `!=""`
	}
	if len(values) == 1 {
		return label + "=" + strconv.Quote(values[0])
	}
	quoted := make([]string, 0, len(values))
	for _, value := range values {
		quoted = append(quoted, regexp.QuoteMeta(value))
	}
	return label + "=~" + strconv.Quote("^("+strings.Join(quoted, "|")+")$")
}

// findBuilderSelector accepts one metric selector, so editing cannot silently
// change the wrong side of a multi-metric expression.
func findBuilderSelector(expr string) (builderSelector, error) {
	var selectors []builderSelector
	var quote byte
	comment := false
	escaped := false
	for i := 0; i < len(expr); i++ {
		switch {
		case comment && expr[i] == '\n':
			comment = false
		case comment:
			continue
		case escaped:
			escaped = false
		case quote != 0 && quote != '`' && expr[i] == '\\':
			escaped = true
		case quote != 0 && expr[i] == quote:
			quote = 0
		case quote == 0 && (expr[i] == '"' || expr[i] == '\'' || expr[i] == '`'):
			quote = expr[i]
		case quote == 0 && expr[i] == '#':
			comment = true
		case quote == 0 && expr[i] == '{':
			closeBrace := findBuilderCloseBrace(expr, i+1)
			if closeBrace < 0 {
				return builderSelector{}, fmt.Errorf("unclosed metric selector")
			}
			start := i
			for start > 0 && (expr[start-1] == ' ' || expr[start-1] == '\t' || expr[start-1] == '\n' || expr[start-1] == '\r') {
				start--
			}
			metricEnd := start
			for start > 0 && isPromQLNameChar(expr[start-1]) {
				start--
			}
			metric := expr[start:metricEnd]
			lineStart := strings.LastIndexByte(expr[:start], '\n') + 1
			if strings.IndexByte(expr[lineStart:start], '#') >= 0 {
				start = i
				metric = ""
			}
			if isReservedPromQLToken(metric) {
				start = i
				metric = ""
			}
			if metric == "" {
				parts := splitBuilderMatchers(expr[i+1 : closeBrace])
				if len(parts) > 0 {
					first := trimBuilderComment(parts[0])
					if len(first) > 1 && (first[0] == '"' || first[0] == '\'' || first[0] == '`') {
						metric, _ = unquoteBuilderString(stripBuilderTrailingComment(first))
					}
				}
				if metric == "" {
					for _, part := range parts {
						part = strings.TrimSpace(part)
						if builderMatcherLabel(part) == "__name__" {
							rest := builderMatcherRest(part)
							if strings.HasPrefix(rest, "=") && !strings.HasPrefix(rest, "=~") {
								metric, _ = unquoteBuilderString(stripBuilderTrailingComment(rest[1:]))
							}
							break
						}
					}
				}
				if metric == "" {
					return builderSelector{}, fmt.Errorf("cannot identify the metric in this selector")
				}
			}
			selectors = append(selectors, builderSelector{metric: metric, open: i, close: closeBrace, start: start, end: closeBrace + 1})
			i = closeBrace
		}
	}
	if len(selectors) == 1 {
		if len(bareBuilderSelectors(expr, selectors)) > 0 {
			return builderSelector{}, fmt.Errorf("query has multiple metric selectors; edit it in Code mode")
		}
		return selectors[0], nil
	}
	if len(selectors) > 1 {
		return builderSelector{}, fmt.Errorf("query has multiple metric selectors; edit it in Code mode")
	}
	selectors = bareBuilderSelectors(expr, nil)
	if len(selectors) == 1 {
		return selectors[0], nil
	}
	return builderSelector{}, fmt.Errorf("select a query with one metric, or edit it in Code mode")
}

func bareBuilderSelectors(expr string, selected []builderSelector) []builderSelector {
	masked := []byte(expr)
	for _, selector := range selected {
		for i := selector.start; i <= selector.close; i++ {
			masked[i] = ' '
		}
	}
	var quote byte
	comment := false
	escaped := false
	for i := range masked {
		original := masked[i]
		if comment {
			if original == '\n' {
				comment = false
			}
			masked[i] = ' '
		} else if quote != 0 {
			masked[i] = ' '
			if escaped {
				escaped = false
			} else if quote != '`' && original == '\\' {
				escaped = true
			} else if original == quote {
				quote = 0
			}
		} else if original == '"' || original == '\'' || original == '`' {
			quote = original
			masked[i] = ' '
		} else if original == '#' {
			comment = true
			masked[i] = ' '
		}
	}
	for _, span := range promqlGrouping.FindAllStringIndex(string(masked), -1) {
		for i := span[0]; i < span[1]; i++ {
			masked[i] = ' '
		}
	}
	var candidates []builderSelector
	for _, span := range promqlNameToken.FindAllStringIndex(string(masked), -1) {
		if span[0] > 0 && (isPromQLNameChar(masked[span[0]-1]) || masked[span[0]-1] >= '0' && masked[span[0]-1] <= '9') {
			continue
		}
		name := expr[span[0]:span[1]]
		if isReservedPromQLToken(name) {
			continue
		}
		next := span[1]
		for next < len(masked) && (masked[next] == ' ' || masked[next] == '\n' || masked[next] == '\t' || masked[next] == '\r') {
			next++
		}
		if next < len(masked) && masked[next] == '(' {
			continue
		}
		candidates = append(candidates, builderSelector{metric: name, open: -1, start: span[0], end: span[1]})
	}
	return candidates
}

func isPromQLNameChar(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '_' || b == ':'
}

func findBuilderCloseBrace(expr string, start int) int {
	var quote byte
	comment := false
	escaped := false
	for i := start; i < len(expr); i++ {
		switch {
		case comment && expr[i] == '\n':
			comment = false
		case comment:
			continue
		case escaped:
			escaped = false
		case quote != 0 && quote != '`' && expr[i] == '\\':
			escaped = true
		case quote == 0 && (expr[i] == '"' || expr[i] == '\'' || expr[i] == '`'):
			quote = expr[i]
		case quote != 0 && expr[i] == quote:
			quote = 0
		case quote == 0 && expr[i] == '#':
			comment = true
		case quote == 0 && expr[i] == '}':
			return i
		}
	}
	return -1
}

func splitBuilderMatchers(inside string) []string {
	var parts []string
	start := 0
	var quote byte
	comment := false
	escaped := false
	for i := 0; i < len(inside); i++ {
		switch {
		case comment && inside[i] == '\n':
			comment = false
		case comment:
			continue
		case escaped:
			escaped = false
		case quote != 0 && quote != '`' && inside[i] == '\\':
			escaped = true
		case quote == 0 && (inside[i] == '"' || inside[i] == '\'' || inside[i] == '`'):
			quote = inside[i]
		case quote != 0 && inside[i] == quote:
			quote = 0
		case quote == 0 && inside[i] == '#':
			comment = true
		case quote == 0 && inside[i] == ',':
			parts = append(parts, inside[start:i])
			start = i + 1
		}
	}
	return append(parts, inside[start:])
}

func builderMatcherLabel(part string) string {
	part = trimBuilderComment(part)
	if strings.HasPrefix(part, `"`) {
		escaped := false
		for i := 1; i < len(part); i++ {
			if escaped {
				escaped = false
				continue
			}
			if part[i] == '\\' {
				escaped = true
				continue
			}
			if part[i] == '"' {
				label, err := strconv.Unquote(part[:i+1])
				if err == nil && strings.ContainsAny(part[i+1:], "=!~") {
					return label
				}
				break
			}
		}
		return ""
	}
	index := strings.IndexAny(part, "=!~")
	if index < 0 {
		return ""
	}
	return strings.TrimSpace(part[:index])
}

func trimBuilderComment(part string) string {
	part = strings.TrimSpace(part)
	for strings.HasPrefix(part, "#") {
		newline := strings.IndexByte(part, '\n')
		if newline < 0 {
			return ""
		}
		part = strings.TrimSpace(part[newline+1:])
	}
	return part
}

func stripBuilderTrailingComment(part string) string {
	var quote byte
	escaped := false
	for i := 0; i < len(part); i++ {
		switch {
		case escaped:
			escaped = false
		case quote != 0 && quote != '`' && part[i] == '\\':
			escaped = true
		case quote != 0 && part[i] == quote:
			quote = 0
		case quote == 0 && (part[i] == '"' || part[i] == '\'' || part[i] == '`'):
			quote = part[i]
		case quote == 0 && part[i] == '#':
			return strings.TrimSpace(part[:i])
		}
	}
	return strings.TrimSpace(part)
}

func builderCommentPrefix(part string) string {
	remaining := part
	for {
		trimmed := strings.TrimLeft(remaining, " \t\r\n")
		if !strings.HasPrefix(trimmed, "#") {
			return part[:len(part)-len(remaining)]
		}
		newline := strings.IndexByte(trimmed, '\n')
		if newline < 0 {
			return part
		}
		remaining = trimmed[newline+1:]
	}
}

func unquoteBuilderString(value string) (string, error) {
	if len(value) < 2 || value[0] != value[len(value)-1] {
		return "", fmt.Errorf("invalid quoted string")
	}
	if value[0] != '\'' {
		return strconv.Unquote(value)
	}
	var decoded strings.Builder
	for body := value[1 : len(value)-1]; body != ""; {
		r, _, tail, err := strconv.UnquoteChar(body, '\'')
		if err != nil {
			return "", err
		}
		decoded.WriteRune(r)
		body = tail
	}
	return decoded.String(), nil
}

func builderHasMatcher(expr, label string) bool {
	selector, err := findBuilderSelector(expr)
	if err != nil || selector.open < 0 {
		return false
	}
	for _, part := range splitBuilderMatchers(expr[selector.open+1 : selector.close]) {
		if builderMatcherLabel(part) == label {
			return true
		}
	}
	return false
}

// addBuilderMatcher preserves the surrounding expression and replaces an
// existing matcher for the same label instead of adding a conflicting one.
func addBuilderMatcher(expr, metric, label, value string) (string, error) {
	return addBuilderMatchers(expr, metric, label, []string{value})
}

func addBuilderMatchers(expr, metric, label string, values []string) (string, error) {
	selector, err := findBuilderSelector(expr)
	if err != nil {
		return "", err
	}
	if selector.metric != metric {
		return "", fmt.Errorf("query metric changed; reopen the builder")
	}
	matcher := builderMatcherValues(label, values)
	if selector.open < 0 {
		return expr[:selector.end] + "{" + matcher + "}" + expr[selector.end:], nil
	}
	inside := expr[selector.open+1 : selector.close]
	parts := splitBuilderMatchers(inside)
	var replaced bool
	remaining := make([]string, 0, len(parts))
	for _, part := range parts {
		if builderMatcherLabel(part) == label {
			if !replaced {
				remaining = append(remaining, builderCommentPrefix(part)+matcher)
				replaced = true
			}
			continue
		}
		remaining = append(remaining, part)
	}
	if replaced {
		return expr[:selector.open+1] + strings.Join(remaining, ",") + expr[selector.close:], nil
	}
	separator := ","
	if trimBuilderComment(inside) == "" || len(parts) > 1 && trimBuilderComment(parts[len(parts)-1]) == "" {
		separator = ""
	}
	return expr[:selector.close] + separator + matcher + expr[selector.close:], nil
}

func removeBuilderMatcher(expr, metric, label string) (string, error) {
	selector, err := findBuilderSelector(expr)
	if err != nil {
		return "", err
	}
	if selector.metric != metric {
		return "", fmt.Errorf("query metric changed; reopen the builder")
	}
	if selector.open < 0 {
		return expr, nil
	}
	parts := splitBuilderMatchers(expr[selector.open+1 : selector.close])
	remaining := make([]string, 0, len(parts))
	found := false
	for _, part := range parts {
		if builderMatcherLabel(part) == label {
			found = true
			continue
		}
		remaining = append(remaining, part)
	}
	if !found {
		return expr, nil
	}
	if selector.start < selector.open && len(remaining) == 0 {
		return expr[:selector.open] + expr[selector.close+1:], nil
	}
	return expr[:selector.open+1] + strings.Join(remaining, ",") + expr[selector.close:], nil
}

// builderSelectedValues recognizes exact matches and alternations generated by
// the builder. Other regexes stay untouched until the user chooses new values.
func builderSelectedValues(expr, label string, _ []string) map[string]bool {
	selected := make(map[string]bool)
	selector, err := findBuilderSelector(expr)
	if err != nil || selector.open < 0 {
		return selected
	}
	for _, part := range splitBuilderMatchers(expr[selector.open+1 : selector.close]) {
		if builderMatcherLabel(part) != label {
			continue
		}
		part = strings.TrimSpace(part)
		rest := builderMatcherRest(part)
		if strings.HasPrefix(rest, "=~") {
			pattern, err := unquoteBuilderString(stripBuilderTrailingComment(rest[2:]))
			if err != nil || !strings.HasPrefix(pattern, "^(") || !strings.HasSuffix(pattern, ")$") {
				return selected
			}
			alternatives := splitBuilderAlternatives(pattern[2 : len(pattern)-2])
			decoded := make([]string, 0, len(alternatives))
			for _, alternative := range alternatives {
				value := unescapeBuilderAlternative(alternative)
				if regexp.QuoteMeta(value) != alternative {
					return map[string]bool{}
				}
				decoded = append(decoded, value)
			}
			for _, value := range decoded {
				selected[value] = true
			}
			return selected
		}
		if strings.HasPrefix(rest, "=") {
			value, err := unquoteBuilderString(stripBuilderTrailingComment(rest[1:]))
			if err == nil {
				selected[value] = true
			}
		}
		return selected
	}
	return selected
}

func builderMatcherRest(part string) string {
	part = trimBuilderComment(part)
	if strings.HasPrefix(part, `"`) {
		escaped := false
		for i := 1; i < len(part); i++ {
			if escaped {
				escaped = false
			} else if part[i] == '\\' {
				escaped = true
			} else if part[i] == '"' {
				return strings.TrimSpace(part[i+1:])
			}
		}
		return ""
	}
	if index := strings.IndexAny(part, "=!~"); index >= 0 {
		return strings.TrimSpace(part[index:])
	}
	return ""
}

func unescapeBuilderAlternative(value string) string {
	var result strings.Builder
	for i := 0; i < len(value); i++ {
		if value[i] == '\\' && i+1 < len(value) {
			i++
		}
		result.WriteByte(value[i])
	}
	return result.String()
}

func splitBuilderAlternatives(pattern string) []string {
	var parts []string
	start := 0
	escaped := false
	for i := 0; i < len(pattern); i++ {
		if escaped {
			escaped = false
			continue
		}
		if pattern[i] == '\\' {
			escaped = true
			continue
		}
		if pattern[i] == '|' {
			parts = append(parts, pattern[start:i])
			start = i + 1
		}
	}
	return append(parts, pattern[start:])
}
