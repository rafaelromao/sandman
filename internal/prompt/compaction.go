package prompt

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// TaskHistoryHeading names the Sandman-owned section that points a compacted
// Task at the archive holding its earlier content.
const TaskHistoryHeading = "## Sandman Task History"

// taskHistoryEnd closes the history pointer, so text an agent writes after it
// stays its own and is never replaced with the pointer.
const taskHistoryEnd = "<!-- end of Sandman Task History -->"

// nextStepHeading is the template section the agent rewrites with its current
// position. Its beginning is kept when it grows; see nextStepLimit.
const nextStepHeading = "## Next Step"

// nextStepLimit caps the Next Step group of a compacted Task.
const nextStepLimit = 4 * 1024

// runtimeHeadings are the sections Sandman composes or rewrites at launches,
// including both Runtime Context headings it updates (see
// holdsRuntimeContext), so compaction always keeps them.
var runtimeHeadings = map[string]bool{
	runtimeContextHeading:             true,
	reviewTimeoutContextHeading:       true,
	reviewEvidenceHeading:             true,
	continuationFreshnessGuardHeading: true,
	contextRecoveryGuardHeading:       true,
	ciOwnershipContextHeading:         true,
	managedHandoffContextHeading:      true,
	TaskHistoryHeading:                true,
}

// TaskCompaction configures CompactTask.
type TaskCompaction struct {
	// Threshold is the size in bytes above which the Task is compacted.
	Threshold int
	// Target is the size in bytes compaction aims for.
	Target int
	// Force compacts even when the Task is not above Threshold.
	Force bool
	// ArchivePath is the worktree-relative path the history pointer names.
	ArchivePath string
	// Bounds locates the Task's structure (see MarkedTaskBounds and
	// BuiltInTaskBounds); nil leaves the Task alone.
	Bounds *TaskBounds
}

// TaskCompactionResult reports what CompactTask did.
type TaskCompactionResult struct {
	Content       string
	Compacted     bool
	Before, After int
	Moved         []string
	// ArchivePath is the archive the history pointer names, when compacted.
	ArchivePath string
	// Reason says why a Task that qualified for compaction was left alone.
	Reason string
}

type taskSection struct {
	heading string // "## title" for classification; empty for the preamble
	text    string
	start   int // where text begins in the Task
	// headingLength is the length of the heading's lines, two or more for an
	// underlined heading, whose title lines title holds.
	headingLength int
	underlined    bool
	// nested marks a heading inside a list item or block quote, which gives
	// it its meaning; that begins itemBefore bytes before the section, or
	// itemBefore is negative.
	nested     bool
	itemBefore int
	// listItem marks a section that begins at a list item or block quote, not
	// a heading.
	listItem bool
	// protected marks a section holding a heading compaction keeps that is
	// inside a list item or block quote.
	protected bool
	title     []string
	// blocks are the section's code and HTML blocks, relative to text.
	blocks []markdownBlock
	// holdsNextTitle marks the section before an underlined title that is
	// kept: an underline is easily written by accident, as under a rule.
	holdsNextTitle bool
	// afterPointer marks text an agent wrote after a history pointer's end
	// marker, before the next heading.
	afterPointer     bool
	generatedPointer bool
}

// maxLabel bounds the name the history pointer gives an underlined section,
// whose title can be a whole paragraph.
const maxLabel = 120

// pointerSafe keeps a title the history pointer lists from being read as
// markup: it can neither open a block there nor end one left open above.
var pointerSafe = strings.NewReplacer("<", "&lt;", ">", "&gt;", "```", "\\`\\`\\`", "~~~", "\\~\\~\\~")

// blockStart matches what else would start a block where the pointer lists a
// title: a heading, a list, a thematic break or a link reference.
var blockStart = regexp.MustCompile(`^(?:#{1,6}(?:[ \t]|$)|[-+*](?:[ \t]|$)|(?:\*[ \t]*){3,}$|(?:-[ \t]*){3,}$|(?:_[ \t]*){3,}$|\[.*\]:|[0-9]{1,9}[.)](?:[ \t]|$))`)

