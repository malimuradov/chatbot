package config

import (
	"fmt"
	"strconv"
	"strings"
)

// The YAML subset is deliberately small. Deployment files are simple, and a
// strict reader catches mistakes that a permissive parser would silently
// reinterpret.

type yamlLine struct {
	num    int
	indent int
	text   string
}

func parseYAML(data []byte) (map[string]any, error) {
	s := strings.TrimPrefix(string(data), "\ufeff")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")

	lines := make([]yamlLine, 0, 64)
	for i, raw := range strings.Split(s, "\n") {
		raw = strings.TrimRight(raw, " \t")
		if strings.TrimSpace(raw) == "" {
			continue
		}
		indent := 0
		for indent < len(raw) && raw[indent] == ' ' {
			indent++
		}
		if indent < len(raw) && raw[indent] == '\t' {
			return nil, fmt.Errorf("line %d: tabs are not allowed for indentation", i+1)
		}
		content := strings.TrimSpace(stripComment(raw[indent:]))
		if content == "" {
			continue
		}
		lines = append(lines, yamlLine{num: i + 1, indent: indent, text: content})
	}
	if len(lines) == 0 {
		return map[string]any{}, nil
	}
	idx := 0
	value, err := parseBlock(lines, &idx, lines[0].indent)
	if err != nil {
		return nil, err
	}
	if idx != len(lines) {
		return nil, fmt.Errorf("line %d: unexpected content %q", lines[idx].num, lines[idx].text)
	}
	root, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("line %d: config root must be a mapping", lines[0].num)
	}
	return root, nil
}

func parseBlock(lines []yamlLine, idx *int, indent int) (any, error) {
	if *idx >= len(lines) {
		return nil, fmt.Errorf("unexpected end of file")
	}
	if lines[*idx].indent != indent {
		return nil, fmt.Errorf("line %d: expected indent %d, got %d", lines[*idx].num, indent, lines[*idx].indent)
	}
	if isSequenceLine(lines[*idx].text) {
		return parseSequence(lines, idx, indent)
	}
	return parseMapping(lines, idx, indent)
}

func parseMapping(lines []yamlLine, idx *int, indent int) (map[string]any, error) {
	out := make(map[string]any)
	for *idx < len(lines) && lines[*idx].indent == indent {
		line := lines[*idx]
		if isSequenceLine(line.text) {
			return nil, fmt.Errorf("line %d: unexpected sequence item in a mapping", line.num)
		}
		key, rest, ok := splitKey(line.text)
		if !ok {
			return nil, fmt.Errorf("line %d: expected key: value", line.num)
		}
		key, err := scalarString(key)
		if err != nil {
			return nil, fmt.Errorf("line %d: bad key: %v", line.num, err)
		}
		if _, dup := out[key]; dup {
			return nil, fmt.Errorf("line %d: duplicate key %q", line.num, key)
		}
		*idx = *idx + 1
		if strings.TrimSpace(rest) != "" {
			value, err := parseScalar(rest)
			if err != nil {
				return nil, fmt.Errorf("line %d: %v", line.num, err)
			}
			out[key] = value
			continue
		}
		if *idx < len(lines) && lines[*idx].indent > indent {
			childIndent := lines[*idx].indent
			value, err := parseBlock(lines, idx, childIndent)
			if err != nil {
				return nil, err
			}
			out[key] = value
			continue
		}
		out[key] = nil
	}
	if *idx < len(lines) && lines[*idx].indent > indent {
		return nil, fmt.Errorf("line %d: unexpected indentation", lines[*idx].num)
	}
	return out, nil
}

func parseSequence(lines []yamlLine, idx *int, indent int) ([]any, error) {
	out := make([]any, 0, 8)
	for *idx < len(lines) && lines[*idx].indent == indent && isSequenceLine(lines[*idx].text) {
		line := lines[*idx]
		rest := strings.TrimSpace(line.text[1:])
		*idx = *idx + 1
		if rest == "" {
			if *idx < len(lines) && lines[*idx].indent > indent {
				value, err := parseBlock(lines, idx, lines[*idx].indent)
				if err != nil {
					return nil, err
				}
				out = append(out, value)
			} else {
				out = append(out, nil)
			}
			continue
		}
		if _, _, ok := splitKey(rest); ok {
			return nil, fmt.Errorf("line %d: sequences of mappings are not supported", line.num)
		}
		value, err := parseScalar(rest)
		if err != nil {
			return nil, fmt.Errorf("line %d: %v", line.num, err)
		}
		out = append(out, value)
	}
	if *idx < len(lines) && lines[*idx].indent > indent {
		return nil, fmt.Errorf("line %d: unexpected indentation", lines[*idx].num)
	}
	if *idx < len(lines) && lines[*idx].indent == indent {
		return nil, fmt.Errorf("line %d: expected a sequence item", lines[*idx].num)
	}
	return out, nil
}

