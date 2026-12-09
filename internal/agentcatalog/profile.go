package agentcatalog

import (
	"regexp"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/registry"
)

// prohibitions are the constructs a registry's capability profile
// (registry.CapabilityProfile) prohibits, as a catalog leaves them out. The
// renderers skip each one's entry, and scrub then drops what is left of the
// page that still names one as code, so a reader is never taught a
// construct the loader would refuse.
type prohibitions struct {
	names map[string]bool
	// mention matches a prohibited construct named as code: a decorator
	// written @name, and a type wrapper, behavior or bundle written as a
	// code span of its name, as a quoted name, as a generic (Name<) or
	// as the head of a qualified name in a code span.
	mention *regexp.Regexp
}

// prohibitionsOf returns what reg's capability profile prohibits, nil when
// reg has no profile or the profile prohibits nothing: the catalogs are
// then written as they are without one. A name is prohibited when the
// profile allows it in no category that registers it, so a bundle the
// profile allows keeps a behavior of the same name on the page.
func prohibitionsOf(reg *registry.Registry) *prohibitions {
	if _, ok := reg.CapabilityProfile(); !ok {
		return nil
	}
	allowed, refused := map[string]bool{}, map[string]bool{}
	note := func(name string, ok bool) {
		if ok {
			allowed[name] = true
		} else {
			refused[name] = true
		}
	}
	decoratorAllowed, decoratorRefused := map[string]bool{}, map[string]bool{}
	for _, spec := range reg.Decorators() {
		if reg.AllowsDecorator(spec) {
			decoratorAllowed[spec.Name] = true
		} else {
			decoratorRefused[spec.Name] = true
		}
	}
	for _, name := range reg.TypeWrapperNames() {
		note(name, reg.AllowsTypeWrapper(name))
	}
	for _, name := range reg.BehaviorNames() {
		note(name, reg.AllowsBehavior(name))
	}
	for _, name := range reg.BundleNames() {
		note(name, reg.AllowsBundle(name))
	}
	p := &prohibitions{names: map[string]bool{}}
	var decorators, names []string
	for name := range decoratorRefused {
		if !decoratorAllowed[name] {
			decorators = append(decorators, regexp.QuoteMeta(name))
		}
	}
	for name := range refused {
		if !allowed[name] {
			p.names[name] = true
			names = append(names, regexp.QuoteMeta(name))
		}
	}
	if len(decorators) == 0 && len(names) == 0 {
		return nil
	}
	slices.Sort(decorators)
	slices.Sort(names)
	var patterns []string
	if len(decorators) > 0 {
		patterns = append(patterns, `(?:^|[^\w/@])@(?:`+strings.Join(decorators, "|")+`)(?:[^\w/]|$)`)
	}
	if len(names) > 0 {
		alternatives := strings.Join(names, "|")
		patterns = append(patterns,
			"`(?:"+alternatives+")(?:`|\\.|<)",
			`"(?:`+alternatives+`)"`,
			`(?:^|[^\w$.])(?:`+alternatives+`)<`,
		)
	}
	p.mention = regexp.MustCompile(strings.Join(patterns, "|"))
	return p
}

// name reports whether a type wrapper, behavior or bundle of that name is
// prohibited. A nil receiver prohibits nothing.
func (p *prohibitions) name(name string) bool {
	return p != nil && p.names[name]
}

// mentions reports whether text names a prohibited construct as code.
func (p *prohibitions) mentions(text string) bool {
	return p != nil && p.mention.MatchString(text)
}

// The blocks of a Markdown page, as scrub reads it.
const (
	blockBlank = iota
	blockHeading
	blockFence
	blockTable
	blockItem
	blockParagraph
)

type block struct {
	kind  int
	lines []string
	// level is a heading's number of #.
	level int
}

var (
	headingLine = regexp.MustCompile(`^(#{1,6}) `)
	itemLine    = regexp.MustCompile(`^\s*(?:[-*]|\d+\.) `)
	// sentenceEnd is where one sentence of a paragraph ends and the next
	// begins: closing punctuation, a space, and a capital, a code span or
	// a decorator.
	sentenceEnd = regexp.MustCompile("([.!?])\\s+([A-Z`@(])")
)

// blocksOf splits a Markdown page into its headings, fenced blocks, tables,
// list items, paragraphs and blank lines.
func blocksOf(page string) []block {
	lines := strings.Split(page, "\n")
	var blocks []block
	for i := 0; i < len(lines); {
		line := lines[i]
		switch {
		case strings.TrimSpace(line) == "":
			blocks = append(blocks, block{kind: blockBlank, lines: []string{line}})
			i++
		case strings.HasPrefix(strings.TrimSpace(line), "```"):
			j := i + 1
			for j < len(lines) && !strings.HasPrefix(strings.TrimSpace(lines[j]), "```") {
				j++
			}
			j = min(j+1, len(lines))
			blocks = append(blocks, block{kind: blockFence, lines: lines[i:j]})
			i = j
		case headingLine.MatchString(line):
			blocks = append(blocks, block{kind: blockHeading, lines: []string{line}, level: len(headingLine.FindStringSubmatch(line)[1])})
			i++
		case strings.HasPrefix(line, "|"):
			j := i
			for j < len(lines) && strings.HasPrefix(lines[j], "|") {
				j++
			}
			blocks = append(blocks, block{kind: blockTable, lines: lines[i:j]})
			i = j
		default:
			kind := blockParagraph
			if itemLine.MatchString(line) {
				kind = blockItem
			}
			j := i + 1
			for j < len(lines) && continuesBlock(lines[j], kind) {
				j++
			}
			blocks = append(blocks, block{kind: kind, lines: lines[i:j]})
			i = j
		}
	}
	return blocks
}

