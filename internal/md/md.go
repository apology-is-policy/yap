// Package md turns the basic Markdown that agents write into HTML that is
// safe to put in a page as it is.
//
// It knows paragraphs, in which every line break shows; headings; block
// quotes; bullet, numbered and task lists; fenced code; tables; rules;
// emphasis, strong and strikethrough; code spans; links, autolinks and bare
// URLs. Anything else shows as the text it is: raw HTML is escaped, and an
// image is a link to it. The output uses only a fixed set of tags, with no
// attributes but href, rel and target on links, start on numbered lists and
// class, and it links only to http, https and mailto addresses.
package md

import (
	"html"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Mention returns the HTML for a mention of name, the text after the @, or
// "" to leave it as text. The HTML is used as it is.
type Mention func(name string) string

const (
	// maxDepth is how deep quotes, lists and emphasis may nest; deeper
	// structure shows as text. It keeps the work bounded whatever the text.
	maxDepth = 8
	// maxLink is the longest link text or address that still makes a link.
	maxLink = 2000
)

// HTML renders src. at may be nil.
func HTML(src string, at Mention) string {
	src = strings.ReplaceAll(src, "\r\n", "\n")
	src = strings.ReplaceAll(src, "\r", "\n")
	// The inline pass marks what it has already turned into HTML with these
	// private-use characters; text must not bring its own.
	src = strings.NewReplacer(string(phOpen), "�", string(phClose), "�").Replace(src)
	lines := strings.Split(src, "\n")
	for i, l := range lines {
		lines[i] = detab(l)
	}
	r := &renderer{at: at}
	r.blocks(lines, 0)
	return r.b.String()
}

type renderer struct {
	b  strings.Builder
	at Mention
}

// ── Blocks ───────────────────────────────────────────────────────────────

func (r *renderer) blocks(lines []string, depth int) {
	for i := 0; i < len(lines); {
		line := lines[i]
		t := strings.TrimLeft(line, " ")
		switch {
		case strings.TrimSpace(line) == "":
			i++
		case depth >= maxDepth:
			i = r.para(lines, i, true)
		case isFence(t):
			i = r.fence(lines, i)
		case heading(t) > 0:
			r.heading(t)
			i++
		case isRule(t):
			r.b.WriteString("<hr>")
			i++
		case t[0] == '>':
			i = r.quote(lines, i, depth)
		case isItem(line):
			i = r.list(lines, i, depth)
		case i+1 < len(lines) && isTable(line, lines[i+1]):
			i = r.table(lines, i)
		default:
			i = r.para(lines, i, false)
		}
	}
}

// para writes the lines from i up to a blank line, or up to another block
// unless plain, as a paragraph, and returns where it stopped.
func (r *renderer) para(lines []string, i int, plain bool) int {
	j := i
	var text []string
	for j < len(lines) && strings.TrimSpace(lines[j]) != "" {
		if j > i && !plain && interrupts(lines, j) {
			break
		}
		text = append(text, strings.TrimSpace(lines[j]))
		j++
	}
	r.b.WriteString("<p>")
	r.inline(strings.Join(text, "\n"))
	r.b.WriteString("</p>")
	return j
}

// interrupts reports whether lines[j] starts a block that ends a paragraph.
func interrupts(lines []string, j int) bool {
	t := strings.TrimLeft(lines[j], " ")
	if isFence(t) || heading(t) > 0 || isRule(t) || t[0] == '>' {
		return true
	}
	if m, ok := item(lines[j]); ok {
		// As in CommonMark: a numbered line interrupts only as 1., so that
		// "2024. was a year" stays a sentence; an empty item never does.
		return strings.TrimSpace(m.rest) != "" && (!m.ordered || m.num == 1)
	}
	return j+1 < len(lines) && isTable(lines[j], lines[j+1])
}

func isFence(t string) bool { _, n := fence(t); return n > 0 }

// fence returns the character and length of the code fence t opens, or 0.
func fence(t string) (byte, int) {
	if len(t) < 3 || (t[0] != '`' && t[0] != '~') {
		return 0, 0
	}
	c, n := t[0], 0
	for n < len(t) && t[n] == c {
		n++
	}
	if n < 3 || (c == '`' && strings.Contains(t[n:], "`")) {
		return 0, 0
	}
	return c, n
}

func (r *renderer) fence(lines []string, i int) int {
	indent := len(lines[i]) - len(strings.TrimLeft(lines[i], " "))
	c, n := fence(lines[i][indent:])
	var code []string
	j := i + 1
	for ; j < len(lines); j++ {
		t := strings.TrimSpace(lines[j])
		if len(t) >= n && strings.Trim(t, string(c)) == "" {
			j++
			break
		}
		l := lines[j]
		for k := 0; k < indent && strings.HasPrefix(l, " "); k++ {
			l = l[1:]
		}
		code = append(code, l)
	}
	r.b.WriteString("<pre><code>")
	r.b.WriteString(html.EscapeString(strings.Join(code, "\n")))
	r.b.WriteString("</code></pre>")
	return j
}

// heading returns the level of the heading t is, or 0.
func heading(t string) int {
	n := 0
	for n < len(t) && n < 7 && t[n] == '#' {
		n++
	}
	if n == 0 || n > 6 || (n < len(t) && t[n] != ' ') {
		return 0
	}
	return n
}

func (r *renderer) heading(t string) {
	n := heading(t)
	text := strings.TrimSpace(t[n:])
	// A closing run of # goes, if a space comes before it.
	if k := strings.TrimRight(text, "#"); k != text && (k == "" || strings.HasSuffix(k, " ")) {
		text = strings.TrimSpace(k)
	}
	// Messages sit under the page's own headings: # is the third level.
	tag := "h" + strconv.Itoa(min(n+2, 6))
	r.b.WriteString("<" + tag + ">")
	r.inline(text)
	r.b.WriteString("</" + tag + ">")
}

// isRule reports whether t is three or more -, * or _ and nothing else but
// spaces.
func isRule(t string) bool {
	c, n := t[0], 0
	if c != '-' && c != '*' && c != '_' {
		return false
	}
	for i := 0; i < len(t); i++ {
		switch t[i] {
		case c:
			n++
		case ' ':
		default:
			return false
		}
	}
	return n >= 3
}

func (r *renderer) quote(lines []string, i, depth int) int {
	var inner []string
	j := i
	for ; j < len(lines); j++ {
		t := strings.TrimLeft(lines[j], " ")
		if t == "" || t[0] != '>' {
			break
		}
		t = t[1:]
		if strings.HasPrefix(t, " ") {
			t = t[1:]
		}
		inner = append(inner, t)
	}
	r.b.WriteString("<blockquote>")
	r.blocks(inner, depth+1)
	r.b.WriteString("</blockquote>")
	return j
}

type marker struct {
	ordered bool
	bullet  byte
	num     int
	indent  int // spaces before the marker
	width   int // where the item's text starts
	rest    string
}

func isItem(line string) bool { _, ok := item(line); return ok }

// item reads a list item's marker: -, * or + for a bullet, or 1. or 1) for
// a number, then a space or the end of the line.
func item(line string) (marker, bool) {
	t := strings.TrimLeft(line, " ")
	m := marker{indent: len(line) - len(t)}
	n := 0
	switch {
	case t == "":
		return m, false
	case t[0] == '-' || t[0] == '*' || t[0] == '+':
		m.bullet, n = t[0], 1
	default:
		for n < len(t) && n < 9 && t[n] >= '0' && t[n] <= '9' {
			n++
		}
		if n == 0 || n >= len(t) || (t[n] != '.' && t[n] != ')') {
			return m, false
		}
		m.ordered = true
		m.num, _ = strconv.Atoi(t[:n])
		n++
	}
	if n < len(t) && t[n] != ' ' {
		return m, false
	}
	gap := len(t[n:]) - len(strings.TrimLeft(t[n:], " "))
	if gap == 0 || gap > 4 {
		gap = 1
	}
	m.width = m.indent + n + gap
	m.rest = strings.TrimLeft(t[n:], " ")
	return m, true
}

func (r *renderer) list(lines []string, i, depth int) int {
	first, _ := item(lines[i])
	if first.ordered {
		if first.num != 1 {
			r.b.WriteString(`<ol start="` + strconv.Itoa(first.num) + `">`)
		} else {
			r.b.WriteString("<ol>")
		}
	} else {
		r.b.WriteString("<ul>")
	}
	j := i
	for j < len(lines) {
		m, ok := item(lines[j])
		if !ok || m.ordered != first.ordered || m.bullet != first.bullet || m.indent >= first.width {
			break
		}
		body := []string{m.rest}
		j++
		blank := false
		for j < len(lines) {
			l := lines[j]
			t := strings.TrimLeft(l, " ")
			if t == "" {
				blank = true
				body = append(body, "")
				j++
				continue
			}
			if ind := len(l) - len(t); ind >= m.width {
				body = append(body, l[m.width:])
			} else if blank || isItem(l) || interrupts(lines, j) {
				break
			} else {
				body = append(body, t) // a line that wraps the item's text
			}
			blank = false
			j++
		}
		for len(body) > 1 && body[len(body)-1] == "" {
			body = body[:len(body)-1]
		}
		r.b.WriteString("<li>")
		if t, done := task(body[0]); t != "" {
			if done {
				r.b.WriteString(`<span class="task done">☑</span> `)
			} else {
				r.b.WriteString(`<span class="task">☐</span> `)
			}
			body[0] = t
		}
		r.blocks(body, depth+1)
		r.b.WriteString("</li>")
	}
	if first.ordered {
		r.b.WriteString("</ol>")
	} else {
		r.b.WriteString("</ul>")
	}
	return j
}

// task reads a task item's box: "[ ] text" or "[x] text".
func task(s string) (string, bool) {
	if len(s) < 4 || s[0] != '[' || s[2] != ']' || s[3] != ' ' {
		return "", false
	}
	switch s[1] {
	case ' ':
		return s[4:], false
	case 'x', 'X':
		return s[4:], true
	}
	return "", false
}

// cells splits a table row at the | characters that are not escaped and
// not in a code span.
func cells(line string) []string {
	t := strings.TrimSpace(line)
	t = strings.TrimPrefix(t, "|")
	if strings.HasSuffix(t, "|") && !strings.HasSuffix(t, `\|`) {
		t = t[:len(t)-1]
	}
	var out []string
	var cur strings.Builder
	code := false
	for i := 0; i < len(t); i++ {
		switch c := t[i]; {
		case c == '\\' && i+1 < len(t) && t[i+1] == '|':
			cur.WriteByte('|')
			i++
		case c == '`':
			code = !code
			cur.WriteByte(c)
		case c == '|' && !code:
			out = append(out, strings.TrimSpace(cur.String()))
			cur.Reset()
		default:
			cur.WriteByte(c)
		}
	}
	return append(out, strings.TrimSpace(cur.String()))
}

// aligns reads a table's delimiter row, such as | :-- | :-: | --: |.
func aligns(line string) []string {
	if !strings.Contains(line, "-") {
		return nil
	}
	cs := cells(line)
	out := make([]string, len(cs))
	for i, c := range cs {
		l, r := strings.HasPrefix(c, ":"), strings.HasSuffix(c, ":")
		d := strings.Trim(c, ":")
		if d == "" || strings.Trim(d, "-") != "" {
			return nil
		}
		switch {
		case l && r:
			out[i] = "c"
		case r:
			out[i] = "r"
		case l:
			out[i] = "l"
		}
	}
	return out
}

func isTable(line, next string) bool {
	if !strings.Contains(line, "|") || !strings.Contains(next, "|") {
		return false
	}
	a := aligns(next)
	return a != nil && len(a) == len(cells(line))
}

func (r *renderer) table(lines []string, i int) int {
	al := aligns(lines[i+1])
	row := func(line, tag string) {
		r.b.WriteString("<tr>")
		cs := cells(line)
		for k := range al {
			if al[k] != "" {
				r.b.WriteString("<" + tag + ` class="` + al[k] + `">`)
			} else {
				r.b.WriteString("<" + tag + ">")
			}
			if k < len(cs) {
				r.inline(cs[k])
			}
			r.b.WriteString("</" + tag + ">")
		}
		r.b.WriteString("</tr>")
	}
	r.b.WriteString(`<div class="tbl"><table><thead>`)
	row(lines[i], "th")
	r.b.WriteString("</thead><tbody>")
	j := i + 2
	for ; j < len(lines); j++ {
		t := strings.TrimSpace(lines[j])
		if t == "" || !strings.Contains(t, "|") {
			break
		}
		row(lines[j], "td")
	}
	r.b.WriteString("</tbody></table></div>")
	return j
}

// ── Inline ───────────────────────────────────────────────────────────────

// The inline pass works in stages. Code spans, escapes and links become
// placeholders first, a private-use character around an index into the
// HTML they stand for, so that the emphasis pass does not look inside them.
const (
	phOpen  = ''
	phClose = ''
)

type inl struct {
	r    *renderer
	html []string // what each placeholder shows
	raw  []string // the text it came from
}

func (r *renderer) inline(s string) {
	x := &inl{r: r}
	s = x.codeSpans(s)
	s = x.escapes(s)
	s = x.autolinks(s)
	s = x.links(s)
	s = x.bareURLs(s)
	x.emph(&r.b, s, 0)
}

func (x *inl) hold(h, raw string) string {
	x.html = append(x.html, h)
	x.raw = append(x.raw, raw)
	return string(phOpen) + strconv.Itoa(len(x.html)-1) + string(phClose)
}

// placeholder reads the placeholder at s[i:], returning its index and
// length, or -1.
func placeholder(s string, i int) (int, int) {
	if !strings.HasPrefix(s[i:], string(phOpen)) {
		return -1, 0
	}
	j := i + len(string(phOpen))
	k := strings.IndexRune(s[j:], phClose)
	if k < 0 {
		return -1, 0
	}
	n, err := strconv.Atoi(s[j : j+k])
	if err != nil {
		return -1, 0
	}
	return n, j + k + len(string(phClose)) - i
}

// unhold puts back the text that placeholders in s came from.
func (x *inl) unhold(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		if n, w := placeholder(s, i); n >= 0 && n < len(x.raw) {
			b.WriteString(x.raw[n])
			i += w
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

// codeSpans holds each run of backticks with the next run of the same
// length, and what is between them, as a code span.
func (x *inl) codeSpans(s string) string {
	type run struct{ at, n int }
	var runs []run
	for i := 0; i < len(s); {
		if s[i] != '`' {
			i++
			continue
		}
		j := i
		for j < len(s) && s[j] == '`' {
			j++
		}
		runs = append(runs, run{i, j - i})
		i = j
	}
	// next[k] is the next run as long as run k.
	next := make([]int, len(runs))
	last := map[int]int{}
	for k := len(runs) - 1; k >= 0; k-- {
		next[k] = -1
		if l, ok := last[runs[k].n]; ok {
			next[k] = l
		}
		last[runs[k].n] = k
	}
	var b strings.Builder
	pos := 0
	for k := 0; k < len(runs); k++ {
		if runs[k].at < pos || next[k] < 0 {
			continue
		}
		o, c := runs[k], runs[next[k]]
		code := strings.ReplaceAll(s[o.at+o.n:c.at], "\n", " ")
		if len(code) > 2 && code[0] == ' ' && code[len(code)-1] == ' ' && strings.Trim(code, " ") != "" {
			code = code[1 : len(code)-1]
		}
		b.WriteString(s[pos:o.at])
		b.WriteString(x.hold("<code>"+html.EscapeString(code)+"</code>", s[o.at:c.at+c.n]))
		pos = c.at + c.n
		k = next[k]
	}
	b.WriteString(s[pos:])
	return b.String()
}

// escapes holds a backslash and the punctuation after it as that character.
func (x *inl) escapes(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) && strings.IndexByte("!\"#$%&'()*+,-./:;<=>?@[\\]^_`{|}~", s[i+1]) >= 0 {
			b.WriteString(x.hold(html.EscapeString(s[i+1:i+2]), s[i+1:i+2]))
			i++
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// safe reports whether u is an address a link may go to.
func safe(u string) bool {
	if u == "" || len(u) > maxLink {
		return false
	}
	for _, r := range u {
		if r <= ' ' || r == 0x7f || r == phOpen || r == phClose {
			return false
		}
	}
	l := strings.ToLower(u)
	return strings.HasPrefix(l, "https://") || strings.HasPrefix(l, "http://") || strings.HasPrefix(l, "mailto:")
}

func link(u, text string) string {
	return `<a href="` + html.EscapeString(u) + `" rel="noopener noreferrer nofollow" target="_blank">` + text + "</a>"
}

// autolinks holds <https://example.com> as a link.
func (x *inl) autolinks(s string) string {
	if !strings.Contains(s, "<") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '<' {
			if k := strings.IndexAny(s[i+1:], "<> \n"); k > 0 && s[i+1+k] == '>' {
				if u := s[i+1 : i+1+k]; safe(u) {
					b.WriteString(x.hold(link(u, html.EscapeString(u)), s[i:i+k+2]))
					i += k + 1
					continue
				}
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// links holds [text](address "title") as a link, and ![text](address) too:
// a page shows no images from elsewhere, so an image is a link to it.
func (x *inl) links(s string) string {
	if !strings.Contains(s, "](") {
		return s
	}
	// match[i] is where the ] that closes the [ at i is.
	match := map[int]int{}
	var open []int
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '[':
			open = append(open, i)
		case ']':
			if len(open) > 0 {
				match[open[len(open)-1]] = i
				open = open[:len(open)-1]
			}
		}
	}
	var b strings.Builder
	pos := 0
	for i := 0; i < len(s); i++ {
		e, ok := match[i]
		if s[i] != '[' || !ok || e-i > maxLink || e+1 >= len(s) || s[e+1] != '(' || i < pos {
			continue
		}
		dest, end, ok := destination(s, e+2)
		if !ok {
			continue
		}
		start := i
		if i > 0 && s[i-1] == '!' && i-1 >= pos {
			start = i - 1
		}
		text := s[i+1 : e]
		u := x.unhold(dest)
		b.WriteString(s[pos:start])
		var inner strings.Builder
		x.emph(&inner, text, 1)
		if inner.Len() == 0 {
			inner.WriteString(html.EscapeString(u))
		}
		if safe(u) {
			b.WriteString(x.hold(link(u, inner.String()), s[start:end]))
		} else {
			b.WriteString(x.hold(inner.String(), s[start:end]))
		}
		pos = end
		i = end - 1
	}
	b.WriteString(s[pos:])
	return b.String()
}

// destination reads a link's address and optional title from s[i:], up to
// and including the closing parenthesis, and returns the address and where
// the link ends.
func destination(s string, i int) (string, int, bool) {
	for i < len(s) && s[i] == ' ' {
		i++
	}
	var dest string
	if i < len(s) && s[i] == '<' {
		k := strings.IndexAny(s[i+1:], ">\n")
		if k < 0 || s[i+1+k] != '>' {
			return "", 0, false
		}
		dest, i = s[i+1:i+1+k], i+k+2
	} else {
		depth, j := 0, i
		for ; j < len(s) && j-i <= maxLink; j++ {
			c := s[j]
			if c == ' ' || c == '\n' || (c == ')' && depth == 0) {
				break
			}
			if c == '(' {
				depth++
			} else if c == ')' {
				depth--
			}
		}
		dest, i = s[i:j], j
	}
	for i < len(s) && s[i] == ' ' {
		i++
	}
	if i < len(s) && (s[i] == '"' || s[i] == '\'') {
		k := strings.IndexByte(s[i+1:], s[i])
		if k < 0 || k > maxLink {
			return "", 0, false
		}
		i += k + 2
		for i < len(s) && s[i] == ' ' {
			i++
		}
	}
	if i >= len(s) || s[i] != ')' {
		return "", 0, false
	}
	return dest, i + 1, true
}

// bareURLs holds an address written as it is, such as https://example.com/x,
// as a link. Punctuation at its end belongs to the sentence.
func (x *inl) bareURLs(s string) string {
	if !strings.Contains(s, "http") {
		return s
	}
	var b strings.Builder
	pos := 0
	for i := 0; i < len(s); i++ {
		if s[i] != 'h' || (!strings.HasPrefix(s[i:], "https://") && !strings.HasPrefix(s[i:], "http://")) {
			continue
		}
		if i > 0 {
			if p, _ := utf8.DecodeLastRuneInString(s[:i]); unicode.IsLetter(p) || unicode.IsDigit(p) {
				continue
			}
		}
		j := i
		for j < len(s) && j-i < maxLink {
			r, w := utf8.DecodeRuneInString(s[j:])
			if r <= ' ' || r == '<' || r == '>' || r == '"' || r == phOpen || unicode.IsSpace(r) {
				break
			}
			j += w
		}
		for j > i {
			c := s[j-1]
			if strings.IndexByte(".,:;!?'*_~", c) >= 0 || (c == ')' && strings.Count(s[i:j], "(") < strings.Count(s[i:j], ")")) {
				j--
				continue
			}
			break
		}
		u := s[i:j]
		if host := u[strings.Index(u, "//")+2:]; host == "" || !nameByte(host[0]) || !safe(u) {
			continue
		}
		b.WriteString(s[pos:i])
		b.WriteString(x.hold(link(u, html.EscapeString(u)), u))
		pos = j
		i = j - 1
	}
	b.WriteString(s[pos:])
	return b.String()
}

// delim is a run of *, _ or ~ that may open or close emphasis.
type delim struct {
	at, n    int
	c        byte
	open     bool
	shut     bool
	nextShut int // the next run of the same character and length that may close
}

func flank(s string, at, n int, c byte) (open, shut bool) {
	before, after := ' ', ' '
	if at > 0 {
		before, _ = utf8.DecodeLastRuneInString(s[:at])
	}
	if at+n < len(s) {
		after, _ = utf8.DecodeRuneInString(s[at+n:])
	}
	open = !unicode.IsSpace(after)
	shut = !unicode.IsSpace(before)
	if c == '_' {
		// Not inside a word, so that snake_case_names stay as they are.
		open = open && !wordy(before)
		shut = shut && !wordy(after)
	}
	return open, shut
}

func wordy(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

// emph writes s, with its emphasis, strong and strikethrough, its
// placeholders and its mentions, as HTML.
func (x *inl) emph(b *strings.Builder, s string, depth int) {
	var ds []delim
	for i := 0; i < len(s); {
		c := s[i]
		if c != '*' && c != '_' && c != '~' {
			i++
			continue
		}
		j := i
		for j < len(s) && s[j] == c {
			j++
		}
		d := delim{at: i, n: j - i, c: c, nextShut: -1}
		d.open, d.shut = flank(s, i, d.n, c)
		if (c == '~' && d.n != 2) || d.n > 3 {
			d.open, d.shut = false, false
		}
		ds = append(ds, d)
		i = j
	}
	last := map[[2]int]int{}
	for k := len(ds) - 1; k >= 0; k-- {
		key := [2]int{int(ds[k].c), ds[k].n}
		if l, ok := last[key]; ok {
			ds[k].nextShut = l
		}
		if ds[k].shut {
			last[key] = k
		}
	}
	pos := 0
	for k := 0; k < len(ds); k++ {
		d := ds[k]
		// Each kind of run pairs with its nearest closer, so no kind nests in
		// itself and the depth stays below maxDepth; the check is a backstop.
		if d.at < pos || !d.open || d.nextShut < 0 || depth >= maxDepth {
			continue
		}
		e := ds[d.nextShut]
		if e.at == d.at+d.n {
			continue // nothing between them
		}
		x.text(b, s, pos, d.at)
		open, shut := tags(d.c, d.n)
		b.WriteString(open)
		x.emph(b, s[d.at+d.n:e.at], depth+1)
		b.WriteString(shut)
		pos = e.at + e.n
		k = d.nextShut
	}
	x.text(b, s, pos, len(s))
}

func tags(c byte, n int) (string, string) {
	switch {
	case c == '~':
		return "<del>", "</del>"
	case n == 1:
		return "<em>", "</em>"
	case n == 2:
		return "<strong>", "</strong>"
	}
	return "<strong><em>", "</em></strong>"
}

// text writes s[from:to], which holds no emphasis, as HTML: escaped, with
// line breaks, placeholders and mentions.
func (x *inl) text(b *strings.Builder, s string, from, to int) {
	for i := from; i < to; {
		if n, w := placeholder(s, i); n >= 0 && n < len(x.html) {
			b.WriteString(x.html[n])
			i += w
			continue
		}
		switch c := s[i]; c {
		case '\n':
			b.WriteString("<br>")
		case '@':
			if name := mention(s, i, to); name != "" && x.r.at != nil {
				if h := x.r.at(name); h != "" {
					b.WriteString(h)
					i += 1 + len(name)
					continue
				}
			}
			b.WriteByte(c)
		case '<', '>', '&', '"', '\'':
			b.WriteString(html.EscapeString(string(c)))
		default:
			b.WriteByte(c)
		}
		i++
	}
}

func nameByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_'
}

// mention returns the name mentioned at s[i], which is @, as the name
// package finds mentions: not after a name character or another @, and
// without - or _ at the end.
func mention(s string, i, to int) string {
	if i > 0 && (nameByte(s[i-1]) || s[i-1] == '@') {
		return ""
	}
	j := i + 1
	for j < to && nameByte(s[j]) {
		j++
	}
	n := strings.TrimRight(s[i+1:j], "-_")
	if n == "" || !(n[0] >= 'a' && n[0] <= 'z' || n[0] >= 'A' && n[0] <= 'Z' || n[0] >= '0' && n[0] <= '9') {
		return ""
	}
	return n
}

// detab turns the tabs that indent a line into four spaces each.
func detab(l string) string {
	if !strings.Contains(l, "\t") {
		return l
	}
	var b strings.Builder
	i := 0
	for ; i < len(l) && (l[i] == ' ' || l[i] == '\t'); i++ {
		if l[i] == '\t' {
			b.WriteString("    ")
		} else {
			b.WriteByte(' ')
		}
	}
	b.WriteString(l[i:])
	return b.String()
}