func isSequenceLine(s string) bool {
	return s == "-" || strings.HasPrefix(s, "- ")
}

func splitKey(s string) (key, rest string, ok bool) {
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == '\\' && quote == '"' && i+1 < len(s) {
				i++
				continue
			}
			if c == quote {
				if quote == '\'' && i+1 < len(s) && s[i+1] == '\'' {
					i++
					continue
				}
				quote = 0
			}
			continue
		}
		switch c {
		case '\'', '"':
			quote = c
		case ':':
			return strings.TrimSpace(s[:i]), s[i+1:], true
		}
	}
	return "", "", false
}

func stripComment(s string) string {
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == '\\' && quote == '"' && i+1 < len(s) {
				i++
				continue
			}
			if c == quote {
				if quote == '\'' && i+1 < len(s) && s[i+1] == '\'' {
					i++
					continue
				}
				quote = 0
			}
			continue
		}
		switch c {
		case '\'', '"':
			quote = c
		case '#':
			if i == 0 || s[i-1] == ' ' || s[i-1] == '\t' {
				return s[:i]
			}
		}
	}
	return s
}

func scalarString(s string) (string, error) {
	v, err := parseScalar(s)
	if err != nil {
		return "", err
	}
	str, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("expected a string")
	}
	return str, nil
}

func parseScalar(s string) (any, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	switch s[0] {
	case '"':
		if len(s) < 2 || s[len(s)-1] != '"' {
			return nil, fmt.Errorf("unterminated double-quoted string")
		}
		v, err := strconv.Unquote(s)
		if err != nil {
			return nil, fmt.Errorf("bad double-quoted string: %v", err)
		}
		return v, nil
	case '\'':
		if len(s) < 2 || s[len(s)-1] != '\'' {
			return nil, fmt.Errorf("unterminated single-quoted string")
		}
		return strings.ReplaceAll(s[1:len(s)-1], "''", "'"), nil
	case '[':
		if s[len(s)-1] != ']' {
			return nil, fmt.Errorf("unterminated inline list")
		}
		body := strings.TrimSpace(s[1 : len(s)-1])
		if body == "" {
			return []any{}, nil
		}
		parts, err := splitInline(body)
		if err != nil {
			return nil, err
		}
		out := make([]any, 0, len(parts))
		for _, part := range parts {
			v, err := parseScalar(part)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, nil
	case '{':
		if s == "{}" {
			return map[string]any{}, nil
		}
		return nil, fmt.Errorf("inline mappings are not supported")
	case '|', '>':
		if s == "|" || s == ">" || strings.HasPrefix(s, "| ") || strings.HasPrefix(s, "> ") {
			return nil, fmt.Errorf("block scalars are not supported")
		}
	case '&', '*':
		if len(s) > 1 && s[1] != ' ' {
			return nil, fmt.Errorf("anchors and aliases are not supported")
		}
	}
	lower := strings.ToLower(s)
	switch lower {
	case "null", "~":
		return nil, nil
	case "true":
		return true, nil
	case "false":
		return false, nil
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return n, nil
	}
	if strings.ContainsAny(s, ".eE") {
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return f, nil
		}
	}
	return s, nil
}

func splitInline(s string) ([]string, error) {
	var out []string
	var quote byte
	depth := 0
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == '\\' && quote == '"' && i+1 < len(s) {
				i++
				continue
			}
			if c == quote {
				if quote == '\'' && i+1 < len(s) && s[i+1] == '\'' {
					i++
					continue
				}
				quote = 0
			}
			continue
		}
		switch c {
		case '\'', '"':
			quote = c
		case '[':
			depth++
		case ']':
			depth--
			if depth < 0 {
				return nil, fmt.Errorf("unbalanced inline list")
			}
		case ',':
			if depth == 0 {
				out = append(out, strings.TrimSpace(s[start:i]))
				start = i + 1
			}
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("unterminated quote in inline list")
	}
	if depth != 0 {
		return nil, fmt.Errorf("unbalanced inline list")
	}
	out = append(out, strings.TrimSpace(s[start:]))
	return out, nil
}
