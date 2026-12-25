package prompt

import (
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
)

// openFence returns the delimiter of the code block content leaves open and the
// column it starts at, past any list or block quote markers, or zeros.
func openFence(content string) (open struct {
	char   byte
	column int
}) {
	blocks := readMarkdown(content, parser.NewContext()).blocks
	if n := len(blocks); n > 0 && !blocks[n-1].closed && blocks[n-1].end == len(content) && blocks[n-1].fence.char != 0 {
		open.char, open.column = blocks[n-1].fence.char, len(blocks[n-1].closer)-blocks[n-1].fence.length
	}
	return open
}

// planBeforeHistory is a Task whose given section is the oldest thing the agent
// appended, so it is the first to move if compaction does not keep it.
func planBeforeHistory(section string) string {
	return structuredTask(append([]string{section}, checkpoints(12, 1000)...)...)
}

// requireKept compacts task and checks that every kept text survives byte for
// byte while the oldest checkpoint moves.
func requireKept(t *testing.T, task string, kept ...string) TaskCompactionResult {
	t.Helper()
	got := compact(task, false)
	if !got.Compacted || strings.Contains(got.Content, "## Checkpoint 1\n") {
		t.Fatalf("compacted = %t (%s)", got.Compacted, got.Reason)
	}
	for _, text := range kept {
		if !strings.Contains(got.Content, text) {
			t.Errorf("lost %q", text)
		}
	}
	return got
}

// A `## ` line in an HTML comment or block is not a heading, so it does not
// split the plan that holds it.
func TestCompactTask_ReadsHeadingLinesInHTMLAsText(t *testing.T) {
	for name, hidden := range map[string]string{
		"comment": "<!--\n## draft\n-->",
		"block":   "<div>\n## draft\n</div>",
		"raw tag": "<pre>\n\n## draft\n</pre>",
	} {
		t.Run(name, func(t *testing.T) {
			plan := "\n## Plan\n\n" + hidden + "\n\nthe rest of the plan\n"

			requireKept(t, planBeforeHistory(plan), plan)
		})
	}
}

// A plan or status line CommonMark reads as part of a block still keeps the
// section that holds it.
func TestCompactTask_KeepsSectionsWhoseBlocksSwallowedProtectedTitles(t *testing.T) {
	plan := "## Plan\n\n- [ ] Verify the rollback.\n"
	for name, section := range map[string]string{
		"after a closing details tag":      "\n## Notes\n\n<details>\n\nlog\n\n</details>\n" + plan,
		"after a break tag":                "\n## Notes\n\n<br>\n" + plan,
		"inside a comment an arrow closes": "\n## Notes\n\n<!-- unfinished\n\n" + plan + "\nA --> B\n",
		"a status line in a raw block":     "\n## Notes\n\n<pre>\n## Status: already resolved\n</pre>\n",
	} {
		t.Run(name, func(t *testing.T) {
			requireKept(t, planBeforeHistory(section), section)
		})
	}
}

// A fence that ends only because its list item does was never closed, so what
// it holds is no bounded example.
func TestCompactTask_KeepsASectionWhoseExampleWasNeverClosed(t *testing.T) {
	for name, section := range map[string]string{
		"ended by the next item": "\n## Notes\n\n- new plan:\n  ```text\n  ## Plan\n- [ ] Verify the rollback.\n",
		"ended by prose":         "\n## Notes\n\n- new plan:\n  ```text\n  ## Plan\n\nVerify the rollback.\n",
		"ended by another block": "\n## Notes\n\n- new plan:\n  ```text\n  ## Plan\n```text\nVerify the rollback.\n```\n",
	} {
		t.Run(name, func(t *testing.T) {
			requireKept(t, planBeforeHistory("\n## Plan\n\nreal\n"+section), section)
		})
	}
}

// Code blocks held by lists and block quotes are code; an ATX heading indented
// inside a list item still starts a section.
func TestSplitTaskSections_ReadsNestedCodeBlocks(t *testing.T) {
	for name, tc := range map[string]struct{ content, want string }{
		"fence on a continuation line": {"- item\n\n  ```\n  ## code\n\n## After\n", "## After"},
		"never closed in an item":      {"- item\n  ```text\n  ## code\n## After\n", "## After"},
		"deeply nested":                {"- a\n  - b\n    - ```\n      ## code\n      ```\n## After\n", "## After"},
		"in a quote":                   {"> ```\n> ## code\n> ```\n## After\n", "## After"},
		"in a quoted list":             {"> - ```\n>   ## code\n## After\n", "## After"},
		"heading in a quote":           {"> ## quoted\n## After\n", "## After"},
		"heading after a list marker":  {"- ## item\n## After\n", "## After"},
		"heading indented in an item":  {"- item\n  ## Inside\n", "## Inside"},
	} {
		if got := strings.Join(headingsIn(tc.content), "|"); got != tc.want {
			t.Errorf("%s: headings = %q, want %q", name, got, tc.want)
		}
	}
	plan := "\n## Plan\n\n- step\n\n  ```\n  ## draft\n\nthe rest of the plan\n"
	requireKept(t, planBeforeHistory(plan), plan)
}

// An underlined heading starts a section when it is outside lists and quotes.
func TestSplitTaskSections_ReadsUnderlinedHeadings(t *testing.T) {
	for name, tc := range map[string]struct{ content, want string }{
		"one line":                   {"text\n\nTitle\n---\nbody\n", "## Title"},
		"wrapped":                    {"Two\nlines\n---\n", "## Two lines"},
		"CRLF":                       {"Title\r\n---\r\nbody\r\n", "## Title"},
		"rule after a list item":     {"- item\n---\n", ""},
		"rule after a quote":         {"> quoted\n---\n", ""},
		"rule after a blank line":    {"text\n\n---\n", ""},
		"inside a list item":         {"1. x\n\n   details\n   ---\n", ""},
		"inside a quote":             {"> Title\n> ---\n", ""},
		"double underline is an H1":  {"Title\n===\n", ""},
		"after a link definition":    {"[a]: b\n---\n", ""},
		"underline inside a fence":   {"```\nTitle\n---\n```\n", ""},
		"underline inside a comment": {"<!--\nTitle\n---\n-->\n", ""},
		"indented too far to be one": {"    Title\n    ---\n", ""},
		"seven number signs":         {"####### x\n---\n", "## ####### x"},
		"a hash tag":                 {"#tag\n---\n", "## #tag"},
	} {
		if got := strings.Join(headingsIn(tc.content), "|"); got != tc.want {
			t.Errorf("%s: headings = %q, want %q", name, got, tc.want)
		}
	}
}

// A line the section names cannot be read from starts no section.
func TestSplitTaskSections_StartsNoUnnamedSections(t *testing.T) {
	if sections := splitTaskSections("##\fx\n"); len(sections) != 1 {
		t.Fatalf("sections = %+v", sections)
	}
}

func TestCompactTask_MovesUnderlinedSectionsOnTheirOwn(t *testing.T) {
	notes := "Old notes\n---------\n\n" + paragraph("old", 500)

	got := requireKept(t, planBeforeHistory("\n## Plan\n\nkeep this\n\n"+notes), "\n## Plan\n\nkeep this\n\n")

	if strings.Contains(got.Content, notes) || !strings.Contains(got.Content, "\n- Old notes\n") {
		t.Fatalf("the underlined section did not move by name:\n%s", got.Content)
	}
}

// As CommonMark reads it, a line underlined with dashes ends the plan above it.
func TestCompactTask_AnUnderlineEndsThePlanAboveIt(t *testing.T) {
	plan := "\n## Plan\n\nfirst step\n\n"
	after := "a line of the log\n---\n\n" + paragraph("log", 500)

	got := requireKept(t, planBeforeHistory(plan+after), plan)

	if strings.Contains(got.Content, after) {
		t.Fatalf("the text under the underlined line stayed:\n%s", got.Content)
	}
}

// An underline is easily written by accident, so a protected underlined title
// keeps what is above it, and one that is no heading keeps its section.
func TestCompactTask_KeepsProtectedUnderlinedTitles(t *testing.T) {
	for name, section := range map[string]string{
		"with the section above": "\n## Notes\n\ntext\n\nExecution Checklist\n---\n\n- [ ] verify\n",
		"after other words":      "\n## Notes\n\ntext\n\nHere is the\nPlan\n---\n\n- [ ] verify\n",
		"under a list item":      "\n## Notes\n\n- item\nPlan\n---\n\n- [ ] verify\n",
	} {
		t.Run(name, func(t *testing.T) {
			requireKept(t, planBeforeHistory(section), section)
		})
	}
}

func TestCompactTask_ListsAWrappedTitleOnOneShortLine(t *testing.T) {
	title := strings.Repeat("a long wrapped title line\n", 20)

	got := compact(structuredTask(append([]string{"\n" + title + "---\n\nbody\n"}, checkpoints(12, 1000)...)...), false)

	if !got.Compacted || strings.Contains(got.Content, title) {
		t.Fatalf("compacted = %t (%s)", got.Compacted, got.Reason)
	}
	for _, line := range strings.Split(got.Content, "\n") {
		if strings.HasPrefix(line, "- a long wrapped") {
			if len(line) > maxLabel+8 {
				t.Fatalf("the pointer's line is %d bytes", len(line))
			}
			return
		}
	}
	t.Fatalf("the pointer does not name the section:\n%s", got.Content)
}

// A code or HTML block nothing ends is text, so a truncated log swallows
// nothing.
func TestSplitTaskSections_ReadsUnclosedBlocksAsText(t *testing.T) {
	for _, opener := range []string{"```", "~~~text", "<!--", "<pre>", "<script>", "<?php", "<!DOCTYPE", "<![CDATA["} {
		if got := strings.Join(headingsIn(opener+"\n## Real\n\ntext\n"), "|"); got != "## Real" {
			t.Errorf("%s: headings = %q", opener, got)
		}
	}
}

// A comment left open in Next Step is not ended by the marker after the next
// template heading, which would hide where the step ends.
func TestCompactTask_SandmanMarkersDoNotEndAnOpenComment(t *testing.T) {
	task := strings.Replace(structuredTask(checkpoints(10, 1000)...), "Implement the first slice.\n",
		"Implement the first slice.\n<!-- unfinished\n"+paragraph("now", 5000), 1)

	got := compactTo(task, 12*1024, true)

	if !got.Compacted || strings.Count(got.Content, "now now") > nextStepLimit/4 || !strings.Contains(strings.Join(headingsIn(got.Content), "|"), "## Required Order") {
		t.Fatalf("compacted = %t (%s):\n%s", got.Compacted, got.Reason, got.Content)
	}
}

// The history pointer lists moved titles above what is kept; one holding an
// arrow must not end a comment left open above the pointer.
func TestCompactTask_ThePointerDoesNotEndAnOpenComment(t *testing.T) {
	task := structuredTask("\n<!-- unfinished\n") + strings.Join(checkpoints(10, 1000), "")
	task = strings.Replace(task, "Implement the first slice.\n", "Implement the first slice.\n"+paragraph("now", 5000)+"\n## Retry A --> B\n\nnotes\n", 1)

	once := compact(task, true)

	if !once.Compacted || !strings.Contains(strings.Join(headingsIn(once.Content), "|"), TaskHistoryHeading) {
		t.Fatalf("compacted = %t (%s):\n%s", once.Compacted, once.Reason, once.Content)
	}
	if again := compact(once.Content+strings.Join(checkpoints(10, 1000), ""), true); strings.Count(again.Content, TaskHistoryHeading) != 1 {
		t.Fatalf("pointers = %d", strings.Count(again.Content, TaskHistoryHeading))
	}
}

// Moving what preceded an underlined title must not join it to the paragraph,
// list or quote that now precedes it.
func TestCompactTask_KeepsAnUnderlinedHeadingApart(t *testing.T) {
	newest := "Newest title\n---\n\nnewest notes\n"
	for name, last := range map[string]string{"paragraph": "last plan step", "list": "- last plan step", "quote": "> last plan step"} {
		t.Run(name, func(t *testing.T) {
			plan := "\n## Plan\n\n" + last + "\n"
			task := structuredTask(plan + "## Old\n\n```\n" + paragraph("old", 6000) + "```\n" + newest)

			got := compact(task, true)

			if !got.Compacted || !strings.Contains(got.Content, plan) || !strings.Contains(got.Content, newest) {
				t.Fatalf("compacted = %t (%s):\n%s", got.Compacted, got.Reason, got.Content)
			}
			if headings := strings.Join(headingsIn(got.Content), "|"); !strings.HasSuffix(headings, "## Plan|## Newest title") {
				t.Fatalf("headings = %q", headings)
			}
			if again := compact(got.Content, true); again.Compacted || again.Content != got.Content {
				t.Fatal("a second compaction changed the Task")
			}
		})
	}
}

