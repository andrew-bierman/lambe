package tui

import (
	"sort"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/list"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

// Filter matches what the table shows: id, title, the PHASE word, the
// workflow name, the worker host, and (in multi-store mode) the store prefix.
// Terms are separated by spaces and all must match; a term may be scoped with
// a field prefix (id:, phase:, wf:, title:, host:, store:) or negated with a
// leading '-' (e.g. -phase:passed). Matching is a case-insensitive substring
// test. shortcut: no fuzzy fallback, because subsequence matches were noise
// (/passed hit escalated rows); revisit only if users ask for typo tolerance.

const filterSep = "\x1f" // separates fields inside runItem.FilterValue

// Field indexes inside a filter target.
const (
	fID = iota
	fTitle
	fPhase
	fWorkflow
	fHost
	fStore
	fieldCount
)

var filterFields = map[string]int{
	"id":       fID,
	"title":    fTitle,
	"phase":    fPhase,
	"wf":       fWorkflow,
	"workflow": fWorkflow,
	"host":     fHost,
	"store":    fStore,
}

// FilterValue is the searchable text of the row: the same words the table shows.
func (i runItem) FilterValue() string {
	now := time.Now
	if i.now != nil {
		now = i.now
	}
	_, _, phase := presentPhase(i.run.Phase, i.live, stalledFor(i.run, i.live, now()) > 0)
	store := ""
	if prefix, _, ok := strings.Cut(i.run.IssueID, "/"); ok {
		store = prefix
	}
	parts := [fieldCount]string{
		fID:       i.run.IssueID,
		fTitle:    oneLine(i.run.Title),
		fPhase:    phase,
		fWorkflow: i.run.Workflow,
		fHost:     i.run.Host,
		fStore:    store,
	}
	for k, p := range parts {
		if strings.Contains(p, filterSep) {
			parts[k] = strings.ReplaceAll(p, filterSep, " ")
		}
	}
	return strings.Join(parts[:], filterSep)
}

// filterTerm is one parsed query term; field is -1 when unscoped.
type filterTerm struct {
	field  int
	text   string // lower case
	negate bool
}

func parseFilter(query string) []filterTerm {
	var terms []filterTerm
	for _, w := range strings.Fields(strings.ToLower(query)) {
		negate := false
		if len(w) > 1 && w[0] == '-' {
			negate = true
			w = w[1:]
		}
		field := -1
		if name, rest, ok := strings.Cut(w, ":"); ok {
			if f, known := filterFields[name]; known {
				field, w = f, rest
			}
		}
		if w != "" {
			terms = append(terms, filterTerm{field: field, text: w, negate: negate})
		}
	}
	return terms
}

// scoreLower ranks how well one already-lowercased field matches (lower is
// better); ok is false when it does not.
func (t filterTerm) scoreLower(field int, lowerValue string) (score int, ok bool) {
	if t.field >= 0 && t.field != field {
		return 0, false
	}
	switch {
	case lowerValue == t.text:
		return field, true // id 0, title 1, phase 2, workflow 3, host 4, store 5
	case strings.HasPrefix(lowerValue, t.text):
		return fieldCount + field, true
	case field == fTitle && strings.Contains(lowerValue, " "+t.text):
		return 2 * fieldCount, true
	case strings.Contains(lowerValue, t.text):
		return 2*fieldCount + 1 + field, true
	}
	return 0, false
}

// cutFilterFields splits a filterSep-delimited target into f without slice allocations.
func cutFilterFields(target string) [fieldCount]string {
	var f [fieldCount]string
	rem := target
	for i := range fieldCount {
		if i == fieldCount-1 {
			f[i] = rem
			break
		}
		idx := strings.IndexByte(rem, filterSep[0])
		if idx < 0 {
			f[i] = rem
			break
		}
		f[i] = rem[:idx]
		rem = rem[idx+1:]
	}
	return f
}

// filterRuns is the list.FilterFunc: AND of all terms, best matches first, ties keep table order.
func filterRuns(query string, targets []string) []list.Rank {
	terms := parseFilter(query)
	if len(terms) == 0 {
		ranks := make([]list.Rank, len(targets))
		for i := range targets {
			ranks[i] = list.Rank{Index: i}
		}
		return ranks
	}
	type scored struct{ index, score int }
	hits := make([]scored, 0, min(len(targets), 64))
	for idx, target := range targets {
		f := cutFilterFields(target)
		var lower [fieldCount]string
		var lowered [fieldCount]bool
		fieldLower := func(k int) string {
			if !lowered[k] {
				lower[k] = strings.ToLower(f[k])
				lowered[k] = true
			}
			return lower[k]
		}
		total, all := 0, true
		for _, t := range terms {
			best, found := -1, false
			if t.field >= 0 {
				if s, ok := t.scoreLower(t.field, fieldLower(t.field)); ok {
					best, found = s, true
				}
			} else {
				for field := range fieldCount {
					if f[field] == "" {
						continue
					}
					if s, ok := t.scoreLower(field, fieldLower(field)); ok && (!found || s < best) {
						best, found = s, true
					}
				}
			}
			if t.negate {
				if found {
					all = false
					break
				}
				continue
			}
			if !found {
				all = false
				break
			}
			total += best
		}
		if all {
			hits = append(hits, scored{idx, total})
		}
	}
	sort.SliceStable(hits, func(a, b int) bool { return hits[a].score < hits[b].score })
	ranks := make([]list.Rank, len(hits))
	for i, h := range hits {
		ranks[i] = list.Rank{Index: h.index}
	}
	return ranks
}

// cell truncates text to width, pads it and renders it with base, marking the
// substrings the active filter terms matched.
func (m *Model) cell(text string, width int, base lipgloss.Style, field int) string {
	text = oneLine(text)
	var textW int
	if isPrintableASCII(text) && len(text) <= width {
		textW = len(text)
	} else {
		text = ansi.Truncate(text, width, "…")
		textW = lipgloss.Width(text)
	}
	gap := ""
	if padW := width - textW; padW > 0 {
		gap = strings.Repeat(" ", padW)
	}
	if len(m.filterTerms) == 0 {
		return base.Render(text + gap)
	}
	hasApplicable := false
	for _, t := range m.filterTerms {
		if !t.negate && (t.field < 0 || t.field == field) {
			hasApplicable = true
			break
		}
	}
	if !hasApplicable {
		return base.Render(text + gap)
	}
	hl := base.Underline(true).Bold(true).Foreground(accentColor)
	lower := strings.ToLower(text)
	if len(lower) != len(text) { // case folding changed byte lengths: skip marking
		return base.Render(text + gap)
	}
	marked := make([]bool, len(text))
	hit := false
	for _, t := range m.filterTerms {
		if t.negate || (t.field >= 0 && t.field != field) {
			continue
		}
		for from := 0; ; {
			at := strings.Index(lower[from:], t.text)
			if at < 0 {
				break
			}
			for k := from + at; k < from+at+len(t.text); k++ {
				marked[k], hit = true, true
			}
			from += at + len(t.text)
		}
	}
	if !hit {
		return base.Render(text + gap)
	}
	var b strings.Builder
	for start := 0; start < len(text); {
		end := start
		for end < len(text) && marked[end] == marked[start] {
			end++
		}
		// Runs never split a rune: match bytes are whole ASCII/UTF-8 sequences of the lowered text.
		style := base
		if marked[start] {
			style = hl
		}
		b.WriteString(style.Render(text[start:end]))
		start = end
	}
	if gap == "" {
		return b.String()
	}
	return b.String() + base.Render(gap)
}
