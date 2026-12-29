package web

import (
	"strings"

	"plainmote/internal/store"
)

// An empty result means the file mixes conventions. A file without any
// breaks follows the existing LF default.
func mcpUniformBreak(text string) string {
	cr := strings.Count(text, "\r")
	if cr == 0 {
		return "\n"
	}
	lf := strings.Count(text, "\n")
	if lf == 0 {
		return "\r"
	}
	if cr == lf && strings.Count(text, "\r\n") == cr {
		return "\r\n"
	}
	return ""
}

// Mixed files have no uniform style. Keep the caller's exact line endings.
func mcpWholeText(original, next string) string {
	if original == next {
		return original
	}
	if br := mcpUniformBreak(original); br != "" {
		return strings.ReplaceAll(store.ApplyEOL(next, store.EOLLF), "\n", br)
	}
	return next
}

// mcpRawSpan maps a byte length in the LF view to the original text.
// Each CRLF occupies one extra byte. Callers consume disjoint spans in order.
func mcpRawSpan(raw string, n int) int {
	i := 0
	for ; n > 0; n-- {
		if raw[i] == '\r' && i+1 < len(raw) && raw[i+1] == '\n' {
			i++
		}
		i++
	}
	return i
}

// Matching uses LF, but only matched spans are rewritten. Reuse their
// original breaks in order and use the file convention for extra breaks.
func mcpReplaceMixed(raw, normalized, old, replacement, extraBreak string) string {
	if old == replacement {
		return raw
	}
	if !strings.Contains(old, "\n") {
		return strings.ReplaceAll(raw, old, strings.ReplaceAll(replacement, "\n", extraBreak))
	}
	var out strings.Builder
	for {
		before, after, found := strings.Cut(normalized, old)
		if !found {
			out.WriteString(raw)
			return out.String()
		}
		start := mcpRawSpan(raw, len(before))
		end := start + mcpRawSpan(raw[start:], len(old))
		out.WriteString(raw[:start])
		matched := raw[start:end]
		rest := replacement
		for {
			part, tail, more := strings.Cut(rest, "\n")
			out.WriteString(part)
			if !more {
				break
			}
			if at := strings.IndexAny(matched, "\r\n"); at >= 0 {
				width := 1
				if strings.HasPrefix(matched[at:], "\r\n") {
					width++
				}
				out.WriteString(matched[at : at+width])
				matched = matched[at+width:]
			} else {
				out.WriteString(extraBreak)
				matched = ""
			}
			rest = tail
		}
		raw, normalized = raw[end:], after
	}
}
