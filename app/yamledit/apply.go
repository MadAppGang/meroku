package yamledit

import (
	"bytes"
	"errors"
	"fmt"
	"sort"

	"gopkg.in/yaml.v3"
)

// Apply returns the document with the edits applied, and the comments that went
// with removed or replaced text. On an error there are no bytes: *AmbiguousError,
// *UnsupportedError or *PathError.
func Apply(src []byte, edits []Edit, order KeyOrder) (out []byte, lost []LostComment, err error) {
	r, err := apply(src, edits, order)
	if err != nil {
		return nil, nil, err
	}
	return r.out, r.lost, nil
}

// ApplyMap returns the document changed so that its data equals want. The moves
// run first, then the remaining differences are applied. The result is compared
// with want itself. Line numbers in lost are lines of src.
func ApplyMap(src []byte, moves []Edit, want map[string]interface{}, order KeyOrder, ids Identity) (out []byte, lost []LostComment, err error) {
	first, err := apply(src, moves, order)
	if err != nil {
		return nil, nil, err
	}
	edits, err := Diff(first.out, want, ids)
	if err != nil {
		return nil, nil, err
	}
	second, err := apply(first.out, edits, order)
	if err != nil {
		return nil, nil, err
	}
	if err := Verify(second.out, want); err != nil {
		return nil, nil, err
	}
	lost = first.lost
	for _, c := range second.lost {
		c.Line = first.sourceLine(c.Line)
		lost = append(lost, c)
	}
	return second.out, lost, nil
}

// CommentsLeft returns the comment lines directly above the entries that edits
// remove. Apply keeps them in the document, because they may describe something
// else.
func CommentsLeft(src []byte, edits []Edit) (left []LostComment, err error) {
	d, err := load(src)
	if err != nil {
		return nil, err
	}
	defer recoverError(&err)
	d.removals(edits, func(e Edit, parent *yaml.Node, i int) {
		list := d.entries[parent]
		from := d.commentsAbove(list, i, !isFlow(parent))
		for line := d.lineOf(from); line < d.lineOf(list[i].start); line++ {
			left = append(left, d.report(d.comments[d.byLine[line]], e.Path))
		}
	})
	return left, nil
}

func (d *document) report(c comment, owner Path) LostComment {
	return LostComment{Line: c.line + 1, Text: string(d.src[c.start:c.end]), Owner: owner}
}

// result is an edited document.
type result struct {
	out     []byte
	lost    []LostComment
	sources []int // per line of out the line of the source, or -1
}

func (r *result) sourceLine(line int) int {
	if line < 1 || line > len(r.sources) || r.sources[line-1] < 0 {
		return 0
	}
	return r.sources[line-1] + 1
}

func apply(src []byte, edits []Edit, order KeyOrder) (r *result, err error) {
	d, err := load(src)
	if err != nil {
		return nil, err
	}
	defer recoverError(&err)
	if len(edits) == 0 {
		r = &result{out: append([]byte(nil), src...)}
		for i := 0; i < d.lineCount(); i++ {
			r.sources = append(r.sources, i)
		}
		return r, nil
	}
	want := d.collect(edits).applyToData(d.data, true, nil).(anyMap)

	// The last line of a file decides in two cases whether a block scalar keeps
	// its final line break. The proof finds these, and another way of writing
	// the same data is tried.
	var firstErr error
	for _, way := range []struct{ literals, trimEnd bool }{{true, true}, {false, true}, {true, false}, {false, false}} {
		if !way.trimEnd && !d.addedEOL {
			break
		}
		p := &planner{document: d, order: order, useLiterals: way.literals}
		r, err := p.run(d.collect(edits), want, way.trimEnd)
		if err == nil {
			return r, nil
		}
		if firstErr == nil {
			firstErr = err
		}
		var unproven *proofError
		if !errors.As(err, &unproven) {
			break
		}
	}
	return nil, plainError(firstErr)
}

// proofError marks a result that does not read back as wanted.
type proofError struct{ err error }

func (e *proofError) Error() string { return e.err.Error() }

func plainError(err error) error {
	var unproven *proofError
	if errors.As(err, &unproven) {
		return unproven.err
	}
	return err
}

