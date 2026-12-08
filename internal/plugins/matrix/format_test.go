package matrix

import (
	"strings"
	"testing"

	"github.com/yuin/goldmark/ast"
)

func TestFormatHTML(t *testing.T) {
	for _, tc := range []struct {
		name     string
		markdown string
		want     string
	}{
		{"empty", "", ""},
		{"text", "Hallo\n", "<p>Hallo</p>"},
		{"emphasis", "**fett** und *kursiv*", "<p><strong>fett</strong> und <em>kursiv</em></p>"},
		{"strikethrough", "~~weg~~", "<p><del>weg</del></p>"},
		{"code span", "`a < b`", "<p><code>a &lt; b</code></p>"},
		{"code block", "```go\nx := 1 < 2\n```\n", `<pre><code class="language-go">x := 1 &lt; 2` + "\n</code></pre>"},
		{"heading", "# Titel", "<h1>Titel</h1>"},
		{"unordered list", "- a\n- b\n", "<ul><li>a</li><li>b</li></ul>"},
		{"ordered list", "1. a\n2. b\n", "<ol><li>a</li><li>b</li></ol>"},
		{"quote", "> zitat\n", "<blockquote><p>zitat</p></blockquote>"},
		{"link", "[Beispiel](https://example.org)\n", `<p><a href="https://example.org">Beispiel</a></p>`},
		{"relative link", "[relativ](/pfad)\n", "<p>relativ</p>"},
		{"script link", "[böse](javascript:alert(1))\n", "<p>böse</p>"},
		{"escaped text", "a & b < c\n", "<p>a &amp; b &lt; c</p>"},
		{"raw html", "<b>roh</b>\n", "<p>&lt;b&gt;roh&lt;/b&gt;</p>"},
		{"table", "| a | b |\n|---|---|\n| 1 | 2 |\n", "<table><thead><tr><th>a</th><th>b</th></tr></thead><tbody><tr><td>1</td><td>2</td></tr></tbody></table>"},
		{"soft break", "a\nb\n", "<p>a<br>b</p>"},
		{"hard break", "a  \nb\n", "<p>a<br>b</p>"},
		{"indented code", "    x := 1\n", "<pre><code>x := 1\n</code></pre>"},
		{"thematic break", "---\n", "<hr>"},
		{"multiline html block", "<div>\nsecond\n</div>\n", "<p>&lt;div&gt;\n<br>second\n<br>&lt;/div&gt;\n</p>"},
		{"ordered list start", "3. third\n", `<ol start="3"><li>third</li></ol>`},
		{"long language fence", "```abcdefghijklmnopqrstuvwxyz123456\nx\n```\n", `<pre><code class="language-abcdefghijklmnopqrstuvwx">x` + "\n</code></pre>"},
		{"autolink", "<https://example.org>\n", `<p><a href="https://example.org">https://example.org</a></p>`},
		{"image with alt", "![my *alt*](https://example.org/a.png)\n", `<p><a href="https://example.org/a.png">my alt</a></p>`},
		{"image without alt", "![](https://example.org/a.png)\n", `<p><a href="https://example.org/a.png">https://example.org/a.png</a></p>`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := formatHTML(tc.markdown); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// An answer's HTML stays within what Matrix permits clients to render: no tag
// outside the subset, and no attribute that could carry script.
func TestFormatHTMLStaysInThePermittedSubset(t *testing.T) {
	for _, markdown := range []string{
		"<script>alert(1)</script>",
		"<img src=x onerror=alert(1)>",
		"[x](javascript:alert(1))",
		"<a href=\"javascript:alert(1)\">x</a>",
		"<div style=\"width:100%\">x</div>",
	} {
		got := formatHTML(markdown)
		for _, forbidden := range []string{"<script", "<img", "<a ", "<div ", `<a href="javascript`, `<img src=`} {
			if strings.Contains(got, forbidden) {
				t.Errorf("%q: %q carries %q", markdown, got, forbidden)
			}
		}
	}
}

func TestHTMLRendererASTFallbacks(t *testing.T) {
	var r htmlRenderer
	doc := ast.NewDocument()
	p := ast.NewParagraph()
	p.AppendChild(p, ast.NewString([]byte("hi")))
	doc.AppendChild(doc, p)
	r.block(doc)
	if got := r.buf.String(); got != "<p>hi</p>" {
		t.Fatalf("block default/String = %q", got)
	}

	r.buf.Reset()
	wrap := ast.NewParagraph()
	wrap.AppendChild(wrap, ast.NewString([]byte("in")))
	r.inline(wrap)
	if got := r.buf.String(); got != "in" {
		t.Fatalf("inline default = %q", got)
	}

	r.buf.Reset()
	span := ast.NewCodeSpan()
	span.AppendChild(span, ast.NewString([]byte("a<b")))
	em := ast.NewEmphasis(1)
	em.AppendChild(em, ast.NewString([]byte("&c")))
	span.AppendChild(span, em)
	r.codeText(span)
	if got := r.buf.String(); got != "a&lt;b&amp;c" {
		t.Fatalf("codeText = %q", got)
	}
	if got := r.plain(span); got != "a<b&c" {
		t.Fatalf("plain = %q", got)
	}
}
