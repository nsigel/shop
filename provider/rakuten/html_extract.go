package rakuten

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"golang.org/x/net/html"
)

// extractInlineScripts scans HTML in a single pass with html.NewTokenizer and
// returns the text bodies of executable inline <script> elements only.
func extractInlineScripts(htmlSrc string) []string {
	z := html.NewTokenizer(strings.NewReader(htmlSrc))
	var scripts []string

	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			return scripts
		}
		if tt != html.StartTagToken {
			continue
		}
		tn, hasAttr := z.TagName()
		if string(tn) != "script" {
			continue
		}
		exec := true
		for hasAttr {
			key, val, more := z.TagAttr()
			hasAttr = more
			switch string(key) {
			case "src":
				exec = exec && strings.TrimSpace(string(val)) == ""
			case "type":
				mimeType, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(string(val))), ";")
				exec = exec && isExecutableJSMIME(strings.TrimSpace(mimeType))
			}
		}
		if !exec {
			continue
		}

		var sb strings.Builder
		for {
			nt := z.Next()
			if nt == html.TextToken {
				sb.Write(z.Text())
				continue
			}
			if nt == html.ErrorToken {
				break
			}
			if nt == html.EndTagToken {
				if endName, _ := z.TagName(); string(endName) == "script" {
					break
				}
			}
		}
		if sb.Len() > 0 {
			scripts = append(scripts, sb.String())
		}
	}
}

func isExecutableJSMIME(mimeType string) bool {
	switch mimeType {
	case "", "text/javascript", "application/javascript",
		"application/ecmascript", "text/ecmascript",
		"application/x-javascript", "text/x-javascript", "module":
		return true
	default:
		return false
	}
}

func extractJSObjectLiteral(htmlSrc, varName string) ([]byte, error) {
	return extractJSObjectLiteralFromScripts(extractInlineScripts(htmlSrc), varName)
}

func extractJSObjectLiteralFromScripts(scripts []string, varName string) ([]byte, error) {
	if varName == "" {
		return nil, fmt.Errorf("variable name is required")
	}

	var found []byte
	var sawMalformed bool
	for _, script := range scripts {
		visitJSAssignments(script, varName, func(rhs int) bool {
			if script[rhs] != '{' {
				return false
			}
			if obj, ok := scanBalancedJSONObject(script, rhs); ok && json.Valid(obj) {
				found = obj
				return true
			}
			sawMalformed = true
			return false
		})
		if found != nil {
			return found, nil
		}
	}
	if sawMalformed {
		return nil, fmt.Errorf("%s has invalid or unterminated JSON object", varName)
	}
	return nil, fmt.Errorf("%s not found in page", varName)
}

func extractJSStringLiteral(htmlSrc, varName string) (string, bool) {
	return extractJSStringLiteralFromScripts(extractInlineScripts(htmlSrc), varName)
}

func extractJSStringLiteralFromScripts(scripts []string, varName string) (string, bool) {
	if varName == "" {
		return "", false
	}

	var found string
	var ok bool
	for _, script := range scripts {
		visitJSAssignments(script, varName, func(rhs int) bool {
			if decoded, decodedOK := parseJSStringLiteral(script, rhs); decodedOK {
				found, ok = decoded, true
				return true
			}
			return false
		})
		if ok {
			return found, true
		}
	}
	return "", false
}

// visitJSAssignments scans script outside comments and string literals,
// calling fn(rhsStart) for each `<varName> = <rhs>` assignment (excluding `==`).
func visitJSAssignments(script, varName string, fn func(rhsStart int) bool) {
	for i := 0; i < len(script); {
		if next, skipped := skipJSCommentOrString(script, i); skipped {
			i = next
			continue
		}
		if strings.HasPrefix(script[i:], varName) {
			end := i + len(varName)
			prevOK := i == 0 || (!isJSIdentChar(script[i-1]) && script[i-1] != '.')
			nextOK := end == len(script) || !isJSIdentChar(script[end])
			if prevOK && nextOK {
				j := skipJSWhitespaceAndComments(script, end)
				if j < len(script) && script[j] == '=' && (j+1 >= len(script) || script[j+1] != '=') {
					if j = skipJSWhitespaceAndComments(script, j+1); j < len(script) && fn(j) {
						return
					}
				}
			}
			i = end
			continue
		}
		i++
	}
}

func scanBalancedJSONObject(src string, start int) ([]byte, bool) {
	if start >= len(src) || src[start] != '{' {
		return nil, false
	}
	depth, inString, escaped := 0, false, false
	for i := start; i < len(src); i++ {
		b := src[i]
		if inString {
			if escaped {
				escaped = false
			} else if b == '\\' {
				escaped = true
			} else if b == '"' {
				inString = false
			}
			continue
		}
		switch b {
		case '"':
			inString = true
		case '{':
			depth++
		case '}':
			if depth--; depth == 0 {
				return []byte(src[start : i+1]), true
			}
		}
	}
	return nil, false
}