// A note left after the history pointer can now follow other text; one starting
// with a rule must not turn the line above it into a heading.
func TestCompactTask_KeepsANoteApartFromWhatNowPrecedesIt(t *testing.T) {
	once := compact(structuredTask(checkpoint(1, 9000)), false)
	if !once.Compacted {
		t.Fatalf("setup: %s", once.Reason)
	}
	plan := "## Plan\n\nlast plan step\n"
	older := "## Old\n\n" + paragraph("old", 6000) + "\n"
	task := strings.Replace(once.Content, TaskHistoryHeading, older+plan+TaskHistoryHeading, 1)
	task = strings.Replace(task, taskHistoryEnd+"\n", taskHistoryEnd+"\n---\n\nnewest note\n", 1)

	got := compact(task, true)

	if !got.Compacted || !strings.Contains(got.Content, plan+"\n---\n\nnewest note\n") {
		t.Fatalf("compacted = %t (%s):\n%s", got.Compacted, got.Reason, got.Content)
	}
}

// An indented heading kept in Next Step after what preceded it moved must not
// join the list item above it either.
func TestCompactTask_KeepsAnIndentedHeadingInNextStepApart(t *testing.T) {
	step := "Implement the first slice.\n" + paragraph("now", 5000) + "## Plan\n\n- last plan step\n## Old\n\n```\n" +
		paragraph("old", 3000) + "```\n  Other\n  ---\n\n```\n## Plan\n```\n"
	task := strings.Replace(structuredTask(checkpoints(10, 1000)...), "Implement the first slice.\n", step, 1)

	got := compact(task, true)

	if !got.Compacted || !strings.Contains(strings.Join(headingsIn(got.Content), "|"), "## Plan|## Other") {
		t.Fatalf("compacted = %t (%s):\n%s", got.Compacted, got.Reason, got.Content)
	}
}

// Cutting a Next Step can close a fence the Task read as text, taking with it
// a heading that was in the log; that must not stop the compaction.
func TestCompactTask_CapsALogInNextStepThatReadsAsAHeading(t *testing.T) {
	step := "Implement the first slice.\n\nLast run:\n```\nFAIL TestX\n---\n" + strings.Repeat("trace line here\n", 600)
	task := strings.Replace(structuredTask(checkpoints(10, 1000)...), "Implement the first slice.\n", step, 1)

	got := compact(task, true)

	if !got.Compacted || strings.Count(got.Content, "trace line here") > nextStepLimit/16 || strings.Contains(got.Content, "## Checkpoint 1\n") {
		t.Fatalf("compacted = %t (%s)", got.Compacted, got.Reason)
	}
	if again := compact(got.Content, true); again.Compacted {
		t.Fatal("a second compaction changed the Task")
	}
}

// Wherever the limit falls on a heading line longer than the section's name,
// the step is still cut.
func TestCompactTask_CutsBeforeAHeadingLineThatDoesNotFit(t *testing.T) {
	for name, heading := range map[string]string{"trailing spaces": "## Aa      \n", "closing signs": "## Aa ######\n", "CRLF": "## Aa\r\n"} {
		for padding := 3985; padding < 4015; padding++ {
			step := "Implement the first slice.\n" + strings.Repeat("x", padding) + "\n" + heading + paragraph("tail", 600)
			task := strings.Replace(structuredTask(checkpoints(10, 1000)...), "Implement the first slice.\n", step, 1)

			if got := compact(task, true); !got.Compacted {
				t.Fatalf("%s, padding %d: %s", name, padding, got.Reason)
			}
		}
	}
}

// A blank line cannot keep an indented title out of a list; a rule can.
func TestCompactTask_KeepsAnIndentedHeadingApart(t *testing.T) {
	task := structuredTask("\n## Plan\n\n- last plan step\n## Old\n\n```\n" + paragraph("old", 6000) + "```\n  Newest title\n  ---\n")

	got := compact(task, true)

	headings := strings.Join(headingsIn(got.Content), "|")
	if !got.Compacted || !strings.HasSuffix(headings, "## Plan|## Newest title") || !strings.Contains(got.Content, "- last plan step\n\n***\n\n  Newest title\n  ---\n") {
		t.Fatalf("compacted = %t (%s), headings %q:\n%s", got.Compacted, got.Reason, headings, got.Content)
	}
}

// A marker between an underlined title and its underline would break the
// heading, so an underlined Next Step is never marked.
func TestMarkTemplate_LeavesAnUnderlinedNextStepUnmarked(t *testing.T) {
	template := "# Task\n\nNext Step\n---\n\nStart.\n\n## Footer\n\nF.\n"

	marked := markTemplate(template, testNonce)

	if strings.Contains(marked, nextStepStartMarker) || strings.Contains(marked, nextStepEndMarker) ||
		!strings.Contains(marked, "Next Step\n---\n") || !strings.Contains(marked, taskEndMarker) {
		t.Fatalf("marked:\n%s", marked)
	}
}

// The markers bound a marked Next Step whatever headings the agent adds to it.
func TestCompactTask_CapsNextStepWithAddedHeadings(t *testing.T) {
	for name, added := range map[string]string{"H1": "# Notes\n", "underlined": "Notes\n---\n"} {
		t.Run(name, func(t *testing.T) {
			step := "Implement the first slice.\n\n" + added + "\n" + paragraph("older", 3000) + paragraph("oldest", 3000)
			task := strings.Replace(structuredTask(checkpoints(4, 1000)...), "Implement the first slice.\n", step, 1)

			got := compact(task, false)

			if !got.Compacted || strings.Contains(got.Content, "oldest oldest") || !strings.Contains(got.Content, "## Required Order") {
				t.Fatalf("compacted = %t (%s):\n%s", got.Compacted, got.Reason, got.Content)
			}
		})
	}
}

// Cutting inside an HTML block closes it, as cutting a code block does.
func TestCompactTask_ClosesAnHTMLBlockItCutsInNextStep(t *testing.T) {
	for name, block := range map[string]struct{ open, prefix, closer string }{
		"raw tag":              {"<pre>\n", "", "</pre>"},
		"quoted a declaration": {"> <!DOCTYPE\n", "> ", "> >"},
	} {
		t.Run(name, func(t *testing.T) {
			step := block.open + block.prefix + "NOW: fix the test.\n" + strings.Repeat(block.prefix+"FAIL some test line\n", 300) + block.closer
			task := strings.Replace(structuredTask(checkpoints(12, 1000)...), "Implement the first slice.", step, 1)

			got := compact(task, true)

			from, to := strings.Index(got.Content, nextStepHeading), strings.Index(got.Content, "## Required Order")
			if !got.Compacted || from < 0 || to < from {
				t.Fatalf("compacted = %t (%s)", got.Compacted, got.Reason)
			}
			kept := got.Content[from:to]
			if !strings.Contains(kept, "NOW: fix the test.") || !strings.Contains(kept, "\n"+block.closer+"\n") ||
				len(kept) < nextStepLimit/2 || len(kept) > nextStepLimit+100 {
				t.Fatalf("kept %d bytes: %q", len(kept), kept[max(len(kept)-200, 0):])
			}
			if again := compact(got.Content, true); again.Compacted || again.Content != got.Content {
				t.Fatal("a second compaction changed the Task")
			}
		})
	}
}

// A comment is no text, so none is cut into: the step is cut before it, or left
// whole.
func TestCompactTask_NeverCutsIntoAComment(t *testing.T) {
	for name, block := range map[string]struct{ open, prefix, closer string }{
		"comment":          {"<!--\n", "", "-->"},
		"quoted a comment": {"> <!--\n", "> ", "> -->"},
	} {
		comment := block.open + strings.Repeat(block.prefix+"FAIL some test line\n", 300) + block.closer
		for placing, step := range map[string]struct {
			text string
			cut  bool
		}{
			"first":      {comment, false},
			"after text": {openingText + "\n" + comment, true},
		} {
			t.Run(name+" "+placing, func(t *testing.T) {
				task := strings.Replace(structuredTask(checkpoints(12, 1000)...), "Implement the first slice.", step.text, 1)

				got := compact(task, true)

				from, to := strings.Index(got.Content, nextStepHeading), strings.Index(got.Content, "## Required Order")
				if !got.Compacted || from < 0 || to < from {
					t.Fatalf("compacted = %t (%s)", got.Compacted, got.Reason)
				}
				kept := got.Content[from:to]
				if cut := !strings.Contains(kept, step.text); cut != step.cut || cut && (strings.Contains(kept, "FAIL") || len(kept) > nextStepLimit) {
					t.Fatalf("kept %d bytes: %q", len(kept), kept[max(len(kept)-200, 0):])
				}
				if again := compact(got.Content, true); again.Compacted {
					t.Fatal("a second compaction changed the Task")
				}
			})
		}
	}
}

// FuzzCompactTask checks, whatever an agent appends, that the sections are
// slices of the Task, that compaction writes only those and its pointer, and
// that compacting again changes nothing.
func FuzzCompactTask(f *testing.F) {
	for _, seed := range []string{
		"## Plan\n\n<!--\n## draft\n-->\n",
		"    indented\n\n<!--\n<!-- sandman:x -->\n## Hidden\n-->\nNotes\n---\n",
		"Title\n---\n\n- item\n  ```\n  ## code\n",
		"```text\nlog\n## Plan\n```\n",
		"> quote\n## Old\nExecution\nChecklist\n---\n",
		"<!-- open\n\n## Runtime Context\n<pre>\r\n## A --> B\r\n",
		"- ```\n## Status: x\n\t## tab\n  Title\n  ===\n",
		"[a]: b\n---\n## Sandman Task History\n\nSandman moved \n<!-- end of Sandman Task History -->\nnote\n---\n",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, appended string) {
		task := structuredTask(checkpoint(1, 2000), "\n"+appended, checkpoint(2, 2000), "\n"+appended+"\n", checkpoint(3, 3000))

		var joined strings.Builder
		for _, section := range splitTaskSections(task) {
			joined.WriteString(section.text)
		}
		if joined.String() != task {
			t.Fatalf("the sections are not the Task:\n%q", task)
		}
		got := compact(task, true)
		if !got.Compacted {
			if got.Content != task {
				t.Fatalf("an uncompacted Task changed (%s)", got.Reason)
			}
			return
		}
		if strings.Contains(got.Reason, "could not be read") || len(got.Content) >= len(task) {
			t.Fatalf("grew or failed: %s", got.Reason)
		}
		// Apart from the pointer and the rules that keep an indented note out of
		// a list, every line written is the Task's, in order.
		from := strings.Index(got.Content, TaskHistoryHeading+"\n\nSandman moved ")
		_, end := findLine(got.Content[from:], taskHistoryEnd)
		original := strings.Split(task, "\n")
		for _, line := range strings.Split(got.Content[:from]+got.Content[from+end:], "\n") {
			if strings.TrimSpace(line) == "" || line+"\n\n" == joinRule {
				continue
			}
			for len(original) > 0 && original[0] != line {
				original = original[1:]
			}
			if len(original) == 0 {
				t.Fatalf("not the Task's lines in order: %q\nin %q", line, task)
			}
			original = original[1:]
		}
		if again := compact(got.Content, true); again.Compacted {
			t.Fatalf("compacting again changed the Task:\n%q\nto %q", got.Content, again.Content)
		}
	})
}

func TestCompactTask_LeavesTheTaskAloneWhenTheParserFails(t *testing.T) {
	task := structuredTask(checkpoints(12, 1000)...)
	bounds, _ := MarkedTaskBounds(task, testNonce)
	unmarked := strings.Replace(DefaultPrompt(), "{{ISSUE_BODY}}", testIssue, 1)
	parse := parseMarkdown
	t.Cleanup(func() { parseMarkdown = parse })
	parseMarkdown = func([]byte, parser.Context) ast.Node { panic("boom") }

	got := CompactTask(task, TaskCompaction{Force: true, Target: testTarget, Bounds: &bounds})

	if got.Compacted || got.Content != task || !strings.Contains(got.Reason, "could not be read") {
		t.Fatalf("compacted = %t, reason = %q", got.Compacted, got.Reason)
	}
	if _, ok := MarkedTaskBounds(task, testNonce); ok {
		t.Error("located a marked Task")
	}
	if _, ok := BuiltInTaskBounds(RenderConfig{}, unmarked, testIssue); ok {
		t.Error("located an unmarked Task")
	}
	if markTemplate(testTemplate(), testNonce) != testTemplate() {
		t.Error("marked a template")
	}
}

// Reading is linear: under the race detector, which CI runs with, each of these
// takes far longer than the limit if it is quadratic.
func TestSplitTaskSections_ReadsAdversarialTasksQuickly(t *testing.T) {
	for name, content := range map[string]string{
		"comments":             strings.Repeat("<!--\ntext\n", 40_000),
		"fences":               strings.Repeat("```go\ntext\n", 40_000),
		"a long marker line":   strings.Repeat("<!--\n", 20_000) + strings.Repeat(" ", 1_000_000) + "<!-- sandman:x -->\n",
		"nested quotes":        strings.Repeat(">", 120_000) + "\n",
		"nested lists":         strings.Repeat("- ", 60_000) + "x\n",
		"deep lines":           strings.Repeat(strings.Repeat("> ", 100)+"x\n", 2_000),
		"link definitions":     strings.Repeat("[a]: b\n", 100_000),
		"underlined headings":  strings.Repeat("a\n---\n\n", 20_000),
		"one long paragraph":   strings.Repeat("word `x` [y]( <z\n", 40_000),
		"markers in a comment": "<!--" + strings.Repeat(" ", 200_000) + "\n" + strings.Repeat("<!-- sandman:x -->\n", 20_000) + "-->\n",
		"closed code and HTML": strings.Repeat("```\nx\n```\n<!-- y -->\n## H\n", 8_000),
	} {
		start := time.Now()
		splitTaskSections(content)
		if elapsed := time.Since(start); elapsed > 20*time.Second {
			t.Errorf("%s: %d bytes took %s", name, len(content), elapsed)
		}
	}
}

