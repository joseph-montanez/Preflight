package local

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"preflight/internal/domain"
	ignoreengine "preflight/internal/ignore"
)

func Scan(ctx context.Context, projectRoot, scope string, ignores *ignoreengine.Engine) (map[string]*domain.FileMeta, error) {
	return ScanProgress(ctx, projectRoot, scope, ignores, nil)
}

// ScanProgress is Scan with an optional per-file callback for progress
// reporting. A scope may be a folder (scanned recursively, files keyed
// by their path below the scope) or a single file (reported under the
// empty name, so the planner resolves the scope path itself). A canceled
// ctx aborts the walk with ctx.Err().
func ScanProgress(ctx context.Context, projectRoot, scope string, ignores *ignoreengine.Engine, onFile func()) (map[string]*domain.FileMeta, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	scope = filepath.Clean(scope)
	if scope == "." {
		scope = ""
	}
	scopeRoot := filepath.Join(projectRoot, scope)
	files := make(map[string]*domain.FileMeta)
	if info, err := os.Stat(scopeRoot); err == nil && !info.IsDir() {
		// Single-file scope: report it under the empty name so the planner
		// resolves the scope path itself. Root-match exclusion semantics
		// apply, mirroring the local upload browser's picked-root rule.
		projectRel, relErr := filepath.Rel(projectRoot, scopeRoot)
		if relErr != nil {
			return nil, relErr
		}
		if ignores != nil && ignores.RootIgnored(filepath.ToSlash(projectRel), false) {
			return files, nil
		}
		files[""] = &domain.FileMeta{
			Size:    info.Size(),
			ModTime: info.ModTime(),
			Mode:    info.Mode(),
			Exists:  true,
		}
		if onFile != nil {
			onFile()
		}
		return files, nil
	} else if os.IsNotExist(err) {
		// The scope path does not exist locally (e.g. a deleted file from git status,
		// or a remote-only file). Return an empty files map so the planner can pair
		// it with remote files for download or deletion.
		projectRel, relErr := filepath.Rel(projectRoot, scopeRoot)
		if relErr != nil {
			return nil, relErr
		}
		if ignores != nil && ignores.RootIgnored(filepath.ToSlash(projectRel), false) {
			return files, nil
		}
		return files, nil
	}
	err := filepath.WalkDir(scopeRoot, func(fullPath string, entry fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			return walkErr
		}
		scopedRel, err := filepath.Rel(scopeRoot, fullPath)
		if err != nil {
			return err
		}
		projectRel, err := filepath.Rel(projectRoot, fullPath)
		if err != nil {
			return err
		}
		if scopedRel == "." {
			return nil
		}
		if ignores != nil && ignores.Ignored(projectRel, scopedRel, entry.IsDir()) {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		files[filepath.ToSlash(scopedRel)] = &domain.FileMeta{
			Size:    info.Size(),
			ModTime: info.ModTime(),
			Mode:    info.Mode(),
			Exists:  true,
		}
		if onFile != nil {
			onFile()
		}
		return nil
	})
	if err != nil && strings.Contains(err.Error(), "no such file or directory") {
		return files, err
	}
	return files, err
}