func (p *planner) run(c *change, want anyMap, trimEnd bool) (r *result, err error) {
	defer recoverError(&err)
	p.planRoot(c)
	sort.SliceStable(p.splices, func(i, j int) bool {
		a, b := p.splices[i], p.splices[j]
		if a.start != b.start {
			return a.start < b.start
		}
		if (a.end == a.start) != (b.end == b.start) {
			return a.end == a.start
		}
		return a.seq < b.seq
	})
	r = p.compose()
	if err := p.proveOutside(r.out); err != nil {
		return nil, err
	}
	if p.addedEOL && trimEnd {
		r.out = bytes.TrimSuffix(r.out, []byte(p.eol))
	}
	r.lost = p.lostComments()
	if err := p.prove(r, want); err != nil {
		return nil, &proofError{err}
	}
	return r, nil
}

func (p *planner) compose() *result {
	var out []byte
	r := &result{sources: []int{-1}}
	copyText := func(text []byte, marks []mark, next func(offset int) int) {
		for i := 0; i < len(text); i++ {
			for len(marks) > 0 && marks[0].offset == i {
				r.sources[len(r.sources)-1] = marks[0].line
				marks = marks[1:]
			}
			if n := breakLen(text, i); n > 0 {
				i += n - 1
				r.sources = append(r.sources, next(i+1))
			}
		}
		out = append(out, text...)
	}
	fromSource := func(start, end int) {
		if start == end {
			return
		}
		r.sources[len(r.sources)-1] = p.lineOf(start)
		copyText(p.src[start:end], nil, func(offset int) int {
			if start+offset < end {
				return p.lineOf(start + offset)
			}
			return -1
		})
	}
	last := 0
	for _, s := range p.splices {
		if s.start < last {
			fail(&UnsupportedError{Reason: fmt.Sprintf("two edits change the same text at %s", s.owner), Line: p.lineOf(s.start) + 1})
		}
		fromSource(last, s.start)
		copyText([]byte(s.text), s.marks, func(int) int { return -1 })
		last = s.end
	}
	fromSource(last, len(p.src))
	r.out = out
	return r
}

// proveOutside checks that every byte outside the splices is in out, unchanged
// and in order.
func (p *planner) proveOutside(out []byte) error {
	from, at := 0, 0
	check := func(until int) bool {
		n := until - from
		ok := at+n <= len(out) && bytes.Equal(p.src[from:until], out[at:at+n])
		at += n
		return ok
	}
	for _, s := range p.splices {
		if !check(s.start) || !bytes.HasPrefix(out[at:], []byte(s.text)) {
			return &UnsupportedError{Reason: "the edit would change text outside its place", Line: p.lineOf(from) + 1}
		}
		at += len(s.text)
		from = s.end
	}
	if !check(len(p.src)) || at != len(out) {
		return &UnsupportedError{Reason: "the edit would change text outside its place", Line: p.lineOf(from) + 1}
	}
	return nil
}

func (p *planner) lostComments() []LostComment {
	var lost []LostComment
	for _, s := range p.splices {
		if s.moved != nil && !s.moved.asData {
			continue
		}
		for _, c := range p.comments {
			if c.start >= s.start && c.start < s.end {
				lost = append(lost, p.report(c, s.owner))
			}
		}
	}
	return lost
}

// prove reads the result again: its data must be the wanted data, and each
// comment must be in it or in the list of lost ones.
func (p *planner) prove(r *result, want anyMap) error {
	d, err := load(r.out)
	if err != nil {
		return &UnsupportedError{Reason: "the edited text cannot be read back: " + err.Error()}
	}
	if err := proveEqual(d.data, want); err != nil {
		return err
	}
	balance := map[string]int{}
	for _, c := range p.comments {
		balance[string(p.src[c.start:c.end])]++
	}
	for _, c := range r.lost {
		balance[c.Text]--
	}
	for _, c := range d.comments {
		balance[string(d.src[c.start:c.end])]--
	}
	for _, n := range balance {
		if n != 0 {
			return &UnsupportedError{Reason: "a comment would be lost without notice"}
		}
	}
	return nil
}