func TestCompactTask_CompactsALargeTaskQuickly(t *testing.T) {
	task := structuredTask(strings.Repeat("\n## Checkpoint\n\n- x\n\nNotes\n---\n\n```\ny\n```\n", 8_000))
	start := time.Now()

	got := compact(task, true)

	if elapsed := time.Since(start); !got.Compacted || elapsed > 20*time.Second {
		t.Fatalf("compacted = %t (%s) in %s", got.Compacted, got.Reason, elapsed)
	}
}

// Sections the review settings run into go before the pointer in one piece, so
// a long run of them costs memory in proportion to its length: twice as many
// allocate about twice as much, not four times.
func TestCompactTask_KeepsALongSettingsSpanInLinearMemory(t *testing.T) {
	template := "# Task\n\n## Issue\n\n{{ISSUE_BODY}}\n\n## Next Step\n\nStart.\n\n## Runtime Context\n\n- Base branch: `main`\n"
	allocated := func(sections int) uint64 {
		task := renderMarked(template, "Issue.") + "\n" + strings.Repeat("a\n---\n\n", sections) + "## Checkpoint 1\n\n" + paragraph("c", 3000)
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		got := compact(task, true)
		runtime.ReadMemStats(&after)
		if !got.Compacted || strings.Contains(got.Content, "## Checkpoint 1\n") {
			t.Fatalf("compacted = %t (%s)", got.Compacted, got.Reason)
		}
		return after.TotalAlloc - before.TotalAlloc
	}

	if small, large := allocated(8_000), allocated(16_000); large > 3*small {
		t.Fatalf("twice the sections allocate %d bytes, over three times %d", large, small)
	}
}

// An indented code block is code too: the cut goes before it.
func TestCompactTask_CutsNextStepOutsideIndentedCode(t *testing.T) {
	step := "Implement the first slice.\n\n" + paragraph("now", 2600) + "\n" + strings.Repeat("    trace line here\n", 200)
	task := strings.Replace(structuredTask(checkpoints(10, 1000)...), "Implement the first slice.\n", step, 1)

	got := compact(task, true)

	if !got.Compacted || !strings.Contains(got.Content, "now now") || strings.Contains(got.Content, "trace line here") {
		t.Fatalf("compacted = %t (%s), %d log lines kept", got.Compacted, got.Reason, strings.Count(got.Content, "trace line here"))
	}
}

// A marker does not end a comment, and does not stop the comment's own closer
// from ending it.
func TestSplitTaskSections_ReadsPastMarkersToACommentsCloser(t *testing.T) {
	for name, tc := range map[string]struct{ content, want string }{
		"closed after a marker": {"<!--\n## Hidden\n<!-- sandman:note abc -->\nmore comment\n-->\n\n## Visible\n", "## Visible"},
		"only a marker":         {"<!--\n## Real\n<!-- sandman:note abc -->\n## After\n", "## Real|## After"},
		"after the pointer end": {"<!--\n" + taskHistoryEnd + "\n## Hidden\n-->\n## Visible\n", "## Visible"},
		"a marker on its own":   {"<!-- sandman:note abc -->\n## Real\n-->\n", "## Real"},
	} {
		if got := strings.Join(headingsIn(tc.content), "|"); got != tc.want {
			t.Errorf("%s: headings = %q, want %q", name, got, tc.want)
		}
	}
}

// The budget counts exactly the blank lines compaction writes, so a Task that
// fits keeps everything that fits.
func TestCompactTask_SizesTheBlankLinesItWrites(t *testing.T) {
	notes := "Notes\n-----\n\n" + paragraph("n", 1000)
	for name, history := range map[string][]string{
		"none written": {checkpoint(1, 5000), checkpoint(2, 1000), "\n" + notes},
		"one written":  {"\n## Plan\n\nlast plan step\n", "## Old\n\n```\n" + paragraph("old", 6000) + "```\n", notes},
		"two written":  {"\n## Plan\n\nlast plan step", "\n## Old\n\n```\n" + paragraph("old", 6000) + "```\n", notes},
	} {
		t.Run(name, func(t *testing.T) {
			task := structuredTask(history...)
			got := compact(task, true)
			if !got.Compacted || !strings.Contains(got.Content, notes) {
				t.Fatalf("compacted = %t (%s)", got.Compacted, got.Reason)
			}

			exact := compactTo(task, got.After, true)

			if strings.Join(exact.Moved, "|") != strings.Join(got.Moved, "|") || exact.After != got.After {
				t.Fatalf("at a target of %d bytes it moved %q instead of %q", got.After, exact.Moved, got.Moved)
			}
		})
	}
}

// The cut reads the Task as section discovery does: a marker line inside a
// comment does not end it, so the cut goes before the comment, or closes it.
func TestCompactTask_CutsNextStepAsTheTaskIsRead(t *testing.T) {
	comment := "<!-- real comment\n<!-- sandman:note abc -->\n" + strings.Repeat("comment line\n", 200) + "-->\n"
	for name, tc := range map[string]struct {
		before int
		inside bool
	}{
		"before the comment": {before: 2600},
		"inside the comment": {before: 100, inside: true},
	} {
		t.Run(name, func(t *testing.T) {
			step := "Implement the first slice.\n\n" + paragraph("now", tc.before) + "\n" + comment
			task := strings.Replace(structuredTask(checkpoints(10, 1000)...), "Implement the first slice.\n", step, 1)

			got := compact(task, true)

			from, to := strings.Index(got.Content, nextStepHeading), strings.Index(got.Content, "## Required Order")
			if !got.Compacted || from < 0 || to < from {
				t.Fatalf("compacted = %t (%s)", got.Compacted, got.Reason)
			}
			kept := got.Content[from:to]
			if strings.Contains(kept, "comment line") != tc.inside || tc.inside && !strings.Contains(kept, "comment li\n-->\n") && !strings.Contains(kept, "\n-->\n") {
				t.Fatalf("kept %d comment lines: %q", strings.Count(kept, "comment line"), kept[max(len(kept)-200, 0):])
			}
		})
	}
}

// What ends a fence is exactly what the parser takes to end it.
func TestSplitTaskSections_ClosesFencesAsTheParserDoes(t *testing.T) {
	for name, tc := range map[string]struct{ content, want string }{
		"a non-breaking space after":  {"```text\n``` \n## Visible\n", "## Visible"},
		"spaces and tabs after":       {"```text\n## code\n``` \t\n## Visible\n", "## Visible"},
		"CRLF":                        {"```text\r\n## code\r\n```\r\n## Visible\r\n", "## Visible"},
		"indented by a tab":           {"```text\n\t```\n## Visible\n", "## Visible"},
		"indented by three":           {"```text\n## code\n   ```\n## Visible\n", "## Visible"},
		"a non-breaking space before": {"```text\n ```\n## Visible\n", "## Visible"},
		"a raw tag's closer":          {"<pre>\n## code\n</PRE>\n## Visible\n", "## Visible"},
	} {
		if got := strings.Join(headingsIn(tc.content), "|"); got != tc.want {
			t.Errorf("%s: headings = %q, want %q", name, got, tc.want)
		}
	}
}

// Goldmark 1.8.8 treats a standalone closing raw tag as a type-7
// block. A spaced closer is not a type-1 closure; the new block runs
// through the next blank line without interpreting its contents as headings.
func TestSplitTaskSections_StandaloneClosingRawTag(t *testing.T) {
	content := "<pre>\n## code\n</PRE >\n## still HTML\n\n## Visible\n"
	if got, want := strings.Join(headingsIn(content), "|"), "## code|## Visible"; got != want {
		t.Fatalf("headings = %q, want %q", got, want)
	}
}

// Checking a template's Next Step sections looks at each heading once.
func TestBuiltInTaskBounds_ChecksATemplateInLinearMemory(t *testing.T) {
	task := strings.Replace(DefaultPrompt(), "{{ISSUE_BODY}}", testIssue, 1)
	allocated := func(steps int) uint64 {
		template := strings.Replace(DefaultPrompt(), "## Completion Requirements\n",
			strings.Repeat("## Next Step\n\nx\n\n", steps)+"## Completion Requirements\n", 1)
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		_, ok := BuiltInTaskBounds(RenderConfig{PromptFlag: template}, task, testIssue)
		runtime.ReadMemStats(&after)
		if !ok {
			t.Fatal("the layout was not located")
		}
		return after.TotalAlloc - before.TotalAlloc
	}

	if small, large := allocated(4_000), allocated(8_000); large > 3*small {
		t.Fatalf("twice the headings allocate %d bytes, over three times %d", large, small)
	}
}

// Wherever the limit falls, a cut Next Step leaves no block open, whatever
// looks like a delimiter inside it or would once a line is cut short.
func TestCompactTask_NeverLeavesABlockOpenAtTheLimit(t *testing.T) {
	more := strings.Repeat("more output\n", 100)
	for name, tc := range map[string]struct{ before, after string }{
		"a fence indented too far":      {"```markdown\n", "\n    ```\n" + more + "```\n"},
		"a quoted fence in a fence":     {"```markdown\n", "\n> ```\n" + more + "```\n"},
		"a tabbed fence in a fence":     {"```markdown\n", "\n\t```\n" + more + "```\n"},
		"a fence with words in a fence": {"```\n", "\n```bash\n" + more + "```\n"},
		"an inline span cut short":      {"``` ", " `x`\n"},
	} {
		t.Run(name, func(t *testing.T) {
			for padding := 4000; padding < 4045; padding++ {
				step := tc.before + strings.Repeat("x", padding) + tc.after
				task := strings.Replace(structuredTask(checkpoints(10, 1000)...), "Implement the first slice.\n", step, 1) +
					"\n## Plan\n\n```\nkeep\n```\n"

				got := compact(task, true)

				to := strings.Index(got.Content, "## Required Order")
				if !got.Compacted || to < 0 || openFence(got.Content[:to]).char != 0 {
					t.Fatalf("padding %d: compacted = %t (%s)", padding, got.Compacted, got.Reason)
				}
			}
		})
	}
}

// requireClosedBlocks checks that content, read as CommonMark does, leaves no
// code or HTML block unclosed and holds want of them.
func requireClosedBlocks(t *testing.T, content string, want int, at string) {
	t.Helper()
	blocks := readMarkdown(content, parser.NewContext()).blocks
	open := 0
	for _, block := range blocks {
		if !block.closed {
			open++
		}
	}
	if open != 0 || len(blocks) != want {
		t.Fatalf("%s: %d blocks, %d unclosed, want %d closed:\n%s", at, len(blocks), open, want, content[max(len(content)-200, 0):])
	}
}

// A quoted fence cut short is closed inside its quote, wherever the limit
// falls around a line break.
func TestCompactTask_ClosesAQuotedFenceInItsQuote(t *testing.T) {
	for name, quote := range map[string]struct{ open, next string }{
		"quote":       {"> ```\n> ", "> "},
		"quoted list": {"> - ```\n>   ", ">   "},
	} {
		t.Run(name, func(t *testing.T) {
			for padding := 3900; padding < 3945; padding++ {
				step := quote.open + strings.Repeat("x", padding) + "\n" + strings.Repeat(quote.next+"short output line\n", 240) + quote.next + "```\n"
				task := strings.Replace(structuredTask(checkpoints(10, 1000)...), "Implement the first slice.\n", step, 1)

				got := compact(task, true)

				from, to := strings.Index(got.Content, nextStepHeading), strings.Index(got.Content, "## Required Order")
				if !got.Compacted || from < 0 || to < from {
					t.Fatalf("padding %d: compacted = %t (%s)", padding, got.Compacted, got.Reason)
				}
				// The body marker is a comment; the other block is the fence.
				requireClosedBlocks(t, got.Content[from:to], 2, fmt.Sprint("padding ", padding))
			}
		})
	}
}

// A moved title is listed as text: it neither ends a block left open above the
// pointer nor opens one inside it.
func TestCompactTask_ListsTitlesAsText(t *testing.T) {
	for name, tc := range map[string]struct{ above, title string }{
		"an arrow below a declaration": {"\n<!DOCTYPE\n", "## Option A > Option B"},
		"an arrow below a comment":     {"\n<!-- unfinished\n", "## Retry A --> B"},
		"a fence":                      {"", "## ```"},
		"a tag":                        {"", "## <pre> output"},
	} {
		t.Run(name, func(t *testing.T) {
			task := structuredTask(tc.above) + strings.Join(checkpoints(10, 1000), "")
			task = strings.Replace(task, "Implement the first slice.\n",
				"Implement the first slice.\n"+paragraph("now", 5000)+"\n"+tc.title+"\n\nnotes\n", 1)

			got := compact(task, true)

			if !got.Compacted {
				t.Fatalf("not compacted: %s", got.Reason)
			}
			if again := compact(got.Content, true); again.Compacted {
				t.Fatal("a second compaction changed the Task")
			}
		})
	}
}

