// Package searchlib holds the importable pipeline-search core behind the
// local file browser: query parsing, staged filtering and scoring, and
// chunked content search. It has no Bubble Tea dependencies so a future
// net/http tier can call it directly; internal/browser keeps thin
// wrappers over it.
package searchlib

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"preflight/internal/git"
)

// FilterKind selects one pipeline stage.
type FilterKind uint8

const (
	ByPath FilterKind = iota
	ByType
	ByExtension
	ByContents
	ByGit
)

// Filter is one pipeline stage: its kind plus the raw value text.
type Filter struct {
	Kind  FilterKind
	Value string
}

// Result is one live-search match: a root-relative path plus whether it
// is a folder (folders render with a trailing "/" and rank before files
// within the same score tier).
type Result struct {
	Path string `json:"path"`
	Dir  bool   `json:"dir"`
}

// ParseSearchQuery keeps the user's pipeline order intact. The first plain
// stage is the implicit %s filter; accepting plain search stages later too is
// intentional, while %s makes that intent unambiguous after another filter.
func ParseSearchQuery(query string) ([]Filter, error) {
	stages := strings.Split(query, "|")
	filters := make([]Filter, 0, len(stages))
	for _, raw := range stages {
		stage := strings.TrimSpace(raw)
		if stage == "" {
			continue
		}
		if !strings.HasPrefix(stage, "%") {
			filters = append(filters, Filter{Kind: ByPath, Value: stage})
			continue
		}

		body := strings.TrimSpace(strings.TrimPrefix(stage, "%"))
		cut := strings.IndexAny(body, ": \t")
		name, value := body, ""
		if cut >= 0 {
			name = body[:cut]
			value = strings.TrimSpace(strings.TrimLeft(body[cut:], ": \t"))
		}
		if name == "" {
			return nil, fmt.Errorf("expected a filter name after %%")
		}

		switch strings.ToLower(name) {
		case "s", "search":
			if value != "" {
				filters = append(filters, Filter{Kind: ByPath, Value: value})
			}
		case "type":
			switch strings.ToLower(value) {
			case "":
				continue
			case "folder", "dir", "directory":
				value = "folder"
			case "file":
				value = "file"
			default:
				return nil, fmt.Errorf("%%type must be file or folder")
			}
			filters = append(filters, Filter{Kind: ByType, Value: value})
		case "ext", "extension":
			if value != "" {
				// Accept the Markdown-looking \*.php form as well as *.php.
				value = strings.ReplaceAll(value, `\*`, "*")
				filters = append(filters, Filter{Kind: ByExtension, Value: value})
			}
		case "contents", "content":
			if value != "" {
				filters = append(filters, Filter{Kind: ByContents, Value: value})
			}
		case "git", "status":
			filters = append(filters, Filter{Kind: ByGit, Value: value})
		default:
			return nil, fmt.Errorf("unknown filter %%%s", name)
		}
	}
	return filters, nil
}

// HasContentsFilter reports whether any stage scans file contents (used
// to debounce content search behind typing).
func HasContentsFilter(filters []Filter) bool {
	for _, filter := range filters {
		if filter.Kind == ByContents {
			return true
		}
	}
	return false
}

// ApplySearchFilters evaluates stages from left to right. This is important
// for content lookup: a preceding path or extension stage reduces the number
// of files opened, while putting %contents first deliberately scans all files.
func ApplySearchFilters(ctx context.Context, root string, dirs, files []string, filters []Filter) ([]Result, error) {
	if len(filters) == 0 {
		return nil, nil
	}
	results := make([]Result, 0, len(dirs)+len(files))
	for _, dir := range dirs {
		results = append(results, Result{Path: dir, Dir: true})
	}
	for _, file := range files {
		results = append(results, Result{Path: file})
	}

	for _, filter := range filters {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		switch filter.Kind {
		case ByPath:
			type scored struct {
				result Result
				score  int
			}
			matches := make([]scored, 0, len(results))
			for _, result := range results {
				if score := ScorePath(result.Path, result.Dir, filter.Value); score >= 0 {
					matches = append(matches, scored{result: result, score: score})
				}
			}
			sort.SliceStable(matches, func(i, j int) bool {
				if matches[i].score != matches[j].score {
					return matches[i].score < matches[j].score
				}
				if matches[i].result.Dir != matches[j].result.Dir {
					return matches[i].result.Dir
				}
				return strings.ToLower(matches[i].result.Path) < strings.ToLower(matches[j].result.Path)
			})
			results = results[:0]
			for _, match := range matches {
				results = append(results, match.result)
			}
		case ByType:
			wantDir := filter.Value == "folder"
			results = keepResults(results, func(result Result) bool { return result.Dir == wantDir })
		case ByExtension:
			pattern := strings.ToLower(strings.TrimSpace(filter.Value))
			switch {
			case strings.HasPrefix(pattern, "."):
				pattern = "*" + pattern
			case !strings.ContainsAny(pattern, "*?["):
				pattern = "*." + strings.TrimPrefix(pattern, ".")
			}
			var matchErr error
			results = keepResults(results, func(result Result) bool {
				if result.Dir || matchErr != nil {
					return false
				}
				matched, err := path.Match(pattern, strings.ToLower(path.Base(result.Path)))
				if err != nil {
					matchErr = err
				}
				return matched
			})
			if matchErr != nil {
				return nil, fmt.Errorf("invalid extension pattern: %w", matchErr)
			}
		case ByContents:
			needle := []byte(filter.Value)
			matched := make([]Result, 0, len(results))
			for _, result := range results {
				if result.Dir {
					continue
				}
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				filename := filepath.Join(root, filepath.FromSlash(result.Path))
				ok, err := FileContains(ctx, filename, needle)
				if err != nil {
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					continue // unreadable files simply do not match
				}
				if ok {
					matched = append(matched, result)
				}
			}
			results = matched
		case ByGit:
			gitPaths, err := git.ChangedPaths(root, nil)
			if err != nil {
				return nil, fmt.Errorf("git: %w", err)
			}
			gitMap := make(map[string]bool, len(gitPaths))
			for _, gp := range gitPaths {
				gitMap[gp] = true
			}
			needle := strings.ToLower(strings.TrimSpace(filter.Value))
			results = keepResults(results, func(result Result) bool {
				if needle != "" && !strings.Contains(strings.ToLower(result.Path), needle) {
					return false
				}
				if gitMap[result.Path] {
					return true
				}
				if result.Dir {
					for gp := range gitMap {
						if strings.HasPrefix(gp, result.Path+"/") {
							return true
						}
					}
				}
				return false
			})
		}
	}
	return results, nil
}

