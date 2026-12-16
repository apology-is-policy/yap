package md

import (
	"regexp"
	"strings"
	"testing"
	"time"
)

func at(name string) string {
	if name == "nobody" {
		return ""
	}
	return `<span class="mention">@` + name + `</span>`
}

func TestHTML(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		// Paragraphs: every line break shows.
		{"one\ntwo\n\nthree", "<p>one<br>two</p><p>three</p>"},
		{"  padded  ", "<p>padded</p>"},
		{"", ""},
		{"\f", ""},
		// Headings sit below the page's own.
		{"# Title\n## Sub\n###### Six", "<h3>Title</h3><h4>Sub</h4><h6>Six</h6>"},
		{"# Closed ##", "<h3>Closed</h3>"},
		{"#hashtag and #5", "<p>#hashtag and #5</p>"},
		// Emphasis, strong, strikethrough, and words with underscores.
		{"*a* _b_ **c** __d__ ***e*** ~~f~~", "<p><em>a</em> <em>b</em> <strong>c</strong> <strong>d</strong> <strong><em>e</em></strong> <del>f</del></p>"},
		{"snake_case_name and file_name.go", "<p>snake_case_name and file_name.go</p>"},
		{"foo_bar_ baz and _foo_bar", "<p>foo_bar_ baz and _foo_bar</p>"},
		{"**Note:** see *this **one** too*", "<p><strong>Note:</strong> see <em>this <strong>one</strong> too</em></p>"},
		{"a * b * c and 2 ** 3", "<p>a * b * c and 2 ** 3</p>"},
		{"**unclosed and ~single~", "<p>**unclosed and ~single~</p>"},
		// Code spans come first and hold their text as it is.
		{"run `go test ./...` and ``a ` b``", "<p>run <code>go test ./...</code> and <code>a ` b</code></p>"},
		{"`<b>*x*</b>` @alice", `<p><code>&lt;b&gt;*x*&lt;/b&gt;</code> <span class="mention">@alice</span></p>`},
		{"`unclosed", "<p>`unclosed</p>"},
		// Escapes.
		{`\*not\* \_this\_ \[x\](y)`, "<p>*not* _this_ [x](y)</p>"},
		// Fenced code.
		{"```go\nfunc main() {\n\t<x>\n}\n```\nafter", "<pre><code>func main() {\n    &lt;x&gt;\n}</code></pre><p>after</p>"},
		{"~~~\n```\n~~~", "<pre><code>```</code></pre>"},
		{"```\nnever closed", "<pre><code>never closed</code></pre>"},
		// Lists, nested, numbered, tasks, and text that wraps an item.
		{"- a\n- b\n  - c\n- d", "<ul><li><p>a</p></li><li><p>b</p><ul><li><p>c</p></li></ul></li><li><p>d</p></li></ul>"},
		{"1. one\n2. two\n\n3. three", "<ol><li><p>one</p></li><li><p>two</p></li><li><p>three</p></li></ol>"},
		{"3) three\n4) four", `<ol start="3"><li><p>three</p></li><li><p>four</p></li></ol>`},
		{"- [ ] open\n- [x] done", `<ul><li><span class="task">☐</span> <p>open</p></li><li><span class="task done">☑</span> <p>done</p></li></ul>`},
		{"- item that\nwraps", "<ul><li><p>item that<br>wraps</p></li></ul>"},
		{"Steps:\n- a\n- b", "<p>Steps:</p><ul><li><p>a</p></li><li><p>b</p></li></ul>"},
		{"2024. was a year\nand 1999 too", "<ol start=\"2024\"><li><p>was a year<br>and 1999 too</p></li></ol>"},
		{"so\n2024. stays", "<p>so<br>2024. stays</p>"},
		{"-5 degrees\n+1 from me", "<p>-5 degrees<br>+1 from me</p>"},
		// Quotes and rules.
		{"> quoted\n> > deeper\n\nafter", "<blockquote><p>quoted</p><blockquote><p>deeper</p></blockquote></blockquote><p>after</p>"},
		{"above\n---\n* * *", "<p>above</p><hr><hr>"},
		// Tables.
		{"| Name | N |\n|:--|--:|\n| `a\\|b` | 1 |\n| c |", `<div class="tbl"><table><thead><tr><th class="l">Name</th><th class="r">N</th></tr></thead><tbody><tr><td class="l"><code>a|b</code></td><td class="r">1</td></tr><tr><td class="l">c</td><td class="r"></td></tr></tbody></table></div>`},
		{"a | b\n--|--", "<div class=\"tbl\"><table><thead><tr><th>a</th><th>b</th></tr></thead><tbody></tbody></table></div>"},
		{"a | b\n---", "<p>a | b</p><hr>"},
		// Links.
		{"[Yap](https://example.com/a_b?x=1&y=2 \"t\")", `<p><a href="https://example.com/a_b?x=1&amp;y=2" rel="noopener noreferrer nofollow" target="_blank">Yap</a></p>`},
		{"see https://ci.example/run/42_x.", `<p>see <a href="https://ci.example/run/42_x" rel="noopener noreferrer nofollow" target="_blank">https://ci.example/run/42_x</a>.</p>`},
		{"(at http://jenkins/job/1)", `<p>(at <a href="http://jenkins/job/1" rel="noopener noreferrer nofollow" target="_blank">http://jenkins/job/1</a>)</p>`},
		{"<https://x.example> and <b>", `<p><a href="https://x.example" rel="noopener noreferrer nofollow" target="_blank">https://x.example</a> and &lt;b&gt;</p>`},
		{"![logo](https://x.example/l.png)", `<p><a href="https://x.example/l.png" rel="noopener noreferrer nofollow" target="_blank">logo</a></p>`},
		{"[**bold** `c`](https://x.example/(p))", `<p><a href="https://x.example/(p)" rel="noopener noreferrer nofollow" target="_blank"><strong>bold</strong> <code>c</code></a></p>`},
		{"[docs](docs/DESIGN.md)", "<p>docs</p>"},
		{"[not a link] (x)", "<p>[not a link] (x)</p>"},
		{"`https://x.example` stays code", "<p><code>https://x.example</code> stays code</p>"},
		// Mentions, as the name package finds them.
		{"@alice, @bob- and mail@example.com @@x (@carol) @nobody", `<p><span class="mention">@alice</span>, <span class="mention">@bob</span>- and mail@example.com @@x (<span class="mention">@carol</span>) @nobody</p>`},
		// The characters the renderer marks its work with are text too.
		{"\uE0000\uE001 `x`", "<p>\uFFFD0\uFFFD <code>x</code></p>"},
		// Raw HTML is text.
		{`<script>alert("x")</script>`, "<p>&lt;script&gt;alert(&#34;x&#34;)&lt;/script&gt;</p>"},
	} {
		if got := HTML(c.in, at); got != c.want {
			t.Errorf("HTML(%q)\n got: %s\nwant: %s", c.in, got, c.want)
		}
	}
}