// A result whose blocks are not the ones written into it is not applied.
func TestReadsAs_ComparesBlocksAsWellAsSections(t *testing.T) {
	content := "## A\n\n```\ncode\n```\n"
	var want outline
	want.copied(readTask(content), 0, len(content), 0)

	if !readsAs(content, want) || readsAs("## A\n\n```\ncode\n~~~\n", want) || readsAs("## A\n\n> ```\n\n> ```\n", want) {
		t.Fatalf("outline = %+v", want)
	}
}

// A note kept after an earlier pointer can now follow a list item holding an
// open fence; it must not join either.
func TestCompactTask_KeepsAnIndentedNoteOutOfAnOpenBlock(t *testing.T) {
	once := compact(structuredTask(checkpoint(1, 9000)), false)
	if !once.Compacted {
		t.Fatalf("setup: %s", once.Reason)
	}
	for name, plan := range map[string]string{
		"after a list item with a fence": "## Plan\n\n- last plan step\n  ```text\n  x\n",
		"after a list item":              "## Plan\n\n- last plan step\n",
	} {
		t.Run(name, func(t *testing.T) {
			task := strings.Replace(once.Content, TaskHistoryHeading, "## Old\n\n"+paragraph("old", 6000)+"\n"+plan+TaskHistoryHeading, 1)
			task = strings.Replace(task, taskHistoryEnd+"\n", taskHistoryEnd+"\n\n  operator note\n", 1)

			got := compact(task, true)

			note := strings.Index(got.Content, "  operator note\n")
			if !got.Compacted || note < 0 || !strings.Contains(got.Content, plan) {
				t.Fatalf("compacted = %t (%s):\n%s", got.Compacted, got.Reason, got.Content)
			}
			for _, block := range readTask(got.Content).blocks {
				if block.start <= note && note < block.end {
					t.Fatalf("the note joined a block:\n%s", got.Content)
				}
			}
			// A rule ends whatever list is open above the note.
			if !strings.Contains(got.Content[len(plan):note], "\n***\n") {
				t.Fatalf("nothing ends the list above the note:\n%s", got.Content)
			}
		})
	}
}

// A line cut short inside a quote's markers would end an inner quote, so the
// cut goes back to the line before.
func TestCompactTask_ClosesABlockInANestedQuote(t *testing.T) {
	for name, block := range map[string]struct{ open, closer string }{
		"a fence":   {"```", "```"},
		"a comment": {"<!--", "-->"},
	} {
		t.Run(name, func(t *testing.T) {
			for padding := 3890; padding < 3935; padding++ {
				step := "> > " + block.open + "\n> > " + strings.Repeat("x", padding) + "\n" +
					strings.Repeat("> > short output line\n", 240) + "> > " + block.closer + "\n"
				task := strings.Replace(structuredTask(checkpoints(10, 1000)...), "Implement the first slice.\n", step, 1)

				got := compact(task, true)

				from, to := strings.Index(got.Content, nextStepHeading), strings.Index(got.Content, "## Required Order")
				if !got.Compacted || from < 0 || to < from {
					t.Fatalf("padding %d: compacted = %t (%s)", padding, got.Compacted, got.Reason)
				}
				requireClosedBlocks(t, got.Content[from:to], 2, fmt.Sprint("padding ", padding))
			}
		})
	}
}

// A block's end counts as much as its start.
func TestReadsAs_ComparesWhereBlocksEnd(t *testing.T) {
	content := "## A\n\n- item\n  ```\n  code\n\nnote\n"
	var want outline
	want.copied(readTask(content), 0, len(content), 0)

	if !readsAs(content, want) || readsAs("## A\n\n- item\n  ```\n  code\n\n  note\n", want) {
		t.Fatalf("outline = %+v", want)
	}
}

// A comment can end on the line that opens it, so a cut after that needs no
// closer.
func TestCompactTask_CutsAfterACommentClosedOnItsOwnLine(t *testing.T) {
	for name, opener := range map[string]string{"a marker": "<!-- sandman:note -->", "quoted": "> - <!-- sandman:note -->", "a comment": "<!-- note -->"} {
		t.Run(name, func(t *testing.T) {
			step := opener + strings.Repeat("y", 4300) + "\n"
			task := strings.Replace(structuredTask(checkpoints(10, 1000)...), "Implement the first slice.\n", "Implement the first slice.\n"+step, 1)

			got := compact(task, true)

			from, to := strings.Index(got.Content, nextStepHeading), strings.Index(got.Content, "## Required Order")
			if !got.Compacted || from < 0 || to-from < nextStepLimit/2 || strings.Contains(got.Content[from:to], "\n-->") {
				t.Fatalf("compacted = %t (%s), kept %d bytes", got.Compacted, got.Reason, to-from)
			}
		})
	}
}

// openingText opens a Next Step with more than half the limit, so that a cut
// stopping right after it is still made.
var openingText = "Implement the first slice.\n" + paragraph("now", nextStepLimit/2)

// Closing a block cut inside can end a comment left open above it. The cut is
// then made before the block rather than refused.
func TestCompactTask_FallsBackToACarefulCut(t *testing.T) {
	step := openingText + "<!--\n- <!--" + strings.Repeat("y", 4300) + "\n"
	task := strings.Replace(structuredTask(checkpoints(10, 1000)...), "Implement the first slice.\n", "Implement the first slice.\n"+step, 1)

	got := compact(task, true)

	if !got.Compacted || strings.Contains(got.Content, "## Checkpoint 1\n") || strings.Contains(got.Content, "yyyy") {
		t.Fatalf("compacted = %t (%s)", got.Compacted, got.Reason)
	}
}

// What is written before a kept section after a cut counts against the limit,
// so compacting again changes nothing.
func TestCompactTask_ACutWithAKeptSectionStaysCut(t *testing.T) {
	for padding := 3990; padding < 4060; padding++ {
		step := "Implement the first slice.\n" + strings.Repeat("x", padding) + "\n## Old\n\nold\n  ## Plan\n\n- keep\n"
		task := strings.Replace(structuredTask(checkpoints(10, 1000)...), "Implement the first slice.\n", step, 1)

		got := compact(task, true)

		if !got.Compacted {
			t.Fatalf("padding %d: %s", padding, got.Reason)
		}
		if again := compact(got.Content, true); again.Compacted {
			t.Fatalf("padding %d: a second compaction moved %q", padding, again.Moved)
		}
	}
}

// Only one separator can count against Next Step's limit, the one after the
// last text of its own, however many kept sections could join it.
func TestCompactTask_ReservesOneSeparatorInNextStep(t *testing.T) {
	kept := strings.Repeat("  ## Status: verified\n\n", 600)
	for name, tc := range map[string]struct {
		step  string
		least int
	}{
		"a short step":        {"CURRENT: run the tests.\n\n## Old attempts\n\n" + paragraph("old", 5000) + "\n", 0},
		"a step at the limit": {"CURRENT: run the tests.\n" + paragraph("now", 6000) + "\n## Old attempts\n\nold\n\n", nextStepLimit - 64},
	} {
		t.Run(name, func(t *testing.T) {
			task := strings.Replace(structuredTask(checkpoints(30, 1000)...), "Implement the first slice.\n", tc.step+kept, 1)

			got := compactTo(task, 36*1024, true)

			from, to := strings.Index(got.Content, nextStepHeading), strings.Index(got.Content, "  ## Status: verified")
			if !got.Compacted || from < 0 || to < from || !strings.Contains(got.Content[from:to], "CURRENT: run the tests.") {
				t.Fatalf("compacted = %t (%s), moved %.200q", got.Compacted, got.Reason, got.Moved)
			}
			if to-from < tc.least || to-from > nextStepLimit+64 || strings.Count(got.Content, "  ## Status: verified") != 600 {
				t.Fatalf("kept %d bytes of the step", to-from)
			}
			if again := compactTo(got.Content, 36*1024, true); again.Compacted {
				t.Fatalf("a second compaction moved %.200q", again.Moved)
			}
		})
	}
}

// A heading inside a list item is read with the list above it, so history moves
// them together.
func TestCompactTask_MovesAListsHeadingsWithTheList(t *testing.T) {
	for name, lines := range map[string]string{
		"a fence after the heading":   "- - </pre>\n  ## Status: z\n  ```",
		"deeper text after the title": "- item\n  ## Status: z\n    ***",
		"a comment in the list":       "- - <!DOCTYPE\n  ## Notes\n    -->",
		"plain notes":                 "- item\n  ## Notes\n  text",
	} {
		t.Run(name, func(t *testing.T) {
			task := structuredTask(checkpoint(1, 2000), "\n"+lines+"\n", checkpoint(2, 2000), "\n"+lines+"\n", checkpoint(3, 3000))

			got := compact(task, true)

			if !got.Compacted {
				t.Fatalf("not compacted: %s", got.Reason)
			}
			first, _, _ := strings.Cut(lines, "\n")
			heading := strings.Split(lines, "\n")[1]
			if strings.Count(got.Content, first+"\n"+heading+"\n") != strings.Count(got.Content, heading+"\n") {
				t.Fatalf("a heading was parted from its list:\n%s", got.Content[strings.Index(got.Content, TaskHistoryHeading):])
			}
		})
	}
}

// A quote marker's ">" does not close a declaration inside the quote.
func TestCompactTask_ClosesADeclarationCutInAQuote(t *testing.T) {
	for name, quote := range map[string]struct{ first, next string }{
		"quote":        {"> ", "> "},
		"nested quote": {"> > ", "> > "},
		"quoted list":  {"> - ", ">   "},
	} {
		t.Run(name, func(t *testing.T) {
			step := quote.first + "<!DOCTYPE\n" + quote.next + strings.Repeat("y", 8000) + ">\n"
			task := strings.Replace(structuredTask(checkpoints(10, 1000)...), "Implement the first slice.\n", "Implement the first slice.\n"+step, 1)

			got := compact(task, true)

			from, to := strings.Index(got.Content, nextStepHeading), strings.Index(got.Content, "## Required Order")
			if !got.Compacted || from < 0 || to < from || to-from < nextStepLimit/2 {
				t.Fatalf("compacted = %t (%s)", got.Compacted, got.Reason)
			}
			requireClosedBlocks(t, got.Content[from:to], 2, name)
			if kept := strings.TrimRight(got.Content[from:to], "\n"); !strings.HasSuffix(kept, "\n"+quote.next+">") {
				t.Fatalf("no closer inside the quote: %q", kept[len(kept)-40:])
			}
		})
	}
}

// A plan indented under a list item in Next Step keeps the item, so it still
// reads as it did.
func TestCompactTask_KeepsANextStepPlanWithItsList(t *testing.T) {
	list := "- Original list item\n  ## Plan\n\n    Verify the rollback.\n"
	task := strings.Replace(structuredTask(checkpoints(10, 1000)...), "Implement the first slice.\n",
		"Implement the first slice.\n"+paragraph("now", 6000)+"\n## Old checkpoint\n\n"+list, 1)

	got := compact(task, true)

	if !got.Compacted || !strings.Contains(got.Content, list) || strings.Count(got.Content, "now now") > nextStepLimit/4 {
		t.Fatalf("compacted = %t (%s):\n%s", got.Compacted, got.Reason, got.Content)
	}
	at := strings.Index(got.Content, "    Verify the rollback.")
	for _, block := range readTask(got.Content).blocks {
		if block.start <= at && at < block.end {
			t.Fatalf("the plan's instruction became code:\n%s", got.Content)
		}
	}
}

// A section that leaves or joins a list reads differently.
func TestReadsAs_ComparesWhatHoldsSections(t *testing.T) {
	content := "## A\n\n- item\n\n  ## B\n\n    text\n"
	var want outline
	want.copied(readTask(content), 0, len(content), 0)

	if !readsAs(content, want) || readsAs("## A\n\n  item\n\n  ## B\n\n    text\n", want) {
		t.Fatalf("outline = %+v", want)
	}
}

func TestReadTask_AQuoteMarkerClosesNoDeclaration(t *testing.T) {
	for content, closed := range map[string]bool{
		"> <!DOCTYPE\n> text\n":     false,
		"> > <!DOCTYPE\n> > text\n": false,
		"> <!DOCTYPE>\n":            true,
		"> <!DOCTYPE\n> text>\n":    true,
	} {
		if blocks := readTask(content).blocks; len(blocks) != 1 || blocks[0].closed != closed {
			t.Errorf("%q: blocks = %+v, want closed %t", content, blocks, closed)
		}
	}
}

// Reading and compacting cost memory in proportion to the Task's length
// whatever it holds: twice the blocks allocate about twice as much.
func TestCompactTask_AllocatesInProportionToTheTask(t *testing.T) {
	for name, unit := range map[string]string{
		"one-line comments":   "<!-- comment -->\n",
		"declarations":        "<!X y>\n",
		"quoted declarations": "> <!X\n> y>\n\n",
		"one-line raw blocks": "<pre>x</pre>\n",
		"fences":              "```\nx\n```\n",
		"list headings":       "- x\n  ## H\n",
		"list plans":          "- x\n  ## Plan\n\n  ```\n  a\n  ```\n",
		"mixed list headings": "- x\n  ## H\n- y\n  ## Plan\n",
		"marker plans":        "- ## Plan\n\n  ```\n  a\n  ```\n",
		"quoted plans":        "> ## Plan\n\n```\na\n```\n\n",
		"underlined titles":   "a\n---\n\n",
		"protected sections":  "## Plan\n\nx\n",
	} {
		allocated := func(units int) uint64 {
			task := structuredTask("\n"+strings.Repeat(unit, units), checkpoint(1, 3000))
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			compact(task, true)
			runtime.ReadMemStats(&after)
			return after.TotalAlloc - before.TotalAlloc
		}
		if small, large := allocated(2_000), allocated(4_000); large > 3*small {
			t.Errorf("%s: twice the units allocate %d bytes, over three times %d", name, large, small)
		}
	}
}

