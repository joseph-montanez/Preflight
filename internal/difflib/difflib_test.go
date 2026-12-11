package difflib

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

const sampleUnifiedDiff = `--- /remote/main.go
+++ /local/main.go
@@ -1,4 +1,5 @@
 package main
-func message() string { return "old" }
+func message() string { return "new" }
+func enabled() bool { return true }
 
 func main() {}
`

func TestParseSectionsSingleChange(t *testing.T) {
	sections := ParseSections(sampleUnifiedDiff)
	if len(sections) != 1 {
		t.Fatalf("sections = %d, want 1", len(sections))
	}
	sec := sections[0]
	want := ChangeSection{
		Index:           0,
		LocalStartLine:  2,
		LocalLineCount:  2,
		RemoteStartLine: 2,
		RemoteLineCount: 1,
		RemoteLines:     []string{`func message() string { return "old" }`},
		LocalLines: []string{
			`func message() string { return "new" }`,
			`func enabled() bool { return true }`,
		},
	}
	if !reflect.DeepEqual(sec, want) {
		t.Fatalf("section = %+v, want %+v", sec, want)
	}
}

func TestParseSectionsMultipleHunks(t *testing.T) {
	unified := "@@ -1,2 +1,2 @@\n-a\n+b\n c\n@@ -10,2 +10,3 @@\n x\n+y\n+z\n"
	sections := ParseSections(unified)
	if len(sections) != 2 {
		t.Fatalf("sections = %d, want 2", len(sections))
	}
	if sections[0].RemoteStartLine != 1 || sections[0].LocalStartLine != 1 {
		t.Fatalf("first section starts = %d/%d, want 1/1", sections[0].RemoteStartLine, sections[0].LocalStartLine)
	}
	if sections[1].Index != 1 || len(sections[1].LocalLines) != 2 || len(sections[1].RemoteLines) != 0 {
		t.Fatalf("second section = %+v, want pure addition of 2 lines", sections[1])
	}
	// Pure addition anchors the remote start at the hunk's old counter.
	if sections[1].RemoteStartLine != 11 {
		t.Fatalf("pure-add remote start = %d, want 11", sections[1].RemoteStartLine)
	}
}

func TestParseSectionsPureDeletion(t *testing.T) {
	unified := "@@ -5,3 +5,2 @@\n keep\n-gone\n keep2\n"
	sections := ParseSections(unified)
	if len(sections) != 1 {
		t.Fatalf("sections = %d, want 1", len(sections))
	}
	sec := sections[0]
	if sec.RemoteLineCount != 1 || sec.LocalLineCount != 0 {
		t.Fatalf("section = %+v, want pure deletion", sec)
	}
	if sec.LocalStartLine != 6 {
		t.Fatalf("pure-delete local start = %d, want 6", sec.LocalStartLine)
	}
}

func TestParseSectionsEmpty(t *testing.T) {
	if sections := ParseSections(""); len(sections) != 0 {
		t.Fatalf("empty diff sections = %v", sections)
	}
	if sections := ParseSections("--- a\n+++ b\n"); len(sections) != 0 {
		t.Fatalf("header-only diff sections = %v", sections)
	}
}

func TestApplySectionLines(t *testing.T) {
	lines := []string{"package main", `func message() string { return "new" }`, `func enabled() bool { return true }`, "", "func main() {}"}
	sections := ParseSections(sampleUnifiedDiff)
	got, err := ApplySectionLines(lines, sections[0])
	if err != nil {
		t.Fatalf("ApplySectionLines: %v", err)
	}
	want := []string{"package main", `func message() string { return "old" }`, "", "func main() {}"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestApplySectionLinesInvalid(t *testing.T) {
	sec := ChangeSection{Index: 0, LocalStartLine: 99, LocalLineCount: 1, RemoteLines: []string{"x"}}
	if _, err := ApplySectionLines([]string{"a"}, sec); err == nil {
		t.Fatal("out-of-range section should fail")
	}
}

func TestChangeSectionJSONRoundTrip(t *testing.T) {
	sections := ParseSections(sampleUnifiedDiff)
	if len(sections) != 1 {
		t.Fatalf("sections = %d, want 1", len(sections))
	}
	data, err := json.Marshal(sections[0])
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	// Every field must be present under its short JSON name.
	for _, key := range []string{`"index"`, `"local_start_line"`, `"local_line_count"`, `"remote_start_line"`, `"remote_line_count"`, `"remote_lines"`, `"local_lines"`} {
		if !strings.Contains(string(data), key) {
			t.Fatalf("marshaled section missing %s: %s", key, data)
		}
	}
	var back ChangeSection
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !reflect.DeepEqual(back, sections[0]) {
		t.Fatalf("round trip = %+v, want %+v", back, sections[0])
	}
}

func TestDiffConversionRoundTrip(t *testing.T) {
	sections := ParseSections(sampleUnifiedDiff)
	back := FromDiff(sections[0].ToDiff())
	if !reflect.DeepEqual(back, sections[0]) {
		t.Fatalf("conversion round trip = %+v, want %+v", back, sections[0])
	}
}