// TestRefused: addresses that could run script or load something are never
// links, however they are written.
func TestRefused(t *testing.T) {
	for _, in := range []string{
		"[x](javascript:alert(1))", "[x](JaVaScRiPt:alert(1))", "[x](  javascript:alert(1))",
		"[x](data:text/html,<script>alert(1)</script>)", "[x](vbscript:msgbox)", "[x](file:///etc/passwd)",
		"<javascript:alert(1)>", "[x](&#106;avascript:alert(1))", "[x](java\nscript:alert(1))",
		"![x](javascript:alert(1))",
		"javascript:alert(1)", "[x](//evil.example/)",
	} {
		got := HTML(in, nil)
		if strings.Contains(got, "<a ") {
			t.Errorf("HTML(%q) = %s", in, got)
		}
		checkSafe(t, in, got)
	}
	// A quote mark cannot carry an attribute in: the address before it may be
	// a link, and the rest is text.
	in := `[x](https://a.example/" onmouseover="alert(1))`
	checkSafe(t, in, HTML(in, nil))
}

var (
	tagRE   = regexp.MustCompile(`^<(/?)(p|br|h3|h4|h5|h6|hr|blockquote|ul|ol|li|pre|code|em|strong|del|a|div|table|thead|tbody|tr|th|td|span)((?: [a-z]+="[^"<>]*")*)>`)
	attrRE  = regexp.MustCompile(` ([a-z]+)="([^"<>]*)"`)
	attrsOK = map[string]bool{"href": true, "rel": true, "target": true, "start": true, "class": true}
)