// A list item holding a plan is kept from its first line on, so the plan still
// reads as it did, and what precedes the item is cut or moved as ever.
func TestCompactTask_KeepsOnlyTheListItemHoldingAPlan(t *testing.T) {
	log := strings.Repeat("old log line\n", 600)
	bullet := "- Review checklist\n  ## Plan\n\n    Verify the rollback.\n"
	ordered := "1. Review checklist\n   ## Plan\n\n    Verify the rollback.\n"
	ninth := "9. Review checklist\n   ## Plan\n\n    Verify the rollback.\n"
	for name, step := range map[string]struct{ before, item string }{
		"bullet":           {log, bullet},
		"ordered":          {log, ordered},
		"bullet siblings":  {strings.Repeat("- old log line\n", 600), bullet},
		"ordered siblings": {strings.Repeat("1. old log line\n", 600), ninth},
		"another section":  {"## Old checkpoint\n\n" + log, bullet},
		"after a blank":    {log + "\n", ordered},
	} {
		for where, task := range map[string]string{
			"next step": strings.Replace(structuredTask(), "Implement the first slice.\n",
				"Implement the first slice.\n"+step.before+step.item, 1),
			"history": structuredTask("\n## Checkpoint 1\n\n"+step.before+step.item, checkpoint(2, 3000)),
		} {
			t.Run(name+" in "+where, func(t *testing.T) {
				got := compact(task, true)

				if !got.Compacted || !strings.Contains(got.Content, step.item) {
					t.Fatalf("compacted = %t (%s):\n%s", got.Compacted, got.Reason, got.Content)
				}
				if where == "next step" && !strings.Contains(got.Content, "Implement the first slice.\n") {
					t.Fatalf("the current instruction was lost:\n%s", got.Content)
				}
				if kept := strings.Count(got.Content, "old log line"); kept >= 600 {
					t.Fatalf("the log was not capped:\n%s", got.Content)
				}
				requirePlanInList(t, got.Content)
				if again := compact(got.Content, true); again.Compacted {
					t.Fatalf("compacted twice:\n%s", again.Content)
				}
			})
		}
	}
}

// requirePlanInList fails unless the plan is a heading inside a list item and
// its instruction is not code.
func requirePlanInList(t *testing.T, content string) {
	t.Helper()
	doc := readTask(content)
	plan := strings.Index(content, "## Plan\n")
	found := false
	for _, h := range doc.headings {
		if h.start <= plan && plan < h.end {
			found = h.startsSection() && !h.topLevel
		}
	}
	at := strings.Index(content, "Verify the rollback.")
	for _, block := range doc.blocks {
		if block.start <= at && at < block.end {
			found = false
		}
	}
	if !found || at < 0 {
		t.Fatalf("the plan does not read as it did:\n%s", content)
	}
}

// A list numbered from nine cannot interrupt a paragraph, so a kept one left
// after kept text gets a blank line.
func TestCompactTask_SeparatesAKeptListItemFromWhatItNowFollows(t *testing.T) {
	item := "9. Review checklist\n   ## Plan\n\n    Verify the rollback.\n"
	task := structuredTask("\n## Status: ready\ntext\n", "## Checkpoint 1\n\n"+paragraph("c", 3000)+"\n"+item, checkpoint(2, 3000))

	got := compact(task, true)

	if !got.Compacted || !strings.Contains(got.Content, "text\n\n"+item) {
		t.Fatalf("compacted = %t (%s):\n%s", got.Compacted, got.Reason, got.Content)
	}
	requirePlanInList(t, got.Content)
}

// A protected heading inside a list item or block quote keeps what holds it,
// however it is written.
func TestCompactTask_KeepsProtectedHeadingsInListsAndQuotes(t *testing.T) {
	log := strings.Repeat("old log line\n", 600)
	for name, plan := range map[string]string{
		"underlined in a list":  "- Plan\n  ---\n\n  Verify rollback.\n",
		"underlined in a quote": "> Plan\n> ---\n>\n> Verify rollback.\n",
		"later in an item":      "- Review\n\n  Plan\n  ---\n\n  Verify rollback.\n",
		"wrapped title":         "- Execution\n  Checklist\n  ---\n\n  Verify rollback.\n",
		"marker heading":        "- ## Plan\n\n  Verify rollback.\n",
		"quoted heading":        "> ## Status: ready\n>\n> Verify rollback.\n",
		"indented under item":   "10. Review\n\n    Plan\n    ---\n\n    Verify rollback.\n",
		"nested containers":     "> - Plan\n>   ---\n>\n>   Verify rollback.\n",
	} {
		for where, task := range map[string]string{
			"next step": strings.Replace(structuredTask(), "Implement the first slice.\n",
				"Implement the first slice.\n"+log+"\n"+plan, 1),
			"history": structuredTask("\n## Old attempt\n\n"+log+"\n"+plan, checkpoint(2, 3000)),
		} {
			t.Run(name+" in "+where, func(t *testing.T) {
				got := compact(task, true)

				if !got.Compacted || !strings.Contains(got.Content, plan) {
					t.Fatalf("compacted = %t (%s):\n%s", got.Compacted, got.Reason, got.Content)
				}
				if strings.Count(got.Content, "old log line") >= 600 {
					t.Fatalf("the log was not capped:\n%s", got.Content)
				}
				if again := compact(got.Content, true); again.Compacted {
					t.Fatalf("compacted twice:\n%s", again.Content)
				}
			})
		}
	}
}

// A kept list item never continues a list it was not part of, and stays with
// the items of its own.
func TestCompactTask_KeepsListsApart(t *testing.T) {
	log := strings.Repeat("   old log line\n", 600)
	item := "1. Review checklist\n   ## Plan\n\n    Verify the rollback.\n"
	for name, task := range map[string]string{
		"after a cut": strings.Replace(structuredTask(), "Implement the first slice.\n",
			"Implement the first slice.\n1. Old attempts\n\n"+log+"\nBreak\n\n"+item, 1),
		"after a cut ending blank": strings.Replace(structuredTask(), "Implement the first slice.\n",
			"Implement the first slice.\n1. Old attempts\n\n"+strings.Repeat("   old log line\n\n", 400)+"Break\n\n"+item, 1),
		"after moved history": structuredTask("\n## Status: ready\n\n1. Earlier list\n",
			"## Checkpoint 1\n\n"+paragraph("c", 3000)+"\nBreak\n\n1. Old\n"+item, checkpoint(2, 3000)),
	} {
		t.Run(name, func(t *testing.T) {
			got := compact(task, true)

			if !got.Compacted || !strings.Contains(got.Content, item) {
				t.Fatalf("compacted = %t (%s):\n%s", got.Compacted, got.Reason, got.Content)
			}
			at := strings.Index(got.Content, item)
			doc := readTask(got.Content)
			if l := doc.listAt(at); l < 0 || doc.lists[l].start != at {
				t.Fatalf("the item joined the list above it:\n%s", got.Content)
			}
			requirePlanInList(t, got.Content)
			if again := compact(got.Content, true); again.Compacted {
				t.Fatalf("compacted twice:\n%s", again.Content)
			}
		})
	}
	siblings := strings.Replace(structuredTask(), "Implement the first slice.\n",
		"Implement the first slice.\n"+strings.Repeat("1. old log line\n", 600)+item, 1)
	if got := compact(siblings, true); !got.Compacted || strings.Contains(got.Content, "***") {
		t.Fatalf("items of one list were parted: %t (%s):\n%s", got.Compacted, got.Reason, got.Content)
	}
}

// A list that joins another reads differently.
func TestReadsAs_ComparesWhereListsStart(t *testing.T) {
	content := "1. a\n\nBreak\n\n1. b\n"
	var want outline
	want.copied(readTask(content), 0, len(content), 0)

	if !readsAs(content, want) || readsAs("1. a\n\n     \n\n1. b\n", want) {
		t.Fatalf("outline = %+v", want)
	}
}

// A protected heading in a list that turns into text reads differently.
func TestReadsAs_ComparesProtectedHeadingsInLists(t *testing.T) {
	content := "- Plan\n  ---\n"
	var want outline
	want.copied(readTask(content), 0, len(content), 0)

	if !readsAs(content, want) || readsAs("- Plan\n  and\n", want) {
		t.Fatalf("outline = %+v", want)
	}
}

// A list before the first history heading stays whole: the pointer never goes
// between its items.
func TestCompactTask_NeverPartsAListBeforeTheFirstHistoryHeading(t *testing.T) {
	list := "- ## Plan\n- ## Status: ready\n- ## Status: done\n"
	task := structuredTask("\n"+list, checkpoint(1, 3000), checkpoint(2, 3000))

	got := compact(task, true)

	if !got.Compacted || !strings.Contains(got.Content, list) {
		t.Fatalf("compacted = %t (%s):\n%s", got.Compacted, got.Reason, got.Content)
	}
}

// Items of one indented list stay one list: no rule goes between them.
func TestCompactTask_CapsAnIndentedListHoldingAPlan(t *testing.T) {
	for name, list := range map[string]struct{ old, item string }{
		"bullet":    {" - old log line\n", " - Review checklist\n   ## Plan\n\n     Verify the rollback.\n"},
		"deeper":    {"   - old log line\n", "   - Review checklist\n     ## Plan\n"},
		"ordered":   {" 1. old log line\n", " 1. Review\n    ## Plan\n\n      Verify the rollback.\n"},
		"separated": {" - old log line\n\n", " - Review checklist\n   ## Plan\n"},
	} {
		t.Run(name, func(t *testing.T) {
			task := strings.Replace(structuredTask(), "Implement the first slice.\n",
				"Implement the first slice.\n"+strings.Repeat(list.old, 600)+list.item, 1)

			got := compact(task, true)

			kept := strings.Count(got.Content, "old log line")
			if !got.Compacted || !strings.Contains(got.Content, list.item) || kept == 0 || kept >= 600 || strings.Contains(got.Content, "***") {
				t.Fatalf("compacted = %t (%s), kept %d:\n%s", got.Compacted, got.Reason, kept, got.Content)
			}
			if again := compact(got.Content, true); again.Compacted {
				t.Fatalf("compacted twice:\n%s", again.Content)
			}
		})
	}
}

// The pointer lists a moved title as text, whatever it looks like.
func TestCompactTask_ListsMovedTitlesAsText(t *testing.T) {
	for _, title := range []string{
		"## Plan examples", "# Execution Checklist", "### Status: x", "- ## Plan", "* x", "+ x", "1. ## Plan",
		"2) x", "***", "___", "- - -", "[a]: b", "```", "~~~", "<!-- x", "> ## Plan", "##", "#", "-", "10.",
	} {
		t.Run(title, func(t *testing.T) {
			task := structuredTask("\n## "+title+"\n\n"+paragraph("old", 9000), checkpoint(2, 2000))

			got := compact(task, true)

			if !got.Compacted || strings.Contains(got.Content, "old old") {
				t.Fatalf("compacted = %t (%s):\n%s", got.Compacted, got.Reason, got.Content)
			}
			pointer := got.Content[strings.Index(got.Content, TaskHistoryHeading):strings.Index(got.Content, taskHistoryEnd)]
			doc := readTask(pointer)
			if len(doc.headings) != 1 || len(doc.protected) != 0 || len(doc.blocks) != 0 {
				t.Fatalf("the title is not text: %+v %+v %+v\n%s", doc.headings, doc.protected, doc.blocks, pointer)
			}
			items := 0
			_ = ast.Walk(parseMarkdown([]byte(pointer), parser.NewContext()), func(node ast.Node, entering bool) (ast.WalkStatus, error) {
				if entering && node.Kind() != ast.KindDocument && node.Kind() != ast.KindList {
					switch node.Kind() {
					case ast.KindListItem:
						items++
					case ast.KindParagraph, ast.KindTextBlock, ast.KindText:
					case ast.KindHeading:
						if node.Parent().Kind() != ast.KindDocument {
							t.Errorf("a listed title is a heading:\n%s", pointer)
						}
					default:
						t.Errorf("a listed title is a %s:\n%s", node.Kind(), pointer)
					}
				}
				return ast.WalkContinue, nil
			})
			if items != len(got.Moved) {
				t.Errorf("%d list items for %d moved titles:\n%s", items, len(got.Moved), pointer)
			}
			grown := got.Content + checkpoint(3, 9000) + checkpoint(4, 9000)
			if again := compact(grown, true); !again.Compacted || strings.Count(again.Content, TaskHistoryHeading+"\n") != 1 {
				t.Fatalf("again: compacted = %t (%s)", again.Compacted, again.Reason)
			}
		})
	}
}

