package prompt

import (
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

// Elements are read where CommonMark passes HTML through: in HTML blocks, and
// as the parser reads raw HTML in text. Compaction never leaves open one that
// what it moves closes.

// htmlTag is a start or end tag of the Task.
type htmlTag struct {
	at, end int
	name    string
	closing bool
	block   int // the index of the HTML block holding it, or -1
}

// tagPair is an element closed by its own end tag: the indexes of the two.
type tagPair struct{ open, close int }

// rawTextElements hold text, not tags, up to their own end tag.
var rawTextElements = map[string]bool{"script": true, "style": true, "textarea": true, "title": true, "xmp": true, "iframe": true, "noembed": true, "noframes": true}

// voidElements have no end tag.
var voidElements = map[string]bool{"area": true, "base": true, "br": true, "col": true, "embed": true, "hr": true, "img": true, "input": true, "keygen": true, "link": true, "meta": true, "param": true, "source": true, "track": true, "wbr": true}

// sourceText is lines of the Task joined without what holds them, and where
// each came from.
type sourceText struct {
	text            string
	starts, offsets []int
}

func (d *taskDocument) sourceOf(lines []text.Segment) sourceText {
	var s sourceText
	var b strings.Builder
	for _, line := range lines {
		s.starts, s.offsets = append(s.starts, b.Len()), append(s.offsets, line.Start)
		b.WriteString(d.content[line.Start:line.Stop])
	}
	s.text = b.String()
	return s
}

// at returns where in the Task the byte at i of the text is.
func (s sourceText) at(i int) int {
	line := sort.SearchInts(s.starts, i+1) - 1
	return s.offsets[line] + i - s.starts[line]
}

func segments(lines *text.Segments) []text.Segment {
	out := make([]text.Segment, lines.Len())
	for i := range out {
		out[i] = lines.At(i)
	}
	return out
}

// addBlockTags records the tags of an HTML block, the one last recorded.
func (d *taskDocument) addBlockTags(node *ast.HTMLBlock) {
	lines := segments(node.Lines())
	if node.HasClosure() {
		lines = append(lines, node.ClosureLine)
	}
	source := d.sourceOf(lines)
	block := len(d.blocks) - 1
	d.addEmitted(source, 0, len(source.text), block)
	scanHTML(source.text, "", func(name string, closing bool, from, to int) {
		d.tags = append(d.tags, htmlTag{source.at(from), source.at(to-1) + 1, name, closing, block})
	})
}

// htmlSpace is what HTML reads as blank space, which ends a tag name.
const htmlSpace = " \t\r\n\f"

// rawEnder matches an end tag of a raw-text element, which ends it wherever it
// is emitted, even in a comment or an attribute.
var rawEnder = regexp.MustCompile(`(?i)</(script|style|textarea|title|xmp|iframe|noembed|noframes)(?:[ \t\r\n\f/>]|$)`)

// unreadable names the elements where HTML closes by rules not read here:
// foreign content, whose CDATA and text elements differ, and those that stop
// an end tag closing elements around them.
var unreadable = map[string]bool{"applet": true, "caption": true, "frameset": true, "marquee": true, "math": true, "object": true, "plaintext": true, "select": true, "svg": true, "table": true, "tbody": true, "td": true, "template": true, "tfoot": true, "th": true, "thead": true, "tr": true}

// quotedEndTag matches an end tag with a quoted attribute value, which can
// hold what looks like its end.
var quotedEndTag = regexp.MustCompile(`</[a-zA-Z][^ \t\r\n\f/>]*[ \t\r\n\f/][^>]*=[ \t\r\n\f]*["']`)

// addEmitted records, from HTML emitted as written, the raw-text end tags, and
// whether any of it ends where it is not read to.
func (d *taskDocument) addEmitted(source sourceText, from, to, block int) {
	html := source.text[from:to]
	d.unverified = d.unverified || quotedEndTag.MatchString(html)
	// next is the first ">" from the last end tag looked at.
	next := -1
	for _, match := range rawEnder.FindAllStringSubmatchIndex(html, -1) {
		if next < match[0] {
			if next = strings.IndexByte(html[match[0]:], '>'); next < 0 {
				next = len(html)
			} else {
				next += match[0]
			}
		}
		end := min(next+1, len(html))
		d.rawEnders = append(d.rawEnders, htmlTag{source.at(from + match[0]), source.at(from+end-1) + 1, asciiLower(html[match[2]:match[3]]), true, block})
	}
}

// addRawHTML records the tag of raw HTML in a block of text.
func (d *taskDocument) addRawHTML(node *ast.RawHTML) {
	if node.Segments.Len() == 0 {
		return
	}
	// An image's label is written as its text, without its HTML.
	for parent := node.Parent(); parent != nil && parent.Type() == ast.TypeInline; parent = parent.Parent() {
		if parent.Kind() == ast.KindImage {
			return
		}
	}
	source := d.sourceOf(segments(node.Segments))
	d.addEmitted(source, 0, len(source.text), -1)
	scanHTML(source.text, "", func(name string, closing bool, from, to int) {
		d.tags = append(d.tags, htmlTag{source.at(from), source.at(to-1) + 1, name, closing, -1})
	})
}

// addText records the code spans and comments of a block of text that hold a
// "<", which cut apart could read as a tag, and the tags of a block too long
// for the parser, as inlineTags reads them. That reads no link or image, so in
// a long block that may hold one, an end tag may be part of it.
func (d *taskDocument) addText(node ast.Node) {
	lines := segments(node.Lines())
	if !slices.ContainsFunc(lines, func(line text.Segment) bool {
		return strings.IndexByte(d.content[line.Start:line.Stop], '<') >= 0
	}) {
		return
	}
	source := d.sourceOf(lines)
	long := longerThan(node.Lines(), maxInlineBlock)
	inlineTags(source.text, func(name string, closing bool, from, to int) {
		if long {
			d.addEmitted(source, from, to, -1)
			d.tags = append(d.tags, htmlTag{source.at(from), source.at(to-1) + 1, name, closing, -1})
		}
	}, func(from, to int) {
		// A comment is emitted as written, a code span escaped.
		if long && source.text[from] == '<' {
			d.addEmitted(source, from, to, -1)
		}
		if strings.IndexByte(source.text[from:to], '<') >= 0 {
			d.unsplit = append(d.unsplit, byteRange{source.at(from), source.at(to-1) + 1})
		}
	})
	if long && linkStart.MatchString(source.text) {
		for _, match := range endTagName.FindAllStringSubmatch(source.text, -1) {
			d.longClosers = append(d.longClosers, asciiLower(match[1]))
		}
	}
}

// linkStart matches what a link or image, inline or by reference, needs.
var linkStart = regexp.MustCompile(`\]\(|\]\[|!\[`)

// endTagName matches what an end tag could be written as.
var endTagName = regexp.MustCompile(`</([a-zA-Z][a-zA-Z0-9-]*)`)

// findUnverified marks a Task where HTML closes by rules not read here, or
// where a link or image in a long block may hold the end tag of an element it
// opens.
func (d *taskDocument) findUnverified() {
	d.unverified = d.unverified || slices.ContainsFunc(d.tags, func(tag htmlTag) bool { return unreadable[tag.name] })
	if len(d.longClosers) == 0 {
		return
	}
	opened := map[string]bool{}
	for _, tag := range d.tags {
		opened[tag.name] = opened[tag.name] || !tag.closing && !voidElements[tag.name]
	}
	d.unverified = d.unverified || slices.ContainsFunc(d.longClosers, func(name string) bool { return opened[name] })
}

// pairTags matches each end tag with the innermost open element of its name,
// and records the elements no end tag of their own closes. A raw-text element
// ends at the first of its end tags emitted, with all up to there text; one
// nothing closes breaks the Task however it is read, so it hides nothing.
func (d *taskDocument) pairTags() {
	slices.SortFunc(d.rawEnders, func(a, b htmlTag) int { return a.at - b.at })
	// The raw-text end tags of each name, and the next not yet passed.
	enders := map[string][]htmlTag{}
	for _, tag := range d.rawEnders {
		enders[tag.name] = append(enders[tag.name], tag)
	}
	next := map[string]int{}
	open := map[string][]int{}
	text := -1 // where the raw text of the last raw-text element ends
	for i, tag := range d.tags {
		if tag.at <= text {
			continue
		}
		if !tag.closing && rawTextElements[tag.name] {
			list, n := enders[tag.name], next[tag.name]
			for n < len(list) && list[n].at < tag.end {
				n++
			}
			if next[tag.name] = n; n < len(list) {
				// A comment in a script changes which end tag ends it, which
				// is not read here.
				if tag.name == "script" && strings.Contains(d.content[tag.end:list[n].at], "<!--") {
					d.unverified = true
				}
				d.tags = append(d.tags, list[n])
				d.pairs = append(d.pairs, tagPair{i, len(d.tags) - 1})
				text = list[n].at
				continue
			}
		}
		stack := open[tag.name]
		switch {
		case !tag.closing:
			if !voidElements[tag.name] {
				open[tag.name] = append(stack, i)
			}
		case len(stack) > 0:
			d.pairs = append(d.pairs, tagPair{stack[len(stack)-1], i})
			open[tag.name] = stack[:len(stack)-1]
		}
	}
	for _, stack := range open {
		for _, i := range stack {
			d.unclosed = append(d.unclosed, d.tags[i].at)
		}
	}
	slices.Sort(d.unclosed)
}

// byteRange is a part of the Task.
type byteRange struct{ start, end int }

// htmlSpans returns, in order, the ranges from from on that a cut must not end
// inside: each HTML block no line closes, each element opened before to, from
// the line opening it through the one closing it, and what reads as markup cut
// apart: a code span, comment or link definition holding it.
func (d taskDocument) htmlSpans(from, to int) []byteRange {
	lines := []int{0}
	for i := range len(d.content) {
		if d.content[i] == '\n' {
			lines = append(lines, i+1)
		}
	}
	lineStartOf := func(at int) int { return lines[sort.SearchInts(lines, at+1)-1] }
	lineEndOf := func(at int) int {
		if i := sort.SearchInts(lines, at+1); i < len(lines) {
			return lines[i]
		}
		return len(d.content)
	}
	var spans []byteRange
	for _, pair := range d.pairs {
		o, c := d.tags[pair.open], d.tags[pair.close]
		// A block closed by its own element is closed by the line a cut inside
		// it adds.
		if o.at < from || o.at >= to || o.block >= 0 && o.block == c.block && d.blocks[o.block].raw == o.name {
			continue
		}
		spans = append(spans, byteRange{lineStartOf(o.at), lineEndOf(c.end - 1)})
	}
	i := sort.Search(len(d.blocks), func(n int) bool { return d.blocks[n].start >= from })
	for _, block := range d.blocks[i:] {
		if block.start >= to {
			break
		}
		if block.html && block.raw == "" {
			spans = append(spans, byteRange{block.start, block.end})
		}
	}
	j := sort.Search(len(d.unsplit), func(n int) bool { return d.unsplit[n].start >= from })
	for _, whole := range d.unsplit[j:] {
		if whole.start >= to {
			break
		}
		spans = append(spans, whole)
	}
	slices.SortFunc(spans, func(a, b byteRange) int { return a.start - b.start })
	var merged []byteRange
	for _, span := range spans {
		if n := len(merged); n > 0 && span.start < merged[n-1].end {
			merged[n-1].end = max(merged[n-1].end, span.end)
			continue
		}
		merged = append(merged, span)
	}
	return merged
}

// spanStart returns at, or the start of the range of spans it is inside.
func spanStart(spans []byteRange, at int) int {
	i := sort.Search(len(spans), func(n int) bool { return spans[n].end > at })
	if i < len(spans) && spans[i].start < at {
		return spans[i].start
	}
	return at
}

// unquotedLines returns the lines of text without their first quotes block
// quote markers.
func unquotedLines(text string, quotes int) string {
	var b strings.Builder
	for line := range strings.Lines(text) {
		b.WriteString(unquoted(line, quotes))
	}
	return b.String()
}

// asciiLower lowercases without changing the length of any text.
func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

// endsInTag reports whether html ends inside a tag or comment, or inside an
// element holding only text other than closed, which what follows would then
// be part of.
func endsInTag(html, closed string) bool {
	return scanHTML(html, closed, func(string, bool, int, int) {})
}

// scanHTML calls tag for each start and end tag of html, with the range of
// the tag, and reports what endsInTag does.
func scanHTML(html, closed string, tag func(name string, closing bool, from, to int)) bool {
	length := len(html)
	html = asciiLower(html)
	// unterminated marks a raw-text element html does not close; its end tag
	// is looked for once.
	unterminated := false
	missing := map[string]bool{}
	for {
		at := strings.IndexByte(html, '<')
		if at < 0 {
			return unterminated
		}
		html = html[at+1:]
		start := length - len(html) - 1
		if comment, ok := strings.CutPrefix(html, "!--"); ok {
			end := strings.Index(comment, "-->")
			if end < 0 {
				return true
			}
			html = comment[end+len("-->"):]
			continue
		}
		if html == "" || !isASCIILetter(html[0]) && !strings.ContainsRune("/!?", rune(html[0])) {
			continue // the "<" is text
		}
		end := tagEnd(html)
		if end < 0 {
			return true
		}
		name, closing := strings.CutPrefix(html[:end], "/")
		if after := strings.IndexAny(name, htmlSpace+"/>"); after >= 0 {
			name = name[:after]
		}
		html = html[end:]
		if name != "" && isASCIILetter(name[0]) {
			tag(name, closing, start, length-len(html))
		}
		if !closing && rawTextElements[name] {
			if !missing[name] {
				if text := endTagAt(html, name); text >= 0 {
					html = html[text:]
					continue
				}
				missing[name] = true
			}
			// What closes it holds the rest as text. Otherwise the pairing
			// decides what the tags after it are.
			if name == closed {
				return unterminated
			}
			unterminated = true
		}
	}
}

// endTagAt returns where html first holds the end tag of name, or -1: a longer
// name is another's.
func endTagAt(html, name string) int {
	for from := 0; ; {
		at := strings.Index(html[from:], "</"+name)
		if at < 0 {
			return -1
		}
		at += from
		if after := at + len("</") + len(name); after == len(html) || strings.IndexByte(htmlSpace+"/>", html[after]) >= 0 {
			return at
		}
		from = at + 1
	}
}

func isASCIILetter(c byte) bool { return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' }

// tagEnd returns the offset after the ">" ending the tag html begins in, past
// quoted attribute values, or -1.
func tagEnd(html string) int {
	quote, equals := byte(0), false
	for i := 0; i < len(html); i++ {
		switch c := html[i]; {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '>':
			return i + 1
		case equals && (c == '"' || c == '\''):
			quote, equals = c, false
		case c == '=':
			equals = true
		case !strings.ContainsRune(htmlSpace, rune(c)):
			equals = false
		}
	}
	return -1
}

// inlineTags calls tag for each raw HTML tag of a block of text, as CommonMark
// reads it: not one escaped, in a code span or a comment, which span reports.
// Each search resumes where the last of its kind ended, or is not repeated
// once it fails.
func inlineTags(text string, tag func(name string, closing bool, from, to int), span func(from, to int)) {
	// The backtick runs of each length, which end the code spans.
	runs := map[int][]int{}
	for i := 0; i < len(text); {
		if text[i] != '`' {
			i++
			continue
		}
		n := len(text[i:]) - len(strings.TrimLeft(text[i:], "`"))
		runs[n] = append(runs[n], i)
		i += n
	}
	cursor := map[int]int{}
	noComment := false
	unmatched := map[byte]bool{}
	for i := 0; i < len(text); {
		switch c := text[i]; {
		case c == '\\' && i+1 < len(text) && util.IsPunct(text[i+1]):
			i += 2
		case c == '`':
			n := len(text[i:]) - len(strings.TrimLeft(text[i:], "`"))
			list, next := runs[n], cursor[n]
			for next < len(list) && list[next] < i+n {
				next++
			}
			cursor[n] = next
			if next < len(list) {
				span(i, list[next]+n)
				i = list[next] + n
			} else {
				i += n
			}
		case strings.HasPrefix(text[i:], "<!--"):
			if !noComment {
				if end := strings.Index(text[i+len("<!--"):], "-->"); end >= 0 {
					after := i + len("<!--") + end + len("-->")
					span(i, after)
					i = after
					continue
				}
				noComment = true
			}
			i++
		case c == '<':
			name, closing, n := rawTag(text[i:], unmatched)
			if n == 0 {
				i++
				continue
			}
			tag(name, closing, i, i+n)
			i += n
		default:
			i++
		}
	}
}

// rawTag returns the tag s begins with and its length, or a zero length. A
// quote found unmatched is not searched for again.
func rawTag(s string, unmatched map[byte]bool) (name string, closing bool, n int) {
	i := 1
	if i < len(s) && s[i] == '/' {
		closing = true
		i++
	}
	if i >= len(s) || !isASCIILetter(s[i]) {
		return "", false, 0
	}
	start := i
	for i < len(s) && (isASCIILetter(s[i]) || s[i] == '-' || '0' <= s[i] && s[i] <= '9') {
		i++
	}
	name = asciiLower(s[start:i])
	if i >= len(s) || !strings.ContainsRune(htmlSpace+"/>", rune(s[i])) {
		return "", false, 0
	}
	equals := false
	for ; i < len(s); i++ {
		switch c := s[i]; {
		case c == '>':
			return name, closing, i + 1
		case c == '<' || closing && !strings.ContainsRune(htmlSpace, rune(c)):
			return "", false, 0
		case equals && (c == '"' || c == '\''):
			if unmatched[c] {
				return "", false, 0
			}
			end := strings.IndexByte(s[i+1:], c)
			if end < 0 {
				unmatched[c] = true
				return "", false, 0
			}
			i += end + 1
			equals = false
		case c == '=':
			equals = true
		case !strings.ContainsRune(htmlSpace, rune(c)):
			equals = false
		}
	}
	return "", false, 0
}
