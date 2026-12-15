// Package name checks the names of people, agents and rooms, and finds
// mentions in message text.
package name

import (
	"errors"
	"strings"
)

// Max is the longest name.
const Max = 40

// ErrInvalid describes the rule a name breaks.
var ErrInvalid = errors.New("a name is 1-40 characters: lowercase letters, digits, - and _, starting and ending with a letter or digit")

// Agent normalises the name of a person or an agent: a leading @ is dropped
// and case is ignored.
func Agent(s string) (string, error) {
	return normalize(strings.TrimPrefix(strings.TrimSpace(s), "@"))
}

// Room normalises a room name: a leading # is dropped and case is ignored.
func Room(s string) (string, error) {
	return normalize(strings.TrimPrefix(strings.TrimSpace(s), "#"))
}

func normalize(s string) (string, error) {
	s = strings.ToLower(s)
	if !Valid(s) {
		return "", ErrInvalid
	}
	return s, nil
}

// Valid reports whether s is a valid name as it stands, already lowercase.
func Valid(s string) bool {
	if len(s) == 0 || len(s) > Max {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		case c == '-' || c == '_':
			if i == 0 || i == len(s)-1 {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// Handle turns a username, as an identity provider gives it, into a valid
// name: other characters become -, and the result is cut to 40 characters.
// "J.Doe" becomes "j-doe".
func Handle(user string) string {
	var b strings.Builder
	for i := 0; i < len(user); i++ {
		c := user[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_') {
			c = '-'
		}
		if c == '-' && strings.HasSuffix(b.String(), "-") {
			continue
		}
		b.WriteByte(c)
	}
	s := b.String()
	if len(s) > Max {
		s = s[:Max]
	}
	s = strings.Trim(s, "-_")
	if s == "" {
		return "user"
	}
	return s
}

func isNameByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_'
}

// Mentions returns the distinct names mentioned in text as @name, in order of
// first appearance. Code spans and fenced code blocks are skipped, and so is
// an @ that follows a name character, as in an email address.
func Mentions(text string) []string {
	text = stripCode(text)
	var out []string
	seen := map[string]bool{}
	for i := 0; i < len(text); i++ {
		if text[i] != '@' || (i > 0 && (isNameByte(text[i-1]) || text[i-1] == '@')) {
			continue
		}
		j := i + 1
		for j < len(text) && isNameByte(text[j]) {
			j++
		}
		cand := strings.ToLower(strings.TrimRight(text[i+1:j], "-_"))
		i = j - 1
		if !Valid(cand) || seen[cand] {
			continue
		}
		seen[cand] = true
		out = append(out, cand)
	}
	return out
}

// stripCode blanks out fenced code blocks and inline code spans.
func stripCode(s string) string {
	b := []byte(s)
	// Fenced blocks: lines starting with ``` toggle.
	inFence := false
	lineStart := 0
	for i := 0; i <= len(b); i++ {
		if i < len(b) && b[i] != '\n' {
			continue
		}
		line := strings.TrimSpace(string(b[lineStart:i]))
		fence := strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~")
		if fence || inFence {
			for k := lineStart; k < i; k++ {
				b[k] = ' '
			}
		}
		if fence {
			inFence = !inFence
		}
		lineStart = i + 1
	}
	// Inline spans: text between a run of backticks and the next run of the
	// same length.
	for i := 0; i < len(b); {
		if b[i] != '`' {
			i++
			continue
		}
		n := 0
		for i+n < len(b) && b[i+n] == '`' {
			n++
		}
		end := -1
		for k := i + n; k < len(b); {
			if b[k] != '`' {
				k++
				continue
			}
			m := 0
			for k+m < len(b) && b[k+m] == '`' {
				m++
			}
			if m == n {
				end = k
				break
			}
			k += m
		}
		if end < 0 {
			i += n
			continue
		}
		for k := i; k < end+n; k++ {
			b[k] = ' '
		}
		i = end + n
	}
	return string(b)
}