// checkSafe fails unless out has only the tags and attributes the package
// promises, links only to http, https and mailto, and no < that starts
// anything else.
func checkSafe(t *testing.T, in, out string) {
	t.Helper()
	for i := 0; i < len(out); i++ {
		if out[i] != '<' {
			continue
		}
		m := tagRE.FindStringSubmatch(out[i:])
		if m == nil {
			t.Fatalf("HTML(%q): unexpected markup at %d: %.40q", in, i, out[i:])
		}
		for _, a := range attrRE.FindAllStringSubmatch(m[3], -1) {
			if !attrsOK[a[1]] {
				t.Fatalf("HTML(%q): attribute %s", in, a[1])
			}
			if a[1] == "href" {
				l := strings.ToLower(a[2])
				if !strings.HasPrefix(l, "https://") && !strings.HasPrefix(l, "http://") && !strings.HasPrefix(l, "mailto:") {
					t.Fatalf("HTML(%q): href %q", in, a[2])
				}
			}
		}
		i += len(m[0]) - 1
	}
}

func FuzzHTML(f *testing.F) {
	for _, s := range []string{
		"# h\n\n- a\n  - b\n> q\n```\nc\n```\n| a | b |\n|---|:-:|\n| 1 | 2 |",
		"**a** _b_ `c` [d](https://e.example) <https://f.example> https://g.example @h \\* ~~i~~",
		"[x](javascript:alert(1)) <script>x</script> ![i](data:x)",
		"" + "0 [1](https://x.example)",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		checkSafe(t, s, HTML(s, at))
	})
}

// TestDepth: quotes and lists nested deeper than maxDepth show as text.
func TestDepth(t *testing.T) {
	q := HTML(strings.Repeat("> ", maxDepth+4)+"x", nil)
	if n := strings.Count(q, "<blockquote>"); n != maxDepth || !strings.Contains(q, "<p>&gt; &gt; &gt; &gt; x</p>") {
		t.Errorf("%d quotes: %s", n, q)
	}
	var b strings.Builder
	for i := range maxDepth + 4 {
		b.WriteString(strings.Repeat("  ", i) + "- x\n")
	}
	if l := HTML(b.String(), nil); strings.Count(l, "<ul>") != maxDepth {
		t.Errorf("%d lists: %s", strings.Count(l, "<ul>"), l)
	}
}

// TestHostile: text built to make a renderer go back over itself again and
// again still renders quickly.
func TestHostile(t *testing.T) {
	const n = 32000
	for name, in := range map[string]string{
		"brackets": strings.Repeat("[", n),
		"links":    strings.Repeat("[a](", n/4),
		"stars":    strings.Repeat("*a ", n/3),
		"unders":   strings.Repeat("_a _", n/4),
		"ticks":    strings.Repeat("`", n/2) + strings.Repeat("x`", n/4),
		"tick runs": func() string {
			var b strings.Builder
			for i := 1; b.Len() < n; i++ {
				b.WriteString(strings.Repeat("`", i%40+1) + "x")
			}
			return b.String()
		}(),
		"angles": strings.Repeat("<https://a", n/10),
		"urls":   strings.Repeat("https://a.example/", n/18),
		"quotes": strings.Repeat(">", n),
		"nested": func() string {
			var b strings.Builder
			for i := 0; b.Len() < n; i++ {
				b.WriteString(strings.Repeat(" ", i%200) + "- x\n")
			}
			return b.String()
		}(),
		"tables":     strings.Repeat("|", n/2) + "\n" + strings.Repeat("|-", n/4),
		"mentions":   strings.Repeat("@a", n/2),
		"emphasis":   strings.Repeat("***a ", n/5) + strings.Repeat(" a***", n/5),
		"strikes":    strings.Repeat("~~", n/2),
		"lines":      strings.Repeat("a\n", n/2),
		"list items": strings.Repeat("1. x\n", n/5),
		"deep": func() string {
			var b strings.Builder
			for i := 0; b.Len() < n; i++ {
				b.WriteString(strings.Repeat(" ", 2*i) + "- x\n")
			}
			return b.String()
		}(),
	} {
		start := time.Now()
		out := HTML(in, at)
		if d := time.Since(start); d > 500*time.Millisecond {
			t.Errorf("%s: %v", name, d)
		}
		checkSafe(t, name, out)
	}
}
