package cli

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/bronto-community/bronto-cli/internal/termsafe"
)

// summaryMaxLines caps the agent's closing summary in the animated renderer.
const summaryMaxLines = 12

// Private-use runes that mark style toggles while a line is wrapped, so
// they take no width.
const (
	mdBold = ''
	mdCode = ''
)

var (
	mdHeading = regexp.MustCompile(`^\s{0,3}#{1,6}\s+`)
	mdBullet  = regexp.MustCompile(`^(\s*)[-*+]\s+`)
	mdNumbed  = regexp.MustCompile(`^(\s*\d+[.)])\s+`)
	mdFence   = regexp.MustCompile("^\\s*(```|~~~)")
	mdLink    = regexp.MustCompile(`\[([^\]]+)\]\(([^)]+)\)`)
	mdBoldRe  = regexp.MustCompile(`(\*\*|__)(.+?)(\*\*|__)`)
	mdCodeRe  = regexp.MustCompile("`([^`]+)`")
)

// agentSummaryLines renders the agent's Markdown summary for a terminal
// width cells wide: emphasis as bold, code dim, bullets as •, headings
// bold, wrapped with a two-space indent, at most limit lines.
func agentSummaryLines(md string, width, limit int) []string {
	md = strings.ReplaceAll(termsafe.Text(strings.TrimSpace(md)), "\r\n", "\n")
	avail := max(width-3, 20)
	var out []string
	inFence := false
	blank := false
	for _, raw := range strings.Split(md, "\n") {
		raw = strings.TrimRight(raw, " \t")
		if mdFence.MatchString(raw) {
			inFence = !inFence
			continue
		}
		if inFence {
			out = append(out, "  "+paint(sgrDim, "  "+raw))
			continue
		}
		if raw == "" {
			if !blank && len(out) > 0 {
				out = append(out, "")
			}
			blank = true
			continue
		}
		blank = false
		indent, lead, text := "", "", raw
		switch {
		case mdHeading.MatchString(raw):
			text = strings.TrimRight(mdHeading.ReplaceAllString(raw, ""), " #")
			text = string(mdBold) + text + string(mdBold)
		case mdBullet.MatchString(raw):
			m := mdBullet.FindStringSubmatch(raw)
			indent = m[1]
			lead, text = "• ", raw[len(m[0]):]
		case mdNumbed.MatchString(raw):
			m := mdNumbed.FindStringSubmatch(raw)
			indent = m[1][:len(m[1])-len(strings.TrimLeft(m[1], " "))]
			lead, text = strings.TrimLeft(m[1], " ")+" ", raw[len(m[0]):]
		}
		text = mdLink.ReplaceAllString(text, "$1 ($2)")
		text = mdBoldRe.ReplaceAllString(text, string(mdBold)+"$2"+string(mdBold))
		text = mdCodeRe.ReplaceAllString(text, string(mdCode)+"$1"+string(mdCode))
		first := "  " + indent + lead
		rest := strings.Repeat(" ", len([]rune(first)))
		out = append(out, wrapStyled(text, first, rest, avail+2)...)
	}
	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	if len(out) > limit {
		more := len(out) - (limit - 1)
		out = append(out[:limit-1], "  "+paint(sgrDim, fmt.Sprintf("… %d more %s", more, plural(more, "line", "lines"))))
	}
	return out
}

// wrapStyled wraps text (with style toggles) at width cells, prefixing the
// first line with first and the others with rest, and renders the toggles.
func wrapStyled(text, first, rest string, width int) []string {
	var lines []string
	var cur strings.Builder
	cells := 0
	prefix := first
	var bold, code bool
	flush := func() {
		lines = append(lines, prefix+renderToggles(cur.String(), &bold, &code))
		cur.Reset()
		cells = 0
		prefix = rest
	}
	for _, word := range strings.Fields(text) {
		w := 0
		for _, r := range word {
			if r != mdBold && r != mdCode {
				w += runeCells(r)
			}
		}
		if cells > 0 && len([]rune(prefix))+cells+1+w > width {
			flush()
		}
		if cells > 0 {
			cur.WriteByte(' ')
			cells++
		}
		cur.WriteString(word)
		cells += w
	}
	if cells > 0 || len(lines) == 0 {
		flush()
	}
	return lines
}

// renderToggles turns a line's style toggles into SGR codes. bold and
// code carry over from the previous line: the line reopens them and
// always ends reset.
func renderToggles(s string, bold, code *bool) string {
	var b strings.Builder
	apply := func() {
		b.WriteString(mascotReset)
		if *bold {
			b.WriteString(sgrBold)
		}
		if *code {
			b.WriteString(sgrDim)
		}
	}
	if *bold || *code {
		apply()
	}
	for _, r := range s {
		switch r {
		case mdBold:
			*bold = !*bold
			apply()
		case mdCode:
			*code = !*code
			apply()
		default:
			b.WriteRune(r)
		}
	}
	if *bold || *code {
		b.WriteString(mascotReset)
	}
	return b.String()
}
