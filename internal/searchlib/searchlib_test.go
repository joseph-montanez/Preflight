package searchlib

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func mustParse(t *testing.T, query string) []Filter {
	t.Helper()
	filters, err := ParseSearchQuery(query)
	if err != nil {
		t.Fatalf("ParseSearchQuery(%q): %v", query, err)
	}
	return filters
}

func TestParsePreservesFilterOrder(t *testing.T) {
	filters := mustParse(t, "actions/ | %ext *.php | %contents: machines_demo")
	wantKinds := []FilterKind{ByPath, ByExtension, ByContents}
	if len(filters) != len(wantKinds) {
		t.Fatalf("filters = %+v, want %d stages", filters, len(wantKinds))
	}
	for i, want := range wantKinds {
		if filters[i].Kind != want {
			t.Fatalf("filter %d kind = %v, want %v (all: %+v)", i, filters[i].Kind, want, filters)
		}
	}
	filters = mustParse(t, "%type: folder | %s actions")
	if len(filters) != 2 || filters[0].Kind != ByType || filters[1].Kind != ByPath {
		t.Fatalf("explicit reordered filters = %+v", filters)
	}
}

func TestParseRejectsInvalidFilters(t *testing.T) {
	for _, query := range []string{"%owner: me", "%type: link", "%"} {
		if _, err := ParseSearchQuery(query); err == nil {
			t.Fatalf("ParseSearchQuery(%q) unexpectedly succeeded", query)
		}
	}
}

func TestHasContentsFilter(t *testing.T) {
	if HasContentsFilter(mustParse(t, "index | %ext php")) {
		t.Fatal("no contents stage, want false")
	}
	if !HasContentsFilter(mustParse(t, "%contents: needle")) {
		t.Fatal("contents stage, want true")
	}
}

func TestApplyTypeAndExtensionForms(t *testing.T) {
	dirs := []string{"edit2", "src"}
	files := []string{"EDIT2.PHP", "src/edit2.txt", "src/index.php"}
	tests := []struct {
		name  string
		query string
		want  string
	}{
		{name: "file type", query: "%type: file | %s index", want: "src/index.php"},
		{name: "bare extension", query: "%ext php | %s edit2", want: "EDIT2.PHP"},
		{name: "dot extension", query: "%ext .php | %s index", want: "src/index.php"},
		{name: "glob extension", query: "%ext *.txt | %s edit2", want: "src/edit2.txt"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			results, err := ApplySearchFilters(context.Background(), t.TempDir(), dirs, files, mustParse(t, tt.query))
			if err != nil {
				t.Fatal(err)
			}
			if len(results) != 1 || results[0].Path != tt.want || results[0].Dir {
				t.Fatalf("results = %+v, want file %q", results, tt.want)
			}
		})
	}
}

func TestApplyContentsFilter(t *testing.T) {
	root := t.TempDir()
	for name, data := range map[string]string{"hit.php": "xxx machines_demo yyy", "miss.php": "nothing here"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	results, err := ApplySearchFilters(context.Background(), root, nil,
		[]string{"hit.php", "miss.php"}, mustParse(t, "%contents: machines_demo"))
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].Path != "hit.php" {
		t.Fatalf("results = %+v, want [hit.php]", results)
	}
}

func TestApplyCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ApplySearchFilters(ctx, t.TempDir(), []string{"a"}, []string{"b.php"}, mustParse(t, "b")); err == nil {
		t.Fatal("canceled ctx should fail")
	}
}

func TestScorePathRanking(t *testing.T) {
	if got := ScorePath("src/index.php", false, "index"); got != 1 {
		t.Fatalf("prefix basename score = %d, want 1", got)
	}
	if got := ScorePath("kiosks/public_html/actions", true, "k/p/a"); got != 2 {
		t.Fatalf("abbreviated path score = %d, want 2", got)
	}
	if got := ScorePath("src/other.php", false, "index"); got != -1 {
		t.Fatalf("non-match score = %d, want -1", got)
	}
	if got := ScorePath("src/sub/file.php", false, "sub/"); got != 2 {
		t.Fatalf("folder scope score = %d, want 2", got)
	}
	if got := ScorePath("src/sub", true, "sub/"); got != 0 {
		t.Fatalf("folder itself score = %d, want 0", got)
	}
}

func TestAbbreviatedPathMatch(t *testing.T) {
	if !AbbreviatedPathMatch("kiosks/public_html/actions", "k/p/a") {
		t.Fatal("expected abbreviated match")
	}
	if AbbreviatedPathMatch("kiosks/public_html/actions", "k/a") {
		t.Fatal("non-consecutive segments must not match")
	}
}

func TestFileContainsAcrossChunkBoundary(t *testing.T) {
	root := t.TempDir()
	filename := filepath.Join(root, "large.php")
	prefix := bytes.Repeat([]byte{'x'}, 64*1024-4)
	data := append(prefix, []byte("machines_demo")...)
	if err := os.WriteFile(filename, data, 0o644); err != nil {
		t.Fatal(err)
	}
	matched, err := FileContains(context.Background(), filename, []byte("machines_demo"))
	if err != nil {
		t.Fatal(err)
	}
	if !matched {
		t.Fatal("expected match spanning read chunks")
	}
	if _, err := FileContains(context.Background(), filename+".missing", []byte("x")); err == nil {
		t.Fatal("missing file should error")
	}
}

func TestFileContainsCanceledContext(t *testing.T) {
	root := t.TempDir()
	filename := filepath.Join(root, "big.php")
	if err := os.WriteFile(filename, bytes.Repeat([]byte{'x'}, 200*1024), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := FileContains(ctx, filename, []byte("zzz")); err == nil || !strings.Contains(err.Error(), "canceled") {
		t.Fatalf("canceled ctx err = %v, want context.Canceled", err)
	}
}