// An underlined title after a link definition is a heading however it is
// indented, and keeps the definition it reads as one after.
func TestCompactTask_ReadsAnUnderlinedTitleAfterALinkDefinition(t *testing.T) {
	for name, title := range map[string]string{
		"four spaces":     "    Newest checkpoint",
		"tab":             "\tNewest checkpoint",
		"three spaces":    "   Newest checkpoint",
		"numbered":        "2. Newest checkpoint",
		"tag":             "<newest>",
		"two defs":        "[other]: /other\n    Newest checkpoint",
		"titled":          "    \"quoted\" checkpoint",
		"wrapped":         "    Newest\n      checkpoint",
		"crlf":            "    Newest checkpoint\r",
		"after paragraph": "    Newest checkpoint",
	} {
		t.Run(name, func(t *testing.T) {
			before := ""
			if name == "after paragraph" {
				before = "text\n\n"
			}
			section := "[link]: /url\n" + title + "\n---\n\nRemember this.\n"
			task := structuredTask("\n## Old Log\n\n"+paragraph("old", 50_000)+"\n"+before+section, "")

			got := compactTo(task, 36_000, true)

			if !got.Compacted || !strings.Contains(got.Content, section) || strings.Contains(got.Content, "old old") {
				t.Fatalf("compacted = %t (%s):\n%.3000s", got.Compacted, got.Reason, got.Content)
			}
			at := strings.Index(got.Content, section)
			if !slices.ContainsFunc(readTask(got.Content).headings, func(h markdownHeading) bool {
				return h.start == at && h.topLevel && h.startsSection()
			}) {
				t.Fatalf("the title does not start its section:\n%s", got.Content[at:])
			}
			if again := compactTo(got.Content, 36_000, true); again.Compacted {
				t.Fatalf("compacted twice:\n%s", again.Content)
			}
		})
	}
}

// Only a complete marker comment alone on its line is a marker: any other line
// closes a comment as CommonMark says.
func TestCompactTask_ClosesACommentAtAMarkerLookalike(t *testing.T) {
	plan := "## Plan\n\n<!-- ordinary comment\n## Draft example\n<!-- sandman:next-step-end abc --> end of comment\nVerify the rollback.\n"
	task := structuredTask(checkpoint(1, 3000), "\n"+plan, checkpoint(2, 3000))

	got := compact(task, true)

	if !got.Compacted || !strings.Contains(got.Content, plan) || slices.Contains(headingsIn(got.Content), "## Draft example") {
		t.Fatalf("compacted = %t (%s):\n%s", got.Compacted, got.Reason, got.Content)
	}
	if again := compact(got.Content, true); again.Compacted {
		t.Fatalf("compacted twice:\n%s", again.Content)
	}
	for line, headings := range map[string]int{
		"<!-- sandman:next-step-end abc -->":                1,
		"  <!-- sandman:note -->  ":                         1,
		"<!-- end of Sandman Task History -->":              1,
		"<!-- sandman:note --> and -->":                     0,
		"<!-- sandman:next-step-end abc --> end of comment": 0,
		" <!-- sandman:note -->":                            0,
	} {
		if got := len(splitTaskSections("<!-- open\n## Draft\n"+line+"\n")) - 1; got != headings {
			t.Errorf("%q: %d headings, want %d", line, got, headings)
		}
	}
}

// Only the parser's blank lines part a title from link definitions, not what a
// definition holds.
func TestCompactTask_KeepsALinkDefinitionOverSeveralLines(t *testing.T) {
	section := "[link]: /url \"first\n \nsecond\"\n    Newest checkpoint\n---\n\nRemember this.\n"
	task := structuredTask("\n## Old Log\n\n"+paragraph("old", 50_000)+"\n"+section, "")

	got := compactTo(task, 36_000, true)

	if !got.Compacted || !strings.Contains(got.Content, section) || strings.Contains(got.Content, "old old") {
		t.Fatalf("compacted = %t (%s):\n%.3000s", got.Compacted, got.Reason, got.Content)
	}
	if again := compactTo(got.Content, 36_000, true); again.Compacted {
		t.Fatalf("compacted twice:\n%s", again.Content)
	}
	for name, apart := range map[string]string{"blank": "\n", "spaces": " \t\n"} {
		sections := splitTaskSections("[link]: /url\n" + apart + "Newest\n---\n")
		if len(sections) != 2 || !strings.HasPrefix(sections[1].text, "Newest\n") {
			t.Errorf("%s: sections = %q", name, sections[len(sections)-1].text)
		}
	}
}

// headingDepth counts the list items and quotes holding the heading named in
// content.
func headingDepth(t *testing.T, content, heading string) int {
	t.Helper()
	depth, found := 0, false
	_ = ast.Walk(parseMarkdown([]byte(content), parser.NewContext()), func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if h, ok := node.(*ast.Heading); ok && entering && h.Lines().Len() > 0 {
			segment := h.Lines().At(0)
			if string(segment.Value([]byte(content))) == heading {
				found = true
				for p := h.Parent(); p != nil; p = p.Parent() {
					if p.Kind() == ast.KindListItem || p.Kind() == ast.KindBlockquote {
						depth++
					}
				}
			}
		}
		return ast.WalkContinue, nil
	})
	if !found {
		t.Fatalf("no heading %q:\n%s", heading, content)
	}
	return depth
}

// A kept item wider markers kept a sibling never ends up nested under an item
// left above it: the cut backs up to where it stays one.
func TestCompactTask_KeepsAnItemsDepthAcrossMixedMarkers(t *testing.T) {
	row := "- old log row\n"
	for name, step := range map[string]struct {
		before, item string
		keptRows     int
	}{
		"marker heading":    {strings.Repeat(row, 600) + "-  bridge\n", "  - ## Plan\n    Verify the rollback.\n", 0},
		"heading inside":    {strings.Repeat(row, 600) + "-  bridge\n", "  - Review\n    ## Plan\n\n    Verify the rollback.\n", 0},
		"compatible before": {strings.Repeat(row, 200) + "-  bridge\n" + strings.Repeat(row, 400) + "-  bridge\n", "  - ## Plan\n    Verify the rollback.\n", 200},
		"quote":             {strings.Repeat(row, 600) + "-  bridge\n", "  > ## Plan\n  > Verify the rollback.\n", 0},
	} {
		t.Run(name, func(t *testing.T) {
			opening := "Implement the first slice.\n"
			if step.keptRows == 0 {
				opening = openingText
			}
			task := strings.Replace(structuredTask(), "Implement the first slice.\n",
				opening+"\n"+step.before+step.item, 1)
			depth := headingDepth(t, task, "Plan")

			got := compact(task, true)

			kept := strings.Count(got.Content, "old log row")
			if !got.Compacted || !strings.Contains(got.Content, step.item) || kept >= 600 || kept < step.keptRows {
				t.Fatalf("compacted = %t (%s), kept %d:\n%s", got.Compacted, got.Reason, kept, got.Content)
			}
			if now := headingDepth(t, got.Content, "Plan"); now != depth {
				t.Fatalf("depth %d became %d:\n%s", depth, now, got.Content)
			}
			if again := compact(got.Content, true); again.Compacted {
				t.Fatalf("compacted twice:\n%s", again.Content)
			}
		})
	}
}

// A heading that moves under another item reads differently.
func TestReadsAs_ComparesHeadingDepth(t *testing.T) {
	content := "-  a\n  - ## Plan\n"
	var want outline
	want.copied(readTask(content), 0, len(content), 0)

	if !readsAs(content, want) || readsAs("- a\n\n  - ## Plan\n", want) {
		t.Fatalf("outline = %+v", want)
	}
}

// A raw block is closed with the tag that opens it, not one its attributes
// name.
func TestCompactTask_ClosesARawBlockWithItsOwnTag(t *testing.T) {
	for opener, closer := range map[string]string{
		`<textarea data-example="<script>">`: "</textarea>",
		`<pre class="<style>">`:              "</pre>",
		`<SCRIPT type="<pre>">`:              "</script>",
		`<style>`:                            "</style>",
		`> <textarea title="<pre>">`:         "> </textarea>",
	} {
		quote, _, quoted := strings.Cut(opener, " <")
		line := strings.Repeat("log ", 2300)
		block := opener + "\n" + line + "\n" + closer + "\n"
		if quoted && quote == ">" {
			block = opener + "\n> " + line + "\n" + closer + "\n"
		}
		if blocks := readTask(block).blocks; len(blocks) != 1 || blocks[0].closer != closer {
			t.Errorf("%s: blocks = %+v", opener, blocks)
		}
		task := strings.Replace(structuredTask(checkpoints(10, 1000)...), "Implement the first slice.\n", "Implement the first slice.\n\n"+block, 1)
		got := compact(task, true)
		from, to := strings.Index(got.Content, nextStepHeading), strings.Index(got.Content, "## Required Order")
		if !got.Compacted || from < 0 || to < from || !strings.HasSuffix(strings.TrimRight(got.Content[from:to], "\n"), "\n"+closer) {
			t.Errorf("%s: compacted = %t (%s): %q", opener, got.Compacted, got.Reason, got.Content[max(from, 0):max(to, 0)])
		}
	}
}

// The list item that bounds the cut is the first one after what is dropped, not
// the first kept one.
func TestCompactTask_CapsAListAfterAnEarlierKeptList(t *testing.T) {
	early, later := "- ## Plan early\n", "  - ## Plan later\n    Verify the rollback.\n"
	task := strings.Replace(structuredTask(), "Implement the first slice.\n",
		openingText+"\n"+early+"\n## Old log\n\n"+strings.Repeat("- old log row\n", 4000)+"-  bridge\n"+later, 1)

	got := compactTo(task, 36_000, true)

	if !got.Compacted || !strings.Contains(got.Content, early) || !strings.Contains(got.Content, later) || strings.Count(got.Content, "old log row") > 400 {
		t.Fatalf("compacted = %t (%s):\n%.6000s", got.Compacted, got.Reason, got.Content)
	}
	if headingDepth(t, got.Content, "Plan later") != headingDepth(t, task, "Plan later") {
		t.Fatalf("the later plan moved:\n%s", got.Content)
	}
	if again := compactTo(got.Content, 36_000, true); again.Compacted {
		t.Fatalf("compacted twice:\n%s", again.Content)
	}
}

// Every H2 named Next Step counts against the one an unmarked Task may have,
// and only one written as ## can be trimmed.
func TestBuiltInTaskBounds_CountsEveryNextStep(t *testing.T) {
	rendered := strings.Replace(DefaultPrompt(), "{{ISSUE_BODY}}", testIssue, 1)
	for name, tc := range map[string]struct {
		template, task string
	}{
		"underlined duplicate": {DefaultPrompt(), strings.Replace(rendered, nextStepHeading+"\n", "Next Step\n---------\n\nOld.\n\n## Old checkpoint\n\nx\n\n"+nextStepHeading+"\n", 1)},
		"listed duplicate":     {DefaultPrompt(), strings.Replace(rendered, nextStepHeading+"\n", "- Next Step\n  ---\n\n"+nextStepHeading+"\n", 1)},
		"quoted duplicate":     {DefaultPrompt(), strings.Replace(rendered, nextStepHeading+"\n", "> ## Next Step\n\n"+nextStepHeading+"\n", 1)},
		"underlined template":  {strings.Replace(DefaultPrompt(), nextStepHeading+"\n", "Next Step\n---------\n\n{{BRANCH}}\n", 1), rendered},
	} {
		t.Run(name, func(t *testing.T) {
			bounds, ok := BuiltInTaskBounds(RenderConfig{PromptFlag: tc.template}, tc.task, testIssue)

			if !ok || bounds.NextStepStart != bounds.NextStepEnd {
				t.Fatalf("ok = %t, bounds = %+v, step = %.80q", ok, bounds, tc.task[bounds.NextStepStart:])
			}
		})
	}
}

// An underlined title is never a section Sandman writes, so a template keeps it.
func TestMarkTemplate_KeepsAnUnderlinedRuntimeLookalike(t *testing.T) {
	lookalike := "Review Evidence\n---------------\n\nCustom instructions.\n"
	template := "## Next Step\n\nStart.\n\n" + lookalike
	marked := markTemplate(template, testNonce)
	end := strings.Index(marked, structureMarker(taskEndMarker, testNonce))
	if at := strings.Index(marked, "Custom instructions."); at < 0 || end < at {
		t.Fatalf("the template's own section is outside the structure:\n%s", marked)
	}
	if !strings.Contains(markTemplate("## Next Step\n\nStart.\n\n## Review Evidence\n\nold\n", testNonce), structureMarker(nextStepLastMarker, testNonce)) {
		t.Fatal("a section Sandman writes is part of the step")
	}

	custom := DefaultPrompt() + "\n" + lookalike
	task := strings.Replace(custom, "{{ISSUE_BODY}}", testIssue, 1)
	if bounds, ok := BuiltInTaskBounds(RenderConfig{PromptFlag: custom}, task, testIssue); ok {
		t.Fatalf("located %+v", bounds)
	}
}