// asText escapes a title that would start a block.
func asText(title string) string {
	if !blockStart.MatchString(title) {
		return title
	}
	// A numbered one is escaped at the dot or parenthesis after its number.
	at := len(title) - len(strings.TrimLeft(title, "0123456789"))
	return title[:at] + `\` + title[at:]
}

// indented reports whether the section's first line of text is indented, so a
// list above could take it in.
func (s taskSection) indented() bool {
	first := strings.TrimLeft(s.text, "\r\n")
	return strings.HasPrefix(first, " ") || strings.HasPrefix(first, "\t")
}

// mayJoin reports whether the section could continue whatever precedes it: an
// underlined title, a note without a heading or a list item continues a
// paragraph, list or quote with no blank line before it, and an indented one
// even with it.
func (s taskSection) mayJoin() bool {
	return s.underlined || s.afterPointer || s.listItem || s.indented()
}

// label names a section in the history pointer's list of moved sections.
func (s taskSection) label() string {
	if s.afterPointer {
		return "## Notes after the previous Sandman Task History"
	}
	name := s.heading
	if s.underlined && len(name) > maxLabel {
		name = runePrefix(name, maxLabel) + "..."
	}
	return "## " + asText(strings.TrimPrefix(pointerSafe.Replace(name), "## "))
}

// protectedTitle reports whether the section's underlined title names one
// compaction keeps.
func (s taskSection) protectedTitle() bool {
	return s.underlined && underlinesProtected(s.title)
}

// from returns what follows offset in the section, without a heading.
func (s taskSection) from(offset int) taskSection {
	rest := taskSection{text: s.text[offset:], start: s.start + offset, holdsNextTitle: s.holdsNextTitle}
	for _, block := range s.blocks {
		if block.start >= offset {
			block.start, block.end = block.start-offset, block.end-offset
			rest.blocks = append(rest.blocks, block)
		}
	}
	return rest
}

// join returns the sections, which follow one another, as one named as the
// first.
func join(sections []taskSection) taskSection {
	joined := sections[0]
	texts := make([]string, len(sections))
	joined.blocks = nil
	length := 0
	for i, section := range sections {
		for _, block := range section.blocks {
			block.start, block.end = block.start+length, block.end+length
			joined.blocks = append(joined.blocks, block)
		}
		texts[i], length = section.text, length+len(section.text)
		joined.holdsNextTitle = section.holdsNextTitle
		joined.protected = joined.protected || section.protected
	}
	joined.text = strings.Join(texts, "")
	return joined
}

// splitContained splits each of the sections, which follow one another, at
// the headings compaction keeps that lists and quotes hold. Each block goes to
// its piece in one pass.
func (d taskDocument) splitContained(sections []taskSection) []taskSection {
	var out []taskSection
	i := sort.Search(len(d.protected), func(n int) bool { return d.protected[n].start >= sections[0].start })
	for _, section := range sections {
		end := section.start + len(section.text)
		piece, from, block := section, 0, 0
		// next adds the piece up to at.
		next := func(at int) {
			piece.text, piece.start = section.text[from:at], section.start+from
			piece.blocks = nil
			for ; block < len(section.blocks) && section.blocks[block].start < at; block++ {
				b := section.blocks[block]
				b.start, b.end = b.start-from, b.end-from
				piece.blocks = append(piece.blocks, b)
			}
			out, from = append(out, piece), at
		}
		for ; i < len(d.protected) && d.protected[i].start < end; i++ {
			h := d.protected[i]
			// Only the last piece comes before the next section's title.
			piece.holdsNextTitle = false
			next(h.start - section.start)
			piece = taskSection{nested: true, protected: true, itemBefore: h.start - h.item}
		}
		piece.holdsNextTitle = section.holdsNextTitle
		next(len(section.text))
	}
	return out
}

// groupListItems keeps each list item or block quote holding headings
// together, so compaction never moves part of one without the rest. One keeps
// says stays, given its offset, is a section of its own from its first line
// on, and what precedes it is moved or cut as ever. Any other joins what
// precedes it, as does one that begins before the first heading. The sections
// begin at offset.
func groupListItems(sections []taskSection, offset int, keeps func(int, taskSection) bool) []taskSection {
	var out []taskSection
	// parts are what the next section of out is joined from.
	var parts []taskSection
	for i := 0; i < len(sections); {
		if !sections[i].nested || len(parts) == 0 {
			if len(parts) > 0 {
				out = append(out, join(parts))
			}
			parts = []taskSection{sections[i]}
			offset += len(sections[i].text)
			i++
			continue
		}
		// The sections of one list item, which begins before the first of
		// them, in the section before it.
		item, end, n := offset-sections[i].itemBefore, offset, i
		for ; n < len(sections) && sections[n].nested && end-sections[n].itemBefore == item; n++ {
			end += len(sections[n].text)
		}
		before := parts[len(parts)-1]
		at := item - (offset - len(before.text))
		// The preamble is kept as it is, so nothing before the first section
		// is parted: the history pointer would go between.
		if len(out) > 0 && sections[i].itemBefore >= 0 && at >= before.headingLength {
			held := join(append([]taskSection{before.from(at)}, sections[i:n]...))
			held.listItem = true
			if keeps(item, held) {
				parts[len(parts)-1] = before.until(at)
				out = append(out, join(parts))
				parts = []taskSection{held}
				offset, i = end, n
				continue
			}
		}
		parts = append(parts, sections[i:n]...)
		offset, i = end, n
	}
	if len(parts) > 0 {
		out = append(out, join(parts))
	}
	return out
}

// until returns what precedes offset in the section.
func (s taskSection) until(offset int) taskSection {
	s.text, s.holdsNextTitle = s.text[:offset], false
	var blocks []markdownBlock
	for _, block := range s.blocks {
		if block.start < offset {
			blocks = append(blocks, block)
		}
	}
	s.blocks = blocks
	return s
}

// splitAtPointerEnd separates text written after a history pointer's end
// marker from the pointer, so compaction replaces only the generated bytes.
func splitAtPointerEnd(sections []taskSection) []taskSection {
	var out []taskSection
	for _, section := range sections {
		if section.heading == TaskHistoryHeading {
			// An agent's editor may have rewritten the line endings.
			if _, end := findLine(section.text, taskHistoryEnd); end >= 0 &&
				strings.HasPrefix(strings.ReplaceAll(section.text, "\r\n", "\n"), TaskHistoryHeading+"\n\nSandman moved ") {
				section.generatedPointer = true
				if strings.TrimSpace(section.text[end:]) != "" {
					tail := section.from(end)
					tail.afterPointer = true
					section.text = section.text[:end]
					out = append(out, section, tail)
					continue
				}
			}
		}
		out = append(out, section)
	}
	return out
}

// splitTaskSections splits a Task at its H2 headings, as CommonMark reads
// them (see boundaries). Text before the first heading is the preamble
// section.
func splitTaskSections(content string) []taskSection {
	return readTask(content).sections(0, len(content))
}

// sections splits the content between two line starts, slicing the original
// bytes. The Task is read whole, so a block that crosses from stays in the
// preamble and its lines are never headings.
func (d taskDocument) sections(from, to int) []taskSection {
	headings := d.boundaries(from, to)
	sections := make([]taskSection, len(headings)+1)
	start := from
	block := sort.Search(len(d.blocks), func(n int) bool { return d.blocks[n].start >= from })
	for n := range sections {
		end := to
		if n < len(headings) {
			end = headings[n].start
		}
		section := &sections[n]
		if n > 0 {
			h := headings[n-1]
			section.headingLength = min(h.end, end) - start
			section.underlined, section.title = h.underlined, h.title
			section.nested = !h.underlined && !h.topLevel
			section.itemBefore = -1
			if h.item >= 0 {
				section.itemBefore = h.start - h.item
			}
			if h.underlined {
				section.heading, _ = h2Heading("## " + strings.Join(h.title, " "))
			} else {
				section.heading, _ = h2Heading(d.content[start:min(h.end, end)])
			}
		}
		section.text, section.start = d.content[start:end], start
		for ; block < len(d.blocks) && d.blocks[block].start < end; block++ {
			b := d.blocks[block]
			b.start, b.end = b.start-start, b.end-start
			section.blocks = append(section.blocks, b)
		}
		start = end
	}
	for n := 0; n+1 < len(sections); n++ {
		sections[n].holdsNextTitle = sections[n+1].protectedTitle()
	}
	return sections
}

// h2Heading names a line written as an H2, indented by up to three spaces as
// Markdown allows, as "## title" for classification, whatever blank space or
// closing number signs it is written with. Whether a line is a heading at all
// is the parser's call.
func h2Heading(line string) (string, bool) {
	line = strings.TrimRight(line, "\r\n")
	body := strings.TrimLeft(line, " ")
	rest, ok := strings.CutPrefix(body, "##")
	if !ok || len(line)-len(body) > 3 || rest != "" && rest[0] != ' ' && rest[0] != '\t' {
		return "", false
	}
	words := strings.Fields(rest)
	if n := len(words); n > 0 && strings.Trim(words[n-1], "#") == "" {
		words = words[:n-1]
	}
	return strings.TrimSpace("## " + strings.Join(words, " ")), true
}

// isProtectedHeading reports whether a section holds agent state that is
// never moved: the checklist, a plan or a status line, in any capitalisation.
func isProtectedHeading(heading string) bool {
	heading = strings.ToLower(heading)
	for _, title := range []string{"## execution checklist", "## plan"} {
		if rest, ok := strings.CutPrefix(heading, title); ok && (rest == "" || rest[0] == ' ' || rest[0] == ':') {
			return true
		}
	}
	return strings.HasPrefix(heading, "## status:")
}

// holdsRuntimeContext reports whether any line is one a continuation takes for
// a Runtime Context heading, in a code block or not: the review settings may be
// written below it.
func holdsRuntimeContext(text string) bool {
	for line := range strings.SplitSeq(text, "\n") {
		switch strings.TrimSpace(line) {
		case reviewTimeoutContextHeading, runtimeContextHeading:
			return true
		}
	}
	return false
}

// isKeptSection reports whether compaction keeps a section byte for byte
// wherever it is: Sandman's sections, protected state, text a continuation may
// write the review settings into, and text whose code or HTML block swallowed
// one of those, including a note without a heading of its own.
func isKeptSection(section taskSection, topLevel map[string]bool) bool {
	return runtimeHeadings[section.heading] || isProtectedHeading(section.heading) ||
		section.protected || section.protectedTitle() || section.holdsNextTitle ||
		holdsRuntimeContext(section.text) || swallowsProtected(section, topLevel)
}

// capStyle is how Next Step may be cut.
type capStyle int

const (
	// capInside cuts inside a line or block when a cut before it would waste
	// most of the limit.
	capInside capStyle = iota
	// capBefore cuts only between lines and blocks.
	capBefore
	// capNothing leaves Next Step whole.
	capNothing
)

// readsDifferently is why a result that would not read as it was put together
// is not applied.
const readsDifferently = "compacting would change how the Task reads"

// CompactTask moves the oldest agent-written history out of an oversized Task
// and trims its Next Step group to the first 4 KiB, using opts.Bounds. The
// rest of the structure, plans, status lines and Sandman's sections are kept
// byte for byte; history is kept from the end while the Task fits the target.
// A result that would not read as it was put together is not applied; more
// careful cuts of Next Step are tried first. The caller archives the original
// before using the result.
func CompactTask(content string, opts TaskCompaction) (result TaskCompactionResult) {
	result = TaskCompactionResult{Content: content, Before: len(content), After: len(content)}
	// A parser failure on odd input must not take the Run with it.
	defer func() {
		if failure := recover(); failure != nil {
			result = TaskCompactionResult{Content: content, Before: len(content), After: len(content),
				Reason: fmt.Sprintf("the Task could not be read: %v", failure)}
		}
	}()
	if opts.Target <= 0 || !opts.Force && (opts.Threshold <= 0 || len(content) <= opts.Threshold) {
		return result
	}
	if opts.Bounds == nil {
		result.Reason = "no recorded Task structure"
		return result
	}
	doc := readTask(content)
	if doc.unverified {
		result.Reason = "compacting could leave an HTML element open"
		return result
	}
	for style := capInside; ; style++ {
		if result = compactRead(doc, opts, style); result.Reason != readsDifferently || style == capNothing {
			return result
		}
	}
}

// compactRead compacts a Task already read, cutting Next Step as style allows.
func compactRead(doc taskDocument, opts TaskCompaction, style capStyle) TaskCompactionResult {
	content, bounds := doc.content, *opts.Bounds
	result := TaskCompactionResult{Content: content, Before: len(content), After: len(content)}
	topLevel := map[string]bool{}
	for _, section := range doc.sections(0, len(content)) {
		topLevel[section.heading] = true
	}
	// Sections the settings span runs into are kept whole too: composition
	// ends a section where it reads a heading, which compaction may not.
	settingsFrom, settingsTo := settingsSpan(content)
	keeps := func(offset int, section taskSection) bool {
		return isKeptSection(section, topLevel) || offset < settingsTo && offset+len(section.text) > settingsFrom
	}
	// A Next Step whose bounds fall inside a code or HTML block is not capped:
	// cutting there would split the block.
	from, to := bounds.NextStepStart, bounds.NextStepEnd
	if style == capNothing || doc.splitsBlock(from) || doc.splitsBlock(to) {
		from, to = 0, 0
	}
	// want follows how the result must read, as it is put together.
	var want outline
	head, moved, changed, written := capNextStep(doc, &want, bounds.StructureEnd, from, to, style, keeps)

	// What follows the structure is history, except what is always kept. The
	// text before the first heading stays with the structure, and the pointer
	// goes right after it, so text the agent appends later never becomes part
	// of the pointer.
	tail := splitAtPointerEnd(groupListItems(doc.splitContained(doc.sections(bounds.StructureEnd, len(content))), bounds.StructureEnd, keeps))
	offsets := make([]int, len(tail))
	for i, offset := 0, bounds.StructureEnd; i < len(tail); i++ {
		offsets[i], offset = offset, offset+len(tail[i].text)
	}
	rest := 0
	if len(tail) > 0 && tail[0].heading == "" && !tail[0].afterPointer {
		rest = 1
	}
	// Nor does the pointer go inside the settings span.
	for rest < len(tail) && settingsFrom < offsets[rest] && offsets[rest] < settingsTo {
		rest++
	}
	// What precedes the pointer is one piece of the Task.
	prefixEnd := len(content)
	if rest < len(tail) {
		prefixEnd = offsets[rest]
	}
	prefix := head + content[bounds.StructureEnd:prefixEnd]
	want.copied(doc, bounds.StructureEnd, prefixEnd, len(head))
	separator := blankLineAfter(prefix)
	// kept holds what is written of each section: everything but old pointers,
	// until history moves.
	kept := make([]string, len(tail))
	var history []int
	fixed := len(head)
	stays := make([]bool, len(tail))
	for i, section := range tail {
		stays[i] = section.heading == "" && !section.afterPointer || keeps(offsets[i], section)
	}
	// The structure's openers count where they are written.
	doc.keepClosers(stays, offsets, bounds.StructureEnd, len(content), func(at int) bool {
		if !changed || at < from || at >= to {
			return true
		}
		i := sort.Search(len(written), func(n int) bool { return written[n].end > at })
		return i < len(written) && written[i].start <= at
	})
	for i, section := range tail {
		switch {
		case section.generatedPointer:
			continue
		case stays[i]:
			fixed += len(section.text)
		default:
			history = append(history, i)
		}
		kept[i] = section.text
	}
	gaps := newGapCount(doc, tail, kept, rest)

	// Move the fewest oldest history sections for the Task, with the pointer
	// naming exactly what moves, to fit the target; if none fits, move all.
	keepFrom := len(history)
	keptSize := fixed + historyBytes(tail, history)
	listedBytes := 0
	for _, heading := range moved {
		listedBytes += len("- \n") + len(strings.TrimPrefix(heading, "## "))
	}
	basePointerSize := len(renderHistoryPointer(opts, 0, nil)) - 1 + len(separator)
	for n := 0; n <= len(history); n++ {
		if n > 0 {
			section := tail[history[n-1]]
			keptSize -= len(section.text)
			gaps.drop(history[n-1])
			listedBytes += len("- \n") + len(strings.TrimPrefix(section.label(), "## "))
		}
		if n == 0 && !changed {
			if len(content) <= opts.Target {
				keepFrom = 0
				break
			}
			continue
		}
		pointerSize := basePointerSize + len(strconv.Itoa(len(content)-keptSize))
		count := len(moved) + n
		if count > 0 {
			pointerSize += len(movedSectionsHeading) + listedBytes
		}
		if keptSize+gaps.total+pointerSize <= opts.Target {
			keepFrom = n
			break
		}
	}
	for _, i := range history[:keepFrom] {
		moved = append(moved, tail[i].label())
	}

	if keepFrom == 0 && !changed {
		if len(content) <= opts.Target {
			result.Reason = "already compact"
		} else {
			result.Reason = "protected content exceeds the target"
		}
		return result
	}

	var b strings.Builder
	b.WriteString(prefix + separator)
	pointer := renderHistoryPointer(opts, len(content)-keptSize, moved)
	// The pointer is a section, the comment ending it a block, and what it
	// lists a list.
	want.sections = append(want.sections, sectionStart{offset: b.Len()})
	for _, list := range readTask(pointer).lists {
		want.lists = append(want.lists, b.Len()+list.start)
	}
	endMarker := b.Len() + strings.LastIndex(pointer, taskHistoryEnd)
	want.blocks = append(want.blocks, blockSpan{endMarker, endMarker + len(taskHistoryEnd), true})
	b.WriteString(pointer)
	// after is where what was last written ends in the Task.
	after := -1
	for i := rest; i < len(tail); i++ {
		if kept[i] == "" {
			continue
		}
		b.WriteString(doc.gapBefore(b.String(), after, tail, kept, i))
		want.copied(doc, offsets[i], offsets[i]+len(kept[i]), b.Len())
		b.WriteString(kept[i])
		after = offsets[i] + len(kept[i])
	}
	compacted := b.String()
	if !readsAs(compacted, want) {
		result.Reason = readsDifferently
		return result
	}
	if activeSettings(compacted) != activeSettings(content) {
		result.Reason = "compacting would change the active review settings"
		return result
	}
	if len(compacted) >= len(content) {
		result.Reason = "protected content exceeds the target, and moving the rest would not shrink the Task"
		return result
	}
	result.Content, result.Compacted, result.After, result.Moved = compacted, true, len(compacted), moved
	result.ArchivePath = opts.ArchivePath
	return result
}

// gapBefore returns what is written between written and section i once what
// preceded it is gone (see separatorFor).
func (d taskDocument) gapBefore(written string, after int, tail []taskSection, kept []string, i int) string {
	if i > 0 && kept[i-1] != "" {
		return ""
	}
	return d.separatorFor(written, after, tail[i])
}

// joinRule ends any list or quote above it.
const joinRule = "***\n\n"

// separatorFor returns what keeps an underlined title, a list item or a note,
// written after written rather than what preceded it, from continuing the
// paragraph, list or quote now above it: a blank line, and a rule where one
// must end the lists above. after is where the last of written ends in the
// Task, or negative for the history pointer.
func (d taskDocument) separatorFor(written string, after int, section taskSection) string {
	if !section.mayJoin() {
		return ""
	}
	gap := blankLineAfter(written)
	// The history pointer's closing comment already ends whatever is above;
	// anything added after it would read as a note.
	if d.endsLists(after-1, section) && !strings.HasSuffix(written, pointerEnd) {
		gap += joinRule
	}
	return gap
}

// endsLists reports whether the lists above section, which end at offset in the
// Task, must be ended before it: it starts another list, or it is indented,
// which a list would take in. An item of the list above stays in it.
func (d taskDocument) endsLists(offset int, section taskSection) bool {
	above := -1
	if offset >= 0 {
		above = d.listAt(offset)
	}
	own := d.listAt(section.start + len(section.text) - len(strings.TrimLeft(section.text, blankSpace)))
	if section.listItem && own >= 0 && own == above {
		return false
	}
	return section.indented() || own >= 0 && above >= 0 && own != above
}

// gapCount follows the size of the blank lines gapBefore adds as history is
// dropped, oldest first.
type gapCount struct {
	doc   taskDocument
	tail  []taskSection
	kept  []string
	sizes []int
	total int
	// previous is what is written before the section being dropped, and ends
	// at previousEnd in the Task, found by looking at each section once.
	previous    string
	previousEnd int
	scanned     int
}

// pointerEnd is how the history pointer, written before every section counted,
// ends.
const pointerEnd = taskHistoryEnd + "\n"

func newGapCount(doc taskDocument, tail []taskSection, kept []string, rest int) *gapCount {
	g := &gapCount{doc: doc, tail: tail, kept: kept, sizes: make([]int, len(tail)), previous: pointerEnd, previousEnd: -1, scanned: rest}
	previous, end := pointerEnd, -1
	for i := rest; i < len(tail); i++ {
		if kept[i] != "" {
			g.set(i, previous, end)
			previous, end = kept[i], tail[i].start+len(kept[i])
		}
	}
	return g
}

func (g *gapCount) set(i int, written string, after int) {
	size := len(g.doc.gapBefore(written, after, g.tail, g.kept, i))
	g.total += size - g.sizes[i]
	g.sizes[i] = size
}

// drop stops writing section i, which follows every section dropped before.
func (g *gapCount) drop(i int) {
	g.kept[i] = ""
	g.total -= g.sizes[i]
	g.sizes[i] = 0
	for ; g.scanned < i; g.scanned++ {
		if g.kept[g.scanned] != "" {
			g.previous, g.previousEnd = g.kept[g.scanned], g.tail[g.scanned].start+len(g.kept[g.scanned])
		}
	}
	for next := i + 1; next < len(g.tail); next++ {
		if g.kept[next] != "" {
			g.set(next, g.previous, g.previousEnd)
			return
		}
	}
}

// outline is how a Task reads where compaction cares: where its sections
// and lists start, where the headings it keeps inside lists and quotes are,
// where its code and HTML blocks start and end and whether each is closed, and
// where elements nothing closes open.
type outline struct {
	sections  []sectionStart
	blocks    []blockSpan
	protected []sectionStart
	lists     []int
	unclosed  []int
	element   int
	// What is copied is written in the order it is read, so each of these
	// moves forward through what the Task holds once.
	heading, block, contained, list int
	// listed counts the lists whose start in what is written is known.
	listed int
}

// sectionStart is a section's place; nested says its heading is inside a list,
// and depth how many lists and quotes hold it.
type sectionStart struct {
	offset int
	nested bool
	depth  int
}

// blockSpan is a block's place; end leaves out its trailing blank space, which
// grows and shrinks with the blank lines around it.
type blockSpan struct {
	start, end int
	closed     bool
}

const blankSpace = " \t\r\n"

// copied adds how d's bytes from from to to read once written at offset at.
func (o *outline) copied(d taskDocument, from, to, at int) {
	o.cut(d, from, to, at, -1)
}

// cut adds the same for bytes cut short at to: a block that runs on has to be
// closed, ending at end. A negative end says nothing is cut.
func (o *outline) cut(d taskDocument, from, to, at, end int) {
	for ; o.heading < len(d.headings) && d.headings[o.heading].start < to; o.heading++ {
		if h := d.headings[o.heading]; h.start >= from && h.startsSection() {
			o.sections = append(o.sections, sectionStart{at + h.start - from, !h.underlined && !h.topLevel, h.depth})
		}
	}
	for ; o.contained < len(d.protected) && d.protected[o.contained].start < to; o.contained++ {
		if h := d.protected[o.contained]; h.start >= from {
			o.protected = append(o.protected, sectionStart{offset: at + h.start - from, depth: h.depth})
		}
	}
	for ; o.list < len(d.lists) && d.lists[o.list].start < to; o.list++ {
		l := d.lists[o.list]
		if first := max(l.start, from); first < min(l.last, to) && o.listed <= o.list {
			o.lists, o.listed = append(o.lists, at+first-from), o.list+1
		}
		if l.end > to {
			break // more of it may be written later
		}
	}
	for ; o.element < len(d.unclosed) && d.unclosed[o.element] < to; o.element++ {
		if u := d.unclosed[o.element]; u >= from {
			o.unclosed = append(o.unclosed, at+u-from)
		}
	}
	for ; o.block < len(d.blocks) && d.blocks[o.block].start < to; o.block++ {
		if b := d.blocks[o.block]; b.start >= from {
			span := blockSpan{at + b.start - from, at + b.start - from + len(strings.TrimRight(d.content[b.start:b.end], blankSpace)), b.closed}
			if end >= 0 && b.end > to {
				span.end, span.closed = end, true
			}
			o.blocks = append(o.blocks, span)
		}
	}
}

// readsAs reports whether content reads as want says: no section or block lost,
// none made out of what was text, no list joined or parted, and no block or
// element left open that was not.
func readsAs(content string, want outline) bool {
	var got outline
	got.copied(readTask(content), 0, len(content), 0)
	for _, open := range got.unclosed {
		if _, ok := slices.BinarySearch(want.unclosed, open); !ok {
			return false
		}
	}
	return slices.Equal(got.sections, want.sections) && slices.Equal(got.blocks, want.blocks) &&
		slices.Equal(got.protected, want.protected) && slices.Equal(got.lists, want.lists)
}

// settingsSpan returns the byte range of the section a continuation writes the
// review settings in, read as composition reads it, or -1, -1.
func settingsSpan(content string) (int, int) {
	lines := strings.Split(content, "\n")
	first, end := runtimeContextSection(lines)
	if first < 0 {
		return -1, -1
	}
	from := 0
	for _, line := range lines[:first] {
		from += len(line) + 1
	}
	to := from
	for _, line := range lines[first:end] {
		to += len(line) + 1
	}
	return from, min(to, len(content))
}

// activeSettings returns the text of the settings span, without the blank space
// that ends it.
func activeSettings(content string) string {
	from, to := settingsSpan(content)
	if from < 0 {
		return ""
	}
	return strings.TrimRight(content[from:to], " \t\r\n")
}

// blankLineAfter returns the newlines that put a blank line after text. It
// only adds: no byte of what precedes the pointer is ever removed.
func blankLineAfter(text string) string {
	switch {
	case strings.HasSuffix(text, "\n\n"), strings.HasSuffix(text, "\n\r\n"):
		return ""
	case strings.HasSuffix(text, "\n"):
		return "\n"
	}
	return "\n\n"
}

// capNextStep keeps the first 4 KiB of the Next Step group of a Task's
// structure, which ends at end: the bytes from from to to. Once cut, what
// follows in the group moves too: the group keeps a prefix, never fragments
// from beyond the limit. Sections keeps reports, given their offset, stay and
// do not count. It returns the structure, adding how it must read to want,
// what moved, whether anything did and the ranges of the group written.
func capNextStep(doc taskDocument, want *outline, end, from, to int, style capStyle, keeps func(int, taskSection) bool) (string, []string, bool, []byteRange) {
	structure := doc.content[:end]
	var sections []taskSection
	var kept []bool
	var offsets []int
	size := 0
	if from < to {
		sections = groupListItems(doc.splitContained(doc.sections(from, to)), from, keeps)
		kept = make([]bool, len(sections))
		offsets = make([]int, len(sections))
		for i, offset := 0, from; i < len(sections); i++ {
			offsets[i], kept[i] = offset, keeps(offset, sections[i])
			offset += len(sections[i].text)
		}
		// Content that stays whole needs the closers of what it opens.
		doc.keepClosers(kept, offsets, from, to, func(int) bool { return true })
		for i, section := range sections {
			if !kept[i] {
				size += len(section.text)
			}
		}
	}
	if size <= nextStepLimit {
		want.copied(doc, 0, end, 0)
		return structure, nil, false, nil
	}
	want.copied(doc, 0, from, 0)
	var b strings.Builder
	var moved []string
	// The cut ends with a blank line, which counts against the limit, so that
	// another compaction finds the group within it. So can one separator
	// before a kept section: after the cut only kept sections are written, so
	// only the first follows text of the step's own.
	room := nextStepLimit - len("\n\n")
	for i, section := range sections {
		if kept[i] && section.mayJoin() {
			room -= len("\n\n" + joinRule)
			break
		}
	}
	cut, dropped := false, false
	// The cut ends outside the HTML elements what is dropped closes, and
	// where the first kept list item after it is no part of an item above.
	spans := doc.htmlSpans(from, to)
	dropAt, item := dropPoint(sections, kept, from, room)
	safe := func(at int) int {
		for {
			next := spanStart(spans, at)
			// A section is cut only after all of its heading's lines.
			if i := sort.SearchInts(offsets, next+1) - 1; i >= 0 && !kept[i] && next-offsets[i] < sections[i].headingLength {
				next = offsets[i]
			}
			if item > 0 && next <= sections[item].start {
				next = doc.siblingCut(next, sections[item])
			}
			if next >= at {
				return at
			}
			at = next
		}
	}
	bound := len(doc.content)
	if dropAt >= 0 {
		bound = safe(dropAt)
	}
	// after is where what was last written ends in the Task.
	after := from
	var written []byteRange
	// write adds text, which holds the first keep bytes of the section at
	// offset, and returns where it lands.
	write := func(section taskSection, offset, keep int, text string) int {
		if dropped {
			b.WriteString(doc.separatorFor(b.String(), after, section))
		}
		if keep > 0 {
			after = offset + keep
			written = append(written, byteRange{offset, after})
		}
		at := from + b.Len()
		want.cut(doc, offset, offset+keep, at, at+len(strings.TrimRight(text, blankSpace)))
		b.WriteString(text)
		dropped = false
		return at
	}
	for i, offset := 0, from; i < len(sections); i++ {
		section, start := sections[i], offset
		offset += len(section.text)
		// available is how much of the section may be kept.
		available := min(room, bound-start)
		switch {
		case section.text == "":
		case kept[i]:
			write(section, start, len(section.text), section.text)
		case !cut && len(section.text) <= available:
			write(section, start, len(section.text), section.text)
			room -= len(section.text)
		// A section is only cut after all of its heading's lines.
		case !cut && available > 0 && available >= section.headingLength:
			keep, closer, opened := len(cutOutsideBlocks(section, available)), "", -1
			if style == capInside && nextStepLimit-room+keep < nextStepLimit/2 {
				// A long line or code block would waste most of the limit.
				keep, closer, opened = cutInside(section, available)
			}
			// A line break can end where the cut may not.
			if at := safe(start+keep) - start; at < keep {
				keep, closer, opened = at, "", -1
				if keep <= 0 {
					cut, dropped = true, true
					moved = append(moved, section.label())
					continue
				}
			}
			moved = append(moved, fmt.Sprintf("%s (beyond the first %d KiB)", section.label(), nextStepLimit/1024))
			at := write(section, start, keep, trimTrailingNewlines(section.text[:keep]+closer)+"\n\n")
			if opened >= 0 {
				// The line cut short is now a block of its own.
				text := strings.TrimRight(section.text[:keep]+closer, blankSpace)
				want.blocks = append(want.blocks, blockSpan{at + opened, at + len(text), true})
			}
			cut, dropped = true, true
		default:
			cut, dropped = true, true
			moved = append(moved, section.label())
		}
	}
	want.copied(doc, to, end, from+b.Len())
	return structure[:from] + b.String() + structure[to:], moved, true, written
}

// keepClosers marks each section, which begin at offsets from end to limit,
// that closes an element kept content opens: before end where written says it
// is, or in a section that stays.
func (d taskDocument) keepClosers(stays []bool, offsets []int, end, limit int, written func(int) bool) {
	section := func(at int) int { return sort.SearchInts(offsets, at+1) - 1 }
	pairs := slices.Clone(d.pairs)
	slices.SortFunc(pairs, func(a, b tagPair) int { return a.open - b.open })
	for _, pair := range pairs {
		o, c := d.tags[pair.open], d.tags[pair.close]
		if c.at < end || c.at >= limit {
			continue
		}
		if i := section(o.at); o.at < end && written(o.at) || o.at >= end && i >= 0 && stays[i] {
			if j := section(c.at); j >= 0 {
				stays[j] = true
			}
		}
	}
}

// dropPoint returns the offset where what is not kept of the sections, which
// begin at from, first passes room, or -1, and the index of the first kept list
// item after it, or 0: those before it follow what they did.
func dropPoint(sections []taskSection, kept []bool, from, room int) (int, int) {
	size, offset, end := 0, from, -1
	for i, section := range sections {
		if kept[i] && section.listItem && end >= 0 {
			return end, i
		}
		if !kept[i] {
			if end < 0 && size+len(section.text) > room {
				end = offset + room - size
			}
			size += len(section.text)
		}
		offset += len(section.text)
	}
	return end, 0
}

func historyBytes(sections []taskSection, indexes []int) int {
	n := 0
	for _, i := range indexes {
		n += len(sections[i].text)
	}
	return n
}

// swallowsProtected reports whether the section's text below its heading
// holds, in a code or HTML block or anywhere it is not read as a heading, a
// title compaction would keep, typically because an agent left a block open
// and something later ended it. Such a section is kept whole. Only a clearly
// bounded example is not: a language-tagged code block whose first line is the
// heading, which also heads a real section, closed with no fence inside.
func swallowsProtected(section taskSection, topLevel map[string]bool) bool {
	var fences []markdownBlock
	for _, block := range section.blocks {
		if block.fence.char != 0 {
			fences = append(fences, block)
		}
	}
	example, atStart := false, false
	var paragraph []string
	for start := section.headingLength; start < len(section.text); start = lineEnd(section.text, start) {
		end := lineEnd(section.text, start)
		line := strings.TrimRight(section.text[start:end], "\r\n")
		// A paragraph underlined with dashes names a title too.
		switch text := strings.TrimSpace(line); {
		case text != "" && strings.Trim(text, "-") == "" && len(paragraph) > 0:
			if underlinesProtected(paragraph) {
				return true
			}
			paragraph = paragraph[:0]
		case text == "" || strings.HasPrefix(text, "#") || strings.HasPrefix(text, "```") || strings.HasPrefix(text, "~~~"):
			paragraph = paragraph[:0]
		default:
			paragraph = append(paragraph, text)
		}
		for len(fences) > 0 && fences[0].end <= start {
			fences = fences[1:]
		}
		var block *markdownBlock
		if len(fences) > 0 && fences[0].start < end {
			block = &fences[0]
		}
		// The closing line ends an example; one left behind any other way was
		// never closed.
		if example && (block == nil || block.start >= start) {
			return true
		}
		switch {
		case block == nil:
		case block.start >= start:
			atStart = true
			continue
		case block.closed && block.end == end:
			example = false
			continue
		default:
			if isFenceLine(line) {
				if example {
					return true
				}
				continue
			}
		}
		if heading, ok := h2Heading(strings.TrimSpace(line)); ok && (runtimeHeadings[heading] || isProtectedHeading(heading)) {
			if block == nil || !block.info || !atStart || !topLevel[heading] {
				return true
			}
			example = true
		}
		if strings.TrimSpace(line) != "" {
			atStart = false
		}
	}
	return example
}