// continuesBlock reports whether line is another line of a paragraph or of
// a list item: text that opens no block of its own.
func continuesBlock(line string, kind int) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, "```") || strings.HasPrefix(line, "|") || headingLine.MatchString(line) || itemLine.MatchString(line) {
		return false
	}
	return kind == blockParagraph || strings.HasPrefix(line, " ")
}

// scrub drops from a catalog page everything that names a prohibited
// construct as code: the section under a heading that names one, a fenced
// block that names one with the paragraphs under it, which are its
// declaration's comment, a table row and a list item that name one, and
// the sentences of a paragraph that name one, the rest of the paragraph
// wrapped again. A
// table left with no row and a heading left with nothing under it go too.
// What it cannot see is a construct named as a plain word of prose.
func scrub(page []byte, p *prohibitions) []byte {
	blocks := blocksOf(string(page))
	kept := make([]block, 0, len(blocks))
	skipping := 0 // the level of the prohibited heading being skipped
	// declaration is set after a fenced block went: the paragraphs under
	// it are the comment of the declaration it held, and go with it.
	declaration := false
	for _, b := range blocks {
		if declaration && (b.kind == blockBlank || b.kind == blockParagraph) {
			continue
		}
		declaration = false
		if b.kind == blockHeading {
			if skipping > 0 && b.level > skipping {
				continue
			}
			skipping = 0
			if p.mentions(b.lines[0]) {
				skipping = b.level
				continue
			}
			kept = append(kept, b)
			continue
		}
		if skipping > 0 {
			continue
		}
		switch b.kind {
		case blockFence:
			if p.mentions(strings.Join(b.lines, "\n")) {
				declaration = true
				continue
			}
		case blockItem:
			if p.mentions(strings.Join(b.lines, "\n")) {
				continue
			}
		case blockTable:
			// The first two lines are the header and its rule.
			if len(b.lines) <= 2 {
				break
			}
			rows := slices.DeleteFunc(slices.Clone(b.lines[2:]), p.mentions)
			if len(rows) == 0 {
				continue
			}
			b.lines = append(slices.Clone(b.lines[:2]), rows...)
		case blockParagraph:
			if p.mentions(strings.Join(b.lines, "\n")) {
				text := withoutSentences(strings.Join(b.lines, " "), p)
				if text == "" {
					continue
				}
				b.lines = strings.Split(wrapText(text, 72), "\n")
			}
		}
		kept = append(kept, b)
	}

	// A heading with nothing left under it, up to the next heading of its
	// level or above, goes, and then so may the one above it.
	for changed := true; changed; {
		changed = false
		for i := 0; i < len(kept); i++ {
			if kept[i].kind != blockHeading || kept[i].level == 1 {
				continue
			}
			j := i + 1
			for j < len(kept) && kept[j].kind == blockBlank {
				j++
			}
			if j == len(kept) || kept[j].kind == blockHeading && kept[j].level <= kept[i].level {
				kept = slices.Delete(kept, i, i+1)
				changed = true
				i--
			}
		}
	}

	var out []string
	blank := false
	for _, b := range kept {
		if b.kind == blockBlank {
			if blank {
				continue
			}
			blank = true
		} else {
			blank = false
		}
		out = append(out, b.lines...)
	}
	return []byte(strings.Join(out, "\n"))
}

// withoutSentences is a paragraph's text without the sentences that name a
// prohibited construct.
func withoutSentences(text string, p *prohibitions) string {
	var sentences []string
	for {
		loc := sentenceEnd.FindStringSubmatchIndex(text)
		if loc == nil {
			sentences = append(sentences, text)
			break
		}
		// loc[3] ends the punctuation, loc[4] starts the next sentence.
		sentences = append(sentences, text[:loc[3]])
		text = text[loc[4]:]
	}
	sentences = slices.DeleteFunc(sentences, p.mentions)
	return strings.Join(sentences, " ")
}

// wrapText breaks text into lines of at most width characters at spaces.
func wrapText(text string, width int) string {
	var lines []string
	line := ""
	for _, word := range strings.Fields(text) {
		if line != "" && len(line)+1+len(word) > width {
			lines = append(lines, line)
			line = word
			continue
		}
		if line != "" {
			line += " "
		}
		line += word
	}
	return strings.Join(append(lines, line), "\n")
}

// withoutMembers is an interface declaration without the members whose
// name drop holds, each with the comment above it: BehaviorConfigs without
// the behaviors a profile prohibits.
func withoutMembers(text string, drop func(name string) bool) string {
	var out, pending []string
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "/**") || strings.HasPrefix(trimmed, "*") || strings.HasPrefix(trimmed, "//") {
			pending = append(pending, line)
			continue
		}
		if m := configMember.FindStringSubmatch(line); m != nil && drop(m[1]) {
			pending = nil
			continue
		}
		out = append(append(out, pending...), line)
		pending = nil
	}
	return strings.Join(append(out, pending...), "\n")
}