// An H1 or underlined heading inside a list or quote leaves the bounds of a
// step unestablished too.
func TestNextStepWithANestedHeading_IsNotTrimmed(t *testing.T) {
	rendered := strings.Replace(DefaultPrompt(), "{{ISSUE_BODY}}", testIssue, 1)
	for name, nested := range map[string]string{
		"listed underlined": "- Custom instructions\n  ---\n",
		"quoted underlined": "> Custom instructions\n> ---\n",
		"quoted H1":         "> # Custom instructions\n",
		"listed H1":         "- # Custom instructions\n",
		"nested":            "> - Custom instructions\n>   ===\n",
	} {
		t.Run(name, func(t *testing.T) {
			template := "## Next Step\n\n" + nested + "\nDo not restart the production service.\n\n## Footer\n\nF.\n"
			if marked := markTemplate(template, testNonce); strings.Contains(marked, nextStepStartMarker) {
				t.Errorf("the step was marked:\n%s", marked)
			}
			custom := strings.Replace(DefaultPrompt(), nextStepHeading+"\n\n", nextStepHeading+"\n\n"+nested+"\n", 1)
			for what, tc := range map[string][2]string{"template": {custom, rendered}, "task": {DefaultPrompt(), strings.Replace(rendered, nextStepHeading+"\n\n", nextStepHeading+"\n\n"+nested+"\n", 1)}} {
				bounds, ok := BuiltInTaskBounds(RenderConfig{PromptFlag: tc[0]}, tc[1], testIssue)
				if !ok || bounds.NextStepStart != bounds.NextStepEnd {
					t.Errorf("%s: ok = %t, bounds = %+v", what, ok, bounds)
				}
			}
		})
	}
}

// A protected title swallowed by a code or HTML block inside a quote keeps its
// section as one outside a quote does.
func TestCompactTask_KeepsAPlanSwallowedInAQuote(t *testing.T) {
	for name, block := range map[string]string{
		"fence":          "> ```\n> ## Plan: rollback\n> Verify the rollback.\n> ```\n",
		"comment":        "> <!--\n> ## Plan: rollback\n> Verify the rollback.\n> -->\n",
		"nested quote":   "> > ```\n> > ## Plan: rollback\n> > Verify the rollback.\n> > ```\n",
		"quote in list":  "- > ```\n  > ## Plan: rollback\n  > Verify the rollback.\n  > ```\n",
		"indented code":  ">     ## Plan: rollback\n>     Verify the rollback.\n",
		"underlined":     "> ```\n> Plan\n> ---\n> Verify the rollback.\n> ```\n",
		"marker line":    "- ```\n  ## Plan: rollback\n  Verify the rollback.\n  ```\n",
		"listed on mark": "-     ## Plan: rollback\n      Verify the rollback.\n",
	} {
		t.Run(name, func(t *testing.T) {
			section := "\n## Old attempt\n\n" + block
			history := structuredTask(checkpoint(1, 3000), section, checkpoint(2, 3000), checkpoint(3, 3000))
			got := compact(history, true)
			if !got.Compacted || !strings.Contains(got.Content, block) || strings.Contains(got.Content, "c1 c1") {
				t.Fatalf("history: compacted = %t (%s):\n%.3000s", got.Compacted, got.Reason, got.Content)
			}

			step := strings.Replace(structuredTask(checkpoints(10, 1000)...), "Implement the first slice.\n",
				"Implement the first slice.\n\n"+strings.Repeat("log line\n", 450)+"\n"+block, 1)
			got = compact(step, true)
			if !strings.Contains(got.Content, block) {
				t.Fatalf("next step: compacted = %t (%s)", got.Compacted, got.Reason)
			}
		})
	}
	// A tagged example of a real section is still only an example.
	example := "\n## Notes\n\n> ```markdown\n> ## Plan\n> - one\n> ```\n\n" + paragraph("note", 3000)
	task := structuredTask("\n## Plan\n\nReal plan.\n", example, checkpoint(1, 3000), checkpoint(2, 3000))
	if got := compact(task, true); !got.Compacted || strings.Contains(got.Content, "note note") {
		t.Fatalf("example: compacted = %t (%s)", got.Compacted, got.Reason)
	}
}

// A step before an underlined heading is not marked, wherever its section
// starts: no marker goes into the link definitions the heading follows.
func TestMarkTemplate_NeverSplitsTheDefinitionsBeforeAHeading(t *testing.T) {
	for name, next := range map[string]string{
		"over two lines": "[link]: /url \"first\nsecond\"\nCustom instructions\n---\n",
		"one line":       "[link]: /url\nCustom instructions\n---\n",
		"indented title": "[link]: /url\n    Custom instructions\n---\n",
		"plain":          "Custom instructions\n---\n",
	} {
		t.Run(name, func(t *testing.T) {
			template := "## Next Step\n\nStart.\n\n" + next + "\nF.\n"

			marked := markTemplate(template, testNonce)

			if !strings.Contains(marked, next) || strings.Contains(marked, nextStepStartMarker) || strings.Contains(marked, nextStepEndMarker) {
				t.Fatalf("marked:\n%s", marked)
			}
		})
	}
}

// Every opener the parser takes for a raw HTML block gets its closing line.
func TestCompactTask_ClosesEveryRawBlockOpener(t *testing.T) {
	for opener, closer := range map[string]string{
		"<pre>": "</pre>", "<pre/>": "</pre>", "<pre />": "</pre>", "<PRE\f>": "</pre>", "<pre": "</pre>",
		"<script/>": "</script>", "<style/>": "</style>", "<textarea/>": "</textarea>",
	} {
		block := opener + "\nNOW: verify the restore operation.\n" + strings.Repeat("log line\n", 700) + closer + "\n"
		task := strings.Replace(structuredTask(checkpoints(10, 1000)...), "Implement the first slice.\n", "Implement the first slice.\n\n"+block, 1)

		got := compact(task, true)

		from, to := strings.Index(got.Content, nextStepHeading), strings.Index(got.Content, "## Required Order")
		kept := got.Content[max(from, 0):max(to, 0)]
		if !got.Compacted || !strings.Contains(kept, "NOW: verify the restore operation.") || !strings.HasSuffix(strings.TrimRight(kept, "\n"), "\n"+closer) {
			t.Errorf("%q: compacted = %t (%s): %.300q", opener, got.Compacted, got.Reason, kept)
		}
	}
}

// A cut never turns text into a heading, nor parts a heading from its
// underline.
func TestCompactTask_KeepsHeadingsAsTheyReadInNextStep(t *testing.T) {
	check := func(t *testing.T, step string) {
		t.Helper()
		task := strings.Replace(structuredTask(checkpoints(10, 1000)...), "Implement the first slice.\n", step, 1)

		got := compact(task, true)

		from, to := strings.Index(got.Content, nextStepHeading), strings.Index(got.Content, "## Required Order")
		if !got.Compacted || to-from > nextStepLimit || !strings.Contains(got.Content, "Implement the first slice.\n") {
			t.Fatalf("compacted = %t (%s): %d bytes", got.Compacted, got.Reason, to-from)
		}
		kept := got.Content[from:to]
		for _, title := range []string{"Implement the first slice.", "Findings"} {
			if strings.Contains(kept, title) && headingLevel(kept, title) != headingLevel(task, title) {
				t.Fatalf("%q reads as another heading level:\n%.300s ... %q", title, kept, kept[max(len(kept)-80, 0):])
			}
		}
		if again := compact(got.Content, true); again.Compacted {
			t.Fatalf("compacted twice:\n%s", again.Content)
		}
	}
	check(t, openingText+strings.Repeat("=", 5000)+"x\n")
	for pad := 3900; pad < 4080; pad += 3 {
		check(t, "Implement the first slice.\n\n"+strings.Repeat("x", pad)+"\n\nFindings\n========\n\n"+paragraph("after", 3000))
		check(t, "Implement the first slice.\n\n"+strings.Repeat("x", pad)+"\n\n> Findings\n> ========\n\n"+paragraph("after", 3000))
	}
}

// headingLevel returns the level of the heading titled title, or 0.
func headingLevel(content, title string) int {
	level := 0
	_ = ast.Walk(parseMarkdown([]byte(content), parser.NewContext()), func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if h, ok := node.(*ast.Heading); ok && entering && h.Lines().Len() > 0 {
			segment := h.Lines().At(0)
			if strings.TrimSpace(string(segment.Value([]byte(content)))) == title {
				level = h.Level
			}
		}
		return ast.WalkContinue, nil
	})
	return level
}

// A Next Step whose own heading does not fit the limit is left whole, and
// history moves as ever.
func TestCompactTask_KeepsANextStepWhoseHeadingDoesNotFit(t *testing.T) {
	heading := nextStepHeading + " " + strings.Repeat("#", 4200) + "\n"
	task := strings.Replace(structuredTask(checkpoints(10, 1000)...), nextStepHeading+"\n", heading, 1)

	got := compact(task, true)

	if !got.Compacted || !strings.Contains(got.Content, heading) || !strings.Contains(got.Content, "Implement the first slice.\n") || strings.Contains(got.Content, "c1 c1") {
		t.Fatalf("compacted = %t (%s):\n%.600s", got.Compacted, got.Reason, got.Content)
	}
	if slices.ContainsFunc(got.Moved, func(moved string) bool { return strings.HasPrefix(moved, nextStepHeading) }) {
		t.Fatalf("moved %q", got.Moved)
	}
}

// A heading too long to move is cut inside and closed with its underline, so
// the step keeps its beginning and reads as it did.
func TestCompactTask_CutsInsideALongUnderlinedHeading(t *testing.T) {
	log := strings.Repeat("old log line\n", 700)
	quoted := strings.Repeat("> old log line\n", 700)
	for name, step := range map[string]string{
		"title":          "Implement the first slice.\n" + log + "====\n",
		"long underline": "Implement the first slice.\n" + log + strings.Repeat("=", 5000) + "\n",
		"quoted":         "> Implement the first slice.\n" + quoted + "> ====\n",
		"listed":         "- Implement the first slice.\n" + strings.Repeat("  old log line\n", 700) + "  ===\n",
		"one line":       "Implement the first slice.\n" + strings.Repeat("word ", 1500) + "\n===\n",
		// A level-2 one outside any block starts a section of its own.
		"dashes":            "Implement the first slice.\n" + log + "---\n",
		"dashes one line":   "Implement the first slice.\n" + strings.Repeat("word ", 1500) + "\n---\n",
		"dashes quoted":     "> Implement the first slice.\n" + quoted + "> ---\n",
		"dashes listed":     "- Implement the first slice.\n" + strings.Repeat("  old log line\n", 700) + "  ---\n",
		"after definitions": "\n[a]: /u\nImplement the first slice.\n" + log + "---\n",
	} {
		t.Run(name, func(t *testing.T) {
			task := strings.Replace(structuredTask(checkpoints(10, 1000)...), "Implement the first slice.\n", step, 1)

			got := compact(task, true)

			from, to := strings.Index(got.Content, nextStepHeading), strings.Index(got.Content, "## Required Order")
			kept := got.Content[from:to]
			if !got.Compacted || to-from > nextStepLimit || to-from < nextStepLimit/2 || !strings.Contains(kept, "Implement the first slice.") {
				t.Fatalf("compacted = %t (%s): %d bytes", got.Compacted, got.Reason, to-from)
			}
			if headingLevel(kept, "Implement the first slice.") != headingLevel(task, "Implement the first slice.") {
				t.Fatalf("no longer a heading: %q", kept[max(len(kept)-60, 0):])
			}
			if again := compact(got.Content, true); again.Compacted {
				t.Fatalf("compacted twice:\n%s", again.Content)
			}
		})
	}
}

// A line cut short that would start a block of its own leaves the heading cut
// between lines and closed with its underline.
func TestCompactTask_CutsAHeadingBetweenLinesWhenACutLineWouldBeABlock(t *testing.T) {
	step := "Implement the first slice.\n" + strings.Repeat("x", 3998) + "\n</pre>\n  Title\n  ---\n  ## Status: z\n"
	task := strings.Replace(structuredTask(checkpoints(10, 1000)...), "Implement the first slice.\n", step, 1)

	got := compact(task, true)

	from, to := strings.Index(got.Content, nextStepHeading), strings.Index(got.Content, "## Required Order")
	kept := got.Content[from:to]
	// The protected status line does not count against the limit.
	if status := "\n***\n\n  ## Status: z\n"; !got.Compacted || to-from > nextStepLimit+len(status) || headingLevel(kept, "Implement the first slice.") != 2 || !strings.Contains(kept, "  ## Status: z\n") {
		t.Fatalf("compacted = %t (%s): %d %q", got.Compacted, got.Reason, to-from, kept)
	}
}