// parseJSStringLiteral decodes a double- or single-quoted JS string literal
// starting at src[start], using json.Unmarshal for standard double-quoted
// strings and a lean decoder for single-quoted strings and JS-only escapes.
func parseJSStringLiteral(src string, start int) (string, bool) {
	if start >= len(src) || (src[start] != '"' && src[start] != '\'') {
		return "", false
	}
	quote := src[start]
	end := -1
	for i := start + 1; i < len(src); i++ {
		switch src[i] {
		case '\\':
			if i+2 < len(src) && src[i+1] == '\r' && src[i+2] == '\n' {
				i += 2
			} else {
				i++
			}
		case '\n', '\r':
			return "", false
		case quote:
			end = i
		}
		if end >= 0 {
			break
		}
	}
	if end < 0 {
		return "", false
	}
	if quote == '"' {
		var decoded string
		if json.Unmarshal([]byte(src[start:end+1]), &decoded) == nil {
			return decoded, true
		}
	}
	return decodeJSStringBody(src[start+1 : end])
}

func decodeJSStringBody(body string) (string, bool) {
	const (
		escKeys = "bfnrtv0"
		escVals = "\b\f\n\r\t\v\x00"
	)
	var sb strings.Builder
	sb.Grow(len(body))

	for i := 0; i < len(body); {
		if body[i] != '\\' {
			sb.WriteByte(body[i])
			i++
			continue
		}
		if i++; i >= len(body) {
			return "", false
		}
		switch ch := body[i]; ch {
		case '\'', '"', '\\', '/':
			sb.WriteByte(ch)
			i++
		case '\n':
			i++
		case '\r':
			i++
			if i < len(body) && body[i] == '\n' {
				i++
			}
		case 'x':
			if i+3 > len(body) {
				return "", false
			}
			v, err := strconv.ParseUint(body[i+1:i+3], 16, 8)
			if err != nil {
				return "", false
			}
			sb.WriteRune(rune(v))
			i += 3
		case 'u':
			if i+1 < len(body) && body[i+1] == '{' {
				end := strings.IndexByte(body[i+2:], '}')
				if end <= 0 {
					return "", false
				}
				v, err := strconv.ParseUint(body[i+2:i+2+end], 16, 32)
				if err != nil || v > utf8.MaxRune {
					return "", false
				}
				sb.WriteRune(rune(v))
				i += end + 3
				continue
			}
			if i+5 > len(body) {
				return "", false
			}
			v, err := strconv.ParseUint(body[i+1:i+5], 16, 16)
			if err != nil {
				return "", false
			}
			r1 := rune(v)
			i += 5
			if utf16.IsSurrogate(r1) && i+6 <= len(body) && body[i] == '\\' && body[i+1] == 'u' {
				if v2, err2 := strconv.ParseUint(body[i+2:i+6], 16, 16); err2 == nil {
					if dec := utf16.DecodeRune(r1, rune(v2)); dec != unicode.ReplacementChar {
						sb.WriteRune(dec)
						i += 6
						continue
					}
				}
			}
			sb.WriteRune(r1)
		default:
			if idx := strings.IndexByte(escKeys, ch); idx >= 0 {
				sb.WriteByte(escVals[idx])
				i++
				continue
			}
			r, size := utf8.DecodeRuneInString(body[i:])
			sb.WriteRune(r)
			i += size
		}
	}
	return sb.String(), true
}

func skipJSCommentOrString(s string, i int) (int, bool) {
	if i >= len(s) {
		return i, false
	}
	if s[i] == '/' && i+1 < len(s) {
		if s[i+1] == '/' {
			if idx := strings.IndexByte(s[i+2:], '\n'); idx >= 0 {
				return i + 2 + idx, true
			}
			return len(s), true
		}
		if s[i+1] == '*' {
			if idx := strings.Index(s[i+2:], "*/"); idx >= 0 {
				return i + 2 + idx + 2, true
			}
			return len(s), true
		}
	}
	if s[i] == '"' || s[i] == '\'' || s[i] == '`' {
		quote := s[i]
		for i++; i < len(s); i++ {
			if s[i] == '\\' {
				i++
			} else if s[i] == quote || (quote != '`' && (s[i] == '\n' || s[i] == '\r')) {
				return i + 1, true
			}
		}
		return len(s), true
	}
	return i, false
}

func skipJSWhitespaceAndComments(s string, i int) int {
	for i < len(s) {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n') {
			i++
		}
		if i+1 < len(s) && s[i] == '/' && (s[i+1] == '/' || s[i+1] == '*') {
			if next, skipped := skipJSCommentOrString(s, i); skipped {
				i = next
				continue
			}
		}
		break
	}
	return i
}

func isJSIdentChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '$'
}
