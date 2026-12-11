// Package difflib holds the importable unified-diff section core: parsing
// a unified diff into discrete JSON-ready change sections and applying
// one section to in-memory lines. The section extraction mirrors the
// review TUI's split-diff parsing (internal/tui) and the apply step
// delegates to the diff engine (internal/diff), so there is a single
// implementation of each. A future net/http tier can serve ChangeSection
// values as JSON directly.
package difflib

import (
	"regexp"
	"strconv"
	"strings"

	"preflight/internal/diff"
)

// ChangeSection represents a discrete difference block between remote
// (old) and local (new) file content. The field names mirror
// diff.ChangeSection; the JSON tags make it servable as-is.
type ChangeSection struct {
	Index           int      `json:"index"`
	LocalStartLine  int      `json:"local_start_line"`
	LocalLineCount  int      `json:"local_line_count"`
	RemoteStartLine int      `json:"remote_start_line"`
	RemoteLineCount int      `json:"remote_line_count"`
	RemoteLines     []string `json:"remote_lines"`
	LocalLines      []string `json:"local_lines"`
}

// ToDiff converts to the diff engine's section type.
func (s ChangeSection) ToDiff() diff.ChangeSection {
	return diff.ChangeSection{
		Index:           s.Index,
		LocalStartLine:  s.LocalStartLine,
		LocalLineCount:  s.LocalLineCount,
		RemoteStartLine: s.RemoteStartLine,
		RemoteLineCount: s.RemoteLineCount,
		RemoteLines:     append([]string(nil), s.RemoteLines...),
		LocalLines:      append([]string(nil), s.LocalLines...),
	}
}

// FromDiff converts the diff engine's section type.
func FromDiff(s diff.ChangeSection) ChangeSection {
	return ChangeSection{
		Index:           s.Index,
		LocalStartLine:  s.LocalStartLine,
		LocalLineCount:  s.LocalLineCount,
		RemoteStartLine: s.RemoteStartLine,
		RemoteLineCount: s.RemoteLineCount,
		RemoteLines:     append([]string(nil), s.RemoteLines...),
		LocalLines:      append([]string(nil), s.LocalLines...),
	}
}

// NumberedLine is one diff content line with its 1-based file line number.
type NumberedLine struct {
	Number int    `json:"number"`
	Text   string `json:"text"`
}

var hunkHeaderPattern = regexp.MustCompile(`^@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@(.*)$`)

// ParseSections extracts the discrete change sections from a unified
// diff. Context lines, hunk headers, "\ No newline" markers, and the
// trailing empty split element terminate runs exactly as the review
// TUI's split-diff parser does, so section indices line up with its rows.
func ParseSections(unified string) []ChangeSection {
	lines := strings.Split(strings.ReplaceAll(unified, "\r\n", "\n"), "\n")
	var sections []ChangeSection
	var removed, added []NumberedLine
	oldNumber, newNumber := 0, 0
	inHunk := false

	flush := func() {
		if len(removed) == 0 && len(added) == 0 {
			return
		}
		sec := ChangeSection{Index: len(sections)}
		if len(added) > 0 {
			sec.LocalStartLine = added[0].Number
			sec.LocalLineCount = len(added)
			sec.LocalLines = make([]string, len(added))
			for i, l := range added {
				sec.LocalLines[i] = l.Text
			}
		} else {
			sec.LocalStartLine = newNumber
		}
		if len(removed) > 0 {
			sec.RemoteStartLine = removed[0].Number
			sec.RemoteLineCount = len(removed)
			sec.RemoteLines = make([]string, len(removed))
			for i, l := range removed {
				sec.RemoteLines[i] = l.Text
			}
		} else {
			sec.RemoteStartLine = oldNumber
		}
		sections = append(sections, sec)
		removed = removed[:0]
		added = added[:0]
	}

	for _, line := range lines {
		if matches := hunkHeaderPattern.FindStringSubmatch(line); matches != nil {
			flush()
			oldNumber, _ = strconv.Atoi(matches[1])
			newNumber, _ = strconv.Atoi(matches[2])
			inHunk = true
			continue
		}
		if !inHunk || line == `\ No newline at end of file` {
			continue
		}
		if line == "" {
			// strings.Split adds one empty item for the final newline. An actual
			// blank diff line still has a leading context/add/remove marker.
			continue
		}
		switch line[0] {
		case ' ':
			flush()
			oldNumber++
			newNumber++
		case '-':
			removed = append(removed, NumberedLine{Number: oldNumber, Text: line[1:]})
			oldNumber++
		case '+':
			added = append(added, NumberedLine{Number: newNumber, Text: line[1:]})
			newNumber++
		}
	}
	flush()
	return sections
}

// ApplySectionLines applies a ChangeSection to an in-memory slice of
// lines, returning the modified lines. It delegates to the diff engine
// so file patching stays in one place.
func ApplySectionLines(lines []string, section ChangeSection) ([]string, error) {
	return diff.ApplySectionLines(lines, section.ToDiff())
}