// A cut stopping short at a long underlined title leaves the step whole, and a
// heading keeps its level.
func TestCompactTask_NeverDropsTheOpeningOfNextStep(t *testing.T) {
	long := strings.Repeat("=", 6000) + "x"
	for name, body := range map[string]string{
		"link definition on a cut line": "[NOW: verify rollback]: /run/" + strings.Repeat("x", 6000) + " extra words\n---\n",
		"heading too long to cut":       "### NOW: verify rollback " + strings.Repeat("#", 5000) + "\n\nmore\n",
		"quoted heading":                "> NOW: verify rollback\n> " + long + "\n> more log text\n> ---\n",
		"listed heading":                "- NOW: verify rollback\n  " + long + "\n  more log text\n  ---\n",
		"with a status after":           "[NOW: verify rollback]: /run/" + strings.Repeat("x", 6000) + " extra words\n---\n## Status: z\n",
		"after a comment":               "<!-- Active step below -->\n\n[NOW: verify rollback]: /run/" + strings.Repeat("x", 6000) + " extra words\n---\n",
		"after a long comment":          "<!--\nnote\n-->\n[NOW: verify rollback]: /run/" + strings.Repeat("x", 6000) + " extra words\n---\n",
		"after a link definition":       "[ref]: /u\n\n[NOW: verify rollback]: /run/" + strings.Repeat("x", 6000) + " extra words\n---\n",
		"after a heading":               "### Current position\n\n[NOW: verify rollback]: /run/" + strings.Repeat("x", 6000) + " extra words\n---\n",
		"after a rule":                  "***\n\n[NOW: verify rollback]: /run/" + strings.Repeat("x", 6000) + " extra words\n---\n",
		"after a paragraph":             "Context:\n\n[NOW: verify rollback]: /run/" + strings.Repeat("x", 6000) + " extra words\n---\n",
		"after an empty code block":     "```\n```\n\n[NOW: verify rollback]: /run/" + strings.Repeat("x", 6000) + " extra words\n---\n",
	} {
		t.Run(name, func(t *testing.T) {
			task := strings.Replace(structuredTask(checkpoints(10, 1000)...), "Implement the first slice.\n", body, 1)

			got := compact(task, true)

			from, to := strings.Index(got.Content, nextStepHeading), strings.Index(got.Content, "## Required Order")
			if !got.Compacted || strings.Contains(got.Content, "c1 c1") || !strings.Contains(got.Content[from:to], "NOW: verify rollback") {
				t.Fatalf("compacted = %t (%s): %q", got.Compacted, got.Reason, got.Content[from:min(to, from+300)])
			}
			kept := got.Content[from:to]
			if level := headingLevel(task, "NOW: verify rollback"); level != 0 && headingLevel(kept, "NOW: verify rollback") != level {
				t.Fatalf("the heading changed level: %.300q", kept)
			}
			if again := compact(got.Content, true); again.Compacted {
				t.Fatalf("compacted twice:\n%.600s", again.Content)
			}
		})
	}
}

// A heading that changes level reads differently.
func TestReadsAs_ComparesHeadingLevels(t *testing.T) {
	content := "> a\n> ---\n"
	var want outline
	want.copied(readTask(content), 0, len(content), 0)

	if !readsAs(content, want) || readsAs("> a\n> ===\n", want) {
		t.Fatalf("outline = %+v", want)
	}
}

// A Sandman marker line ends a block it does not own unless that block is a
// comment, as CommonMark says.
func TestCompactTask_EndsADeclarationAtAMarkerLine(t *testing.T) {
	plan := "## Plan\n\n<!DOCTYPE\n## Draft example\n<!-- sandman:note abc -->\n\nVerify the rollback.\n"
	task := structuredTask(checkpoint(1, 3000), "\n"+plan, checkpoint(2, 3000))

	got := compact(task, true)

	if !got.Compacted || !strings.Contains(got.Content, plan) || slices.Contains(headingsIn(got.Content), "## Draft example") {
		t.Fatalf("compacted = %t (%s):\n%s", got.Compacted, got.Reason, got.Content)
	}
	if again := compact(got.Content, true); again.Compacted {
		t.Fatalf("compacted twice:\n%s", again.Content)
	}
}

// A cut that would use less than half the limit leaves the step whole, whatever
// stops it there, and the history still moves.
func TestCompactTask_NeverCutsNextStepShort(t *testing.T) {
	const opening = "NOW: verify the rollback."
	rows := strings.Repeat("- old log row\n", 600) + "-  bridge\n  - ## Plan\n    Verify the rollback.\n"
	compacted := func(t *testing.T, body string) (step string) {
		t.Helper()
		task := strings.Replace(structuredTask(checkpoints(10, 1000)...), "Implement the first slice.\n", body, 1)

		got := compact(task, true)

		from, to := strings.Index(got.Content, nextStepHeading), strings.Index(got.Content, "## Required Order")
		if !got.Compacted || !strings.Contains(got.Content[from:to], opening) || strings.Contains(got.Content, "c1 c1") {
			t.Fatalf("compacted = %t (%s): %d bytes", got.Compacted, got.Reason, to-from)
		}
		if again := compact(got.Content, true); again.Compacted {
			t.Fatalf("compacted twice:\n%.600s", again.Content)
		}
		return got.Content[from:to]
	}
	for name, body := range map[string]string{
		"a list backed up":               "- " + opening + "\n" + rows,
		"a list backed up after a label": "Context:\n\n- " + opening + "\n" + rows,
		"a heading too long to cut":      "Context:\n## " + opening + " " + strings.Repeat("#", 5000) + " x\n",
		// What holds no text does not count towards the half.
		"blank lines before the list":      strings.Repeat("\n", 2500) + "- " + opening + "\n" + rows,
		"a long comment before the list":   "<!--\n" + strings.Repeat("metadata line\n", 200) + "-->\n\n- " + opening + "\n" + rows,
		"link definitions before the list": strings.Repeat(strings.Repeat("[ref]: /somewhere/else\n", 50)+"\n", 3) + "- " + opening + "\n" + rows,
		"rules before the list":            strings.Repeat("***\n\n", 600) + "- " + opening + "\n" + rows,
		"quoted comments before the list":  strings.Repeat("> <!-- metadata -->\n", 150) + "\n- " + opening + "\n" + rows,
		"blank quote lines before a list":  strings.Repeat(">\n", 1250) + "\n- " + opening + "\n" + rows,
		"empty items before the opening":   strings.Repeat("-\n", 1250) + "- " + opening + "\n" + rows,
		"empty quoted items":               strings.Repeat("> -\n", 650) + "\n- " + opening + "\n" + rows,
		"empty code blocks before a list":  strings.Repeat("```\n```\n", 320) + "\n- " + opening + "\n" + rows,
		"quote lines before a long title":  strings.Repeat(">\n", 1250) + "\n[" + opening + "]: /run/" + strings.Repeat("x", 6000) + " extra words\n---\n",
		"a blank code block before a list": "```\n" + strings.Repeat("\n", 2500) + "```\n\n- " + opening + "\n" + rows,
		"a comment with text after it":     "<!--\n" + strings.Repeat("metadata line\n", 200) + "--> a\n\n[" + opening + "]: /run/" + strings.Repeat("x", 6000) + " extra words\n---\n",
		"a comment longer than the limit":  "<!--\n" + strings.Repeat("metadata line\n", 400) + "-->\n\n" + opening + "\n",
		"the same in a quote":              "> <!--\n" + strings.Repeat("> metadata line\n", 400) + "> -->\n\n" + opening + "\n",
		// A backtick at its end keeps the line from opening a fence.
		"a line opening a fence when cut": "``` " + strings.Repeat("metadata ", 550) + " `\n\n" + opening + "\n",
		"two comments on a line":          "<!-- a --> <!-- " + strings.Repeat("metadata ", 300) + "-->\n\n- " + opening + "\n" + rows,
	} {
		t.Run(name, func(t *testing.T) {
			if step := compacted(t, body); !strings.Contains(step, body) {
				t.Fatalf("the step was cut: %d bytes", len(step))
			}
		})
	}
	// What a quote, list or code block holds counts.
	for name, row := range map[string]string{
		"a long log is still cut":    "old log line\n\n",
		"a quoted log is still cut":  "> old log line\n",
		"a listed log is still cut":  "- old log line\n",
		"a fenced log is still cut":  "```\nold log line\n```\n",
		"text after comments counts": "<!-- n --> old log line\n",
	} {
		t.Run(name, func(t *testing.T) {
			body := "- " + opening + "\n\n" + strings.Repeat(row, 600)
			if step := compacted(t, body); len(step) > nextStepLimit || len(step) < nextStepLimit/2 {
				t.Fatalf("kept %d bytes", len(step))
			}
		})
	}
	t.Run("text before a line opening a fence is still cut", func(t *testing.T) {
		body := "- " + opening + "\n\n" + openingText + "\n``` " + strings.Repeat("metadata ", 550) + " `\n"
		if step := compacted(t, body); len(step) > nextStepLimit || len(step) < nextStepLimit/2 || strings.Contains(step, "\n```") {
			t.Fatalf("kept %d bytes: %q", len(step), step[len(step)-80:])
		}
	})
	// A comment ends at its first closer, and a later one is text.
	t.Run("text between two closers counts", func(t *testing.T) {
		body := "<!-- metadata --> " + opening + " " + strings.Repeat("log ", 650) + "-->\n\n" + strings.Repeat("another line\n", 2000)
		if step := compacted(t, body); len(step) > nextStepLimit {
			t.Fatalf("kept %d bytes", len(step))
		}
	})
	// A line that is prose in full and opens an HTML block when cut after its
	// tag.
	for name, label := range map[string]string{"a line opening a tag when cut": "", "the same after a label": "Context:\n\n"} {
		t.Run(name, func(t *testing.T) {
			whole := 0
			for padding := 3900; padding < 4100; padding++ {
				body := label + `<note action="` + opening + " " + strings.Repeat("x", padding) + `"> trailing prose` + "\n"
				if strings.Contains(compacted(t, body), body) {
					whole++
				}
			}
			if whole == 0 {
				t.Fatal("no cut opened a tag")
			}
		})
	}
}

// A section above an underlined plan is kept whole, however the headings its
// quotes and lists hold split it.
func TestCompactTask_KeepsTheWholeSectionAboveAnUnderlinedPlan(t *testing.T) {
	for name, held := range map[string]string{
		"a quoted status":       "> ## Status: ready\n> body\n",
		"a listed status":       "- ## Status: ready\n  body\n",
		"two statuses":          "> ## Status: ready\n> body\n\ntext\n\n- ## Status: later\n  body\n",
		"an ordinary quote":     "> ## ordinary note\n> body\n",
		"a plan in a list item": "- ## Plan\n  body\n",
	} {
		t.Run(name, func(t *testing.T) {
			section := "## Previous checkpoint\n\nKeep this checkpoint with the plan.\n\n" + held + "\nPlan\n---\n\nCheck the new rollout.\n"
			// It is the oldest history, so it would move first.
			task := structuredTask("\n"+section) + "\n" + strings.Join(checkpoints(10, 1000), "")

			got := compact(task, true)

			if !got.Compacted || !strings.Contains(got.Content, section) || strings.Contains(got.Content, "c1 c1") {
				t.Fatalf("compacted = %t (%s):\n%s", got.Compacted, got.Reason, got.Content)
			}
			if again := compact(got.Content, true); again.Compacted {
				t.Fatalf("compacted twice:\n%s", again.Content)
			}
		})
	}
}

// A cut between blocks holding too little text is made inside one instead.
func TestCompactTask_CutsInsideWhenTheOutsideCutHoldsTooLittleText(t *testing.T) {
	body := "NOW: verify the rollback.\n" + strings.Repeat("> log\n", 375) + "\nLogs: " + strings.Repeat("recent output ", 600) + "\n"
	task := strings.Replace(structuredTask(checkpoints(10, 1000)...), "Implement the first slice.\n", body, 1)

	got := compact(task, true)

	from, to := strings.Index(got.Content, nextStepHeading), strings.Index(got.Content, "## Required Order")
	step := got.Content[from:to]
	if !got.Compacted || !strings.Contains(step, "NOW: verify the rollback.") || len(step) > nextStepLimit || !strings.Contains(step, "Logs: recent output") {
		t.Fatalf("compacted = %t (%s): %d bytes", got.Compacted, got.Reason, len(step))
	}
	if again := compact(got.Content, true); again.Compacted {
		t.Fatalf("compacted twice:\n%.600s", again.Content)
	}
}

// A cut backed up for a kept list item is measured where it was backed up to,
// so a longer one inside a line is still tried.
func TestCompactTask_CutsInsideAfterBackingUpForAKeptItem(t *testing.T) {
	const opening, plan = "- NOW: verify rollback.\n", "  - ## Plan\n    Keep the rollout plan.\n"
	body := opening + strings.Repeat("- old log row\n", 200) + "-  bridge " + strings.Repeat("trace ", 1000) + "\n" + plan
	task := strings.Replace(structuredTask(checkpoints(10, 1000)...), "Implement the first slice.\n", body, 1)
	depth := headingDepth(t, task, "Plan")

	got := compact(task, true)

	from, to := strings.Index(got.Content, nextStepHeading), strings.Index(got.Content, "## Required Order")
	step := got.Content[from:to]
	if !got.Compacted || !strings.Contains(step, opening) || !strings.Contains(step, plan) || len(step) > nextStepLimit+len(plan)+len("\n\n***\n\n") || !strings.Contains(step, "-  bridge trace") || strings.Contains(got.Content, "c1 c1") {
		t.Fatalf("compacted = %t (%s): %d bytes", got.Compacted, got.Reason, len(step))
	}
	if now := headingDepth(t, got.Content, "Plan"); now != depth {
		t.Fatalf("depth %d became %d", depth, now)
	}
	if again := compact(got.Content, true); again.Compacted {
		t.Fatalf("compacted twice:\n%.600s", again.Content)
	}
}