// cutInside returns how many bytes of the section to keep, at most limit with
// what closes the block the cut leaves open, ending between characters. It
// returns that closing text too, and where a line cut short became a fence of
// its own, or -1.
func cutInside(section taskSection, limit int) (int, string, int) {
	prefix := section.cutLine(limit)
	closer, delimited, _ := section.closerAfter(prefix)
	if closer == "" {
		if section.cutsTag(len(prefix)) {
			return len(cutOutsideBlocks(section, limit)), "", -1
		}
		return len(prefix), "", -1
	}
	short := section.cutLine(limit - len("\n"+closer))
	if len(short) < delimited || section.cutsTag(len(short)) {
		// The block's delimiter and its closer do not both fit, or the closer
		// would be part of a tag cut short.
		return len(cutOutsideBlocks(section, limit)), "", -1
	}
	again, _, opened := section.closerAfter(short)
	if again == "" {
		return len(short), "", -1
	}
	// The closer is the very next line: a blank one would end a quote holding
	// the block, and the closer would open another.
	if !strings.HasSuffix(short, "\n") {
		again = "\n" + again
	}
	return len(short), again, opened
}

// cutsTag reports whether a cut at offset at ends inside a tag of an HTML block
// read as HTML.
func (s taskSection) cutsTag(at int) bool {
	for _, block := range s.blocks {
		if block.start >= at {
			break
		}
		if block.html && at < block.end {
			return endsInTag(unquotedLines(s.text[block.start:at], block.quotes), block.raw)
		}
	}
	return false
}

