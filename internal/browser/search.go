// Package browser search wrappers: the pipeline-search core lives in
// internal/searchlib (no Bubble Tea dependencies) so a future net/http
// tier can import it. These thin wrappers keep the TUI's unexported
// names stable for the model, messages, and existing tests.
package browser

import (
	"context"

	"preflight/internal/searchlib"
)

type searchFilterKind = searchlib.FilterKind

const (
	searchByPath      = searchlib.ByPath
	searchByType      = searchlib.ByType
	searchByExtension = searchlib.ByExtension
	searchByContents  = searchlib.ByContents
	searchByGit       = searchlib.ByGit
)

type searchFilter = searchlib.Filter

type searchResult = searchlib.Result

// parseSearchQuery keeps the user's pipeline order intact; see
// searchlib.ParseSearchQuery.
func parseSearchQuery(query string) ([]searchFilter, error) {
	return searchlib.ParseSearchQuery(query)
}

func hasContentsFilter(filters []searchFilter) bool {
	return searchlib.HasContentsFilter(filters)
}

// applySearchFilters evaluates stages from left to right; see
// searchlib.ApplySearchFilters.
func applySearchFilters(ctx context.Context, root string, dirs, files []string, filters []searchFilter) ([]searchResult, error) {
	return searchlib.ApplySearchFilters(ctx, root, dirs, files, filters)
}

// scorePath ranks a root-relative path against a query; see
// searchlib.ScorePath.
func scorePath(rel string, dir bool, query string) int {
	return searchlib.ScorePath(rel, dir, query)
}

func abbreviatedPathMatch(candidate, query string) bool {
	return searchlib.AbbreviatedPathMatch(candidate, query)
}

// fileContains searches in bounded chunks; see searchlib.FileContains.
func fileContains(ctx context.Context, filename string, needle []byte) (bool, error) {
	return searchlib.FileContains(ctx, filename, needle)
}