func keepResults(results []Result, keep func(Result) bool) []Result {
	filtered := make([]Result, 0, len(results))
	for _, result := range results {
		if keep(result) {
			filtered = append(filtered, result)
		}
	}
	return filtered
}

// ScorePath preserves the existing basename ranking and additionally accepts
// consecutive path-segment prefixes: k/p/a matches kiosks/public_html/actions.
// A trailing slash scopes the match to a folder and everything below it.
func ScorePath(rel string, dir bool, query string) int {
	q := strings.ToLower(strings.TrimSpace(strings.ReplaceAll(query, `\`, "/")))
	folderScope := strings.HasSuffix(q, "/")
	q = strings.Trim(q, "/")
	if q == "" {
		return -1
	}
	dl := strings.ToLower(filepath.ToSlash(rel))
	base := path.Base(dl)
	if folderScope {
		return scoreFolderScope(dl, dir, q)
	}

	if strings.Contains(q, "/") {
		switch {
		case dl == q:
			return 0
		case strings.HasPrefix(dl, q+"/"):
			return 1
		case AbbreviatedPathMatch(dl, q):
			return 2
		case strings.Contains(dl, q):
			return 3
		default:
			return -1
		}
	}
	if !strings.Contains(dl, q) {
		return -1
	}
	switch {
	case base == q:
		return 0
	case strings.HasPrefix(base, q):
		return 1
	case strings.Contains("/"+dl+"/", "/"+q+"/"):
		return 2
	default:
		return 3
	}
}

func scoreFolderScope(candidate string, dir bool, query string) int {
	candidateParts := strings.Split(candidate, "/")
	queryParts := strings.Split(query, "/")
	for start := 0; start+len(queryParts) <= len(candidateParts); start++ {
		matched := true
		for i, part := range queryParts {
			if part == "" || !strings.HasPrefix(candidateParts[start+i], part) {
				matched = false
				break
			}
		}
		if !matched {
			continue
		}
		end := start + len(queryParts)
		if end == len(candidateParts) {
			if dir {
				return 0
			}
			continue
		}
		return 2
	}
	return -1
}

// AbbreviatedPathMatch reports whether the query's path segments are
// consecutive segment prefixes of the candidate.
func AbbreviatedPathMatch(candidate, query string) bool {
	candidateParts := strings.Split(candidate, "/")
	queryParts := strings.Split(query, "/")
	if len(queryParts) < 2 || len(queryParts) > len(candidateParts) {
		return false
	}
	for start := 0; start+len(queryParts) <= len(candidateParts); start++ {
		matched := true
		for i, part := range queryParts {
			if part == "" || !strings.HasPrefix(candidateParts[start+i], part) {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

// FileContains searches in bounded chunks and retains enough overlap to find
// text spanning a chunk boundary. It avoids loading large files into memory.
func FileContains(ctx context.Context, filename string, needle []byte) (bool, error) {
	if len(needle) == 0 {
		return true, nil
	}
	file, err := os.Open(filename)
	if err != nil {
		return false, err
	}
	defer file.Close()

	const chunkSize = 64 * 1024
	buffer := make([]byte, chunkSize)
	overlap := make([]byte, 0, len(needle)-1)
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		n, readErr := file.Read(buffer)
		if n > 0 {
			chunk := make([]byte, 0, len(overlap)+n)
			chunk = append(chunk, overlap...)
			chunk = append(chunk, buffer[:n]...)
			if bytes.Contains(chunk, needle) {
				return true, nil
			}
			keep := min(len(needle)-1, len(chunk))
			overlap = append(overlap[:0], chunk[len(chunk)-keep:]...)
		}
		if readErr != nil {
			if readErr == io.EOF {
				return false, nil
			}
			return false, readErr
		}
	}
}