// cutLine returns at most limit bytes of the section, without a last line cut
// short inside its quote or list markers, which would end an inner one, or one
// that cut short would close the block holding it.
func (s taskSection) cutLine(limit int) string {
	prefix := runePrefix(s.text, limit)
	start := lineStart(prefix, len(prefix))
	short, whole := prefix[start:], strings.TrimRight(s.text[start:lineEnd(s.text, start)], "\r\n")
	if short != whole && strings.Trim(short, "> \t") == "" {
		return prefix[:start]
	}
	_, _, closes := closingFence(strings.TrimLeft(prefix[start:], " \t>"))
	_, _, did := closingFence(strings.TrimLeft(s.text[start:lineEnd(s.text, start)], " \t>"))
	if closes && !did {
		return prefix[:start]
	}
	return prefix
}

// closerAfter returns the line a prefix of the section needs after it to leave
// no block open, how long a prefix must be to hold the delimiter it closes,
// and where a line cut short opened that block, or -1.
func (s taskSection) closerAfter(prefix string) (closer string, delimited, opened int) {
	if block, open := s.leftOpen(len(prefix)); open {
		return block.closer, block.start + block.opening, -1
	}
	// A line cut short can open a fence the whole line, with a backtick after
	// its delimiter, does not.
	start := lineStart(prefix, len(prefix))
	line := prefix[start:]
	if !isFenceLine(line) || isFenceLine(s.text[start:lineEnd(s.text, start)]) {
		return "", 0, -1
	}
	trimmed := strings.TrimLeft(line, " ")
	indent := len(line) - len(trimmed)
	delimiter := trimmed[:len(trimmed)-len(strings.TrimLeft(trimmed, trimmed[:1]))]
	return line[:indent] + delimiter, start + indent + len(delimiter), start
}

// leftOpen returns the block a cut at offset at leaves needing a closing line.
func (s taskSection) leftOpen(at int) (markdownBlock, bool) {
	for _, block := range s.blocks {
		if block.start >= at {
			break
		}
		if at < block.end {
			// Only the block's own last line can already close it: one like it
			// above is part of the block.
			closed := block.closed && lineStart(s.text, at) == lineStart(s.text, block.end-1) && block.endsBy(s.text[:at])
			return block, block.closer != "" && !closed
		}
	}
	return markdownBlock{}, false
}

// runePrefix returns the longest prefix of text of at most limit bytes that
// does not split a character.
func runePrefix(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	for limit > 0 && !utf8.RuneStart(text[limit]) {
		limit--
	}
	return text[:max(limit, 0)]
}

// underlinesProtected reports whether an underlined paragraph names a section
// compaction keeps: by its last line, or by its text from the first line that
// can begin such a title, however it wraps.
func underlinesProtected(paragraph []string) bool {
	titles := []string{paragraph[len(paragraph)-1]}
	for i, line := range paragraph {
		lower := strings.ToLower(line)
		if strings.HasPrefix(lower, "execution") || strings.HasPrefix(lower, "plan") || strings.HasPrefix(lower, "status:") {
			titles = append(titles, strings.Join(paragraph[i:], " "))
			break
		}
	}
	for _, title := range titles {
		if heading, _ := h2Heading("## " + title); runtimeHeadings[heading] || isProtectedHeading(heading) {
			return true
		}
	}
	return false
}

// cutOutsideBlocks returns the longest prefix of the section, ending at a line
// break outside any of its code and HTML blocks, that is at most limit bytes
// long. The blocks are those the whole Task was read with.
func cutOutsideBlocks(section taskSection, limit int) string {
	text := section.text
	if len(text) <= limit {
		return text
	}
	safe, blocks := 0, section.blocks
	for end := lineEnd(text, 0); end <= limit && text[end-1] == '\n'; end = lineEnd(text, end) {
		for len(blocks) > 0 && blocks[0].end <= end {
			blocks = blocks[1:]
		}
		if len(blocks) == 0 || blocks[0].start >= end {
			safe = end
		}
	}
	return text[:safe]
}

const movedSectionsHeading = "\nMoved sections:\n\n"

func renderHistoryPointer(opts TaskCompaction, movedBytes int, moved []string) string {
	var b strings.Builder
	b.WriteString(TaskHistoryHeading + "\n\n")
	fmt.Fprintf(&b, "Sandman moved %d bytes of earlier Task content to `%s` to keep this Task near %d bytes. That file holds the complete Task as it was before. It is history: read it only when a detail you need is missing here and in the live repository, pull request and checks.\n", movedBytes, opts.ArchivePath, opts.Target)
	if len(moved) > 0 {
		b.WriteString(movedSectionsHeading)
		for _, heading := range moved {
			fmt.Fprintf(&b, "- %s\n", strings.TrimPrefix(heading, "## "))
		}
	}
	b.WriteString("\n" + taskHistoryEnd + "\n")
	return b.String()
}
