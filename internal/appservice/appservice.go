// Package appservice holds the reusable orchestration behind the TUI:
// download/upload item building, secret-prompt resolution and caching,
// task-flow wiring, and the review ignore action. It has no terminal or
// Bubble Tea dependencies so a future net/http tier can call it directly.
// The TUI call sites in cmd/preflight delegate to these functions.
package appservice

import (
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"

	"preflight/internal/config"
	"preflight/internal/domain"
	ignoreengine "preflight/internal/ignore"
	"preflight/internal/localbrowser"
	"preflight/internal/remote"
	"preflight/internal/remote/sftpclient"
	"preflight/internal/remotebrowser"
	"preflight/internal/syncer"
	"preflight/internal/taskrun"
)

// BuildDownloadItems converts the selected download roots into download
// items. A marked folder is walked recursively (ignore-free) with every
// file keeping its relative path below the root; a marked file becomes a
// single item. Progress reports the walk stage. A canceled ctx aborts the
// walk with ctx.Err().
func BuildDownloadItems(ctx context.Context, client domain.RemoteClient, roots []remotebrowser.DownloadRoot, destBase string, onProgress func(stage string, done, total int)) ([]*domain.SyncFileItem, error) {
	var items []*domain.SyncFileItem
	done := 0
	progress := func() {
		done++
		if onProgress != nil {
			onProgress("walking remote files", done, len(roots))
		}
	}
	for _, root := range roots {
		localBase := root.LocalPath
		if localBase == "" {
			// Unmapped: preserve the absolute remote path under the picked
			// destination base (minus the leading slash).
			localBase = filepath.Join(destBase, filepath.FromSlash(strings.TrimPrefix(root.RemotePath, "/")))
		}
		meta, err := client.Stat(root.RemotePath)
		if err != nil {
			return nil, fmt.Errorf("stat %s: %w", root.RemotePath, err)
		}
		if meta.Mode.IsDir() {
			if err := syncer.WalkRemote(ctx, client, root.RemotePath, func(remotePath string, fileMeta *domain.FileMeta) {
				rel := strings.TrimPrefix(remotePath, root.RemotePath)
				localPath := filepath.Join(localBase, filepath.FromSlash(strings.TrimPrefix(rel, "/")))
				items = append(items, &domain.SyncFileItem{
					RelativePath: remotePath,
					RemotePath:   remotePath,
					LocalPath:    localPath,
					RemoteStat:   fileMeta,
					Action:       domain.ActionDownload,
					DiffDetails:  &domain.DiffResult{Summary: "→ " + localPath},
				})
			}); err != nil {
				return nil, err
			}
		} else {
			items = append(items, &domain.SyncFileItem{
				RelativePath: root.RemotePath,
				RemotePath:   root.RemotePath,
				LocalPath:    localBase,
				RemoteStat:   meta,
				Action:       domain.ActionDownload,
				DiffDetails:  &domain.DiffResult{Summary: "→ " + localBase},
			})
		}
		progress()
	}
	return items, nil
}

// BuildUploadItems converts the selected upload roots into upload items.
// A marked folder is walked recursively (gitignore-free, exclusions
// applied only when filterOn) with every file keeping its relative path
// below the root; a marked file becomes a single item. A picked root
// that itself matches an exclusion pattern is skipped outright (the
// root-match rule), regardless of the toggle. Progress reports the walk
// stage. A canceled ctx aborts the walk with ctx.Err().
func BuildUploadItems(ctx context.Context, localRoot string, mappings []config.PathMapping, roots []localbrowser.UploadRoot, destBase string, filterOn bool, ignores *ignoreengine.Engine, onProgress func(stage string, done, total int)) ([]*domain.SyncFileItem, error) {
	var items []*domain.SyncFileItem
	done := 0
	progress := func() {
		done++
		if onProgress != nil {
			onProgress("walking local files", done, len(roots))
		}
	}
	for _, root := range roots {
		projectRel, err := filepath.Rel(localRoot, root.LocalPath)
		if err != nil {
			return nil, fmt.Errorf("rel %s: %w", root.LocalPath, err)
		}
		projectRel = filepath.ToSlash(projectRel)
		if ignores != nil && ignores.RootIgnored(projectRel, true) {
			if onProgress != nil {
				onProgress("skipped "+root.LocalPath+" (matches an exclusion)", done+1, len(roots))
			}
			progress()
			continue
		}
		info, err := os.Stat(root.LocalPath)
		if err != nil {
			return nil, fmt.Errorf("stat %s: %w", root.LocalPath, err)
		}
		remoteBase := root.RemotePath
		if remoteBase == "" {
			// Unmapped: preserve the project-relative path under the
			// picked destination base.
			remoteBase = path.Join(destBase, projectRel)
		}
		if info.IsDir() {
			ignored := func(abs, walkRel string, isDir bool) bool {
				if !filterOn || ignores == nil {
					return false
				}
				rel, err := filepath.Rel(localRoot, abs)
				if err != nil {
					return false
				}
				return ignores.Ignored(filepath.ToSlash(rel), walkRel, isDir)
			}
			if err := syncer.WalkLocal(ctx, root.LocalPath, ignored, func(localPath string, meta *domain.FileMeta) {
				walkRel, _ := filepath.Rel(root.LocalPath, localPath)
				remote := path.Join(remoteBase, filepath.ToSlash(walkRel))
				items = append(items, &domain.SyncFileItem{
					RelativePath: localPath,
					LocalPath:    localPath,
					RemotePath:   remote,
					LocalStat:    meta,
					Action:       domain.ActionUpload,
					DiffDetails:  &domain.DiffResult{Summary: "→ " + remote},
				})
			}); err != nil {
				return nil, err
			}
		} else {
			remote := remoteBase
			if root.RemotePath == "" {
				// Unmapped single file: lands directly under the base.
				remote = path.Join(destBase, filepath.Base(root.LocalPath))
			}
			items = append(items, &domain.SyncFileItem{
				RelativePath: root.LocalPath,
				LocalPath:    root.LocalPath,
				RemotePath:   remote,
				LocalStat:    &domain.FileMeta{Size: info.Size(), ModTime: info.ModTime(), Mode: info.Mode(), Exists: true},
				Action:       domain.ActionUpload,
				DiffDetails:  &domain.DiffResult{Summary: "→ " + remote},
			})
		}
		progress()
	}
	return items, nil
}

// PromptFor returns a SecretPrompt that first tries the secrets file
// (per-account password/passphrase), then the account's password_env
// variable, then falls back to the caller's interactive prompt.
func PromptFor(account config.Account, secrets *config.Secrets, prompt remote.SecretPrompt) remote.SecretPrompt {
	return func(label string) (string, error) {
		if secrets != nil {
			if stored, ok := secrets.Accounts[account.ID]; ok {
				if value, ok := stored.Lookup(label); ok {
					return value, nil
				}
			}
		}
		// The become password has its own env var on the become block; the
		// auth env var must never answer a su prompt.
		if strings.Contains(strings.ToLower(label), config.SecretLabelBecome) {
			if account.Become.PasswordEnv != "" {
				if value := os.Getenv(account.Become.PasswordEnv); value != "" {
					return value, nil
				}
			}
			return prompt(label)
		}
		if account.Auth.PasswordEnv != "" {
			if value := os.Getenv(account.Auth.PasswordEnv); value != "" {
				return value, nil
			}
		}
		return prompt(label)
	}
}

// CachedPrompt wraps a SecretPrompt so each label is resolved once and
// reused — otherwise every parallel connection would prompt again.
// Values are cached per prompt instance (per account per job at the call
// sites); empty answers are not cached so a retry can prompt again.
func CachedPrompt(next remote.SecretPrompt) remote.SecretPrompt {
	var mu sync.Mutex
	cache := map[string]string{}
	return func(label string) (string, error) {
		mu.Lock()
		if v, ok := cache[label]; ok {
			mu.Unlock()
			return v, nil
		}
		mu.Unlock()
		v, err := next(label)
		if err != nil {
			return "", err
		}
		if v != "" {
			mu.Lock()
			cache[label] = v
			mu.Unlock()
		}
		return v, nil
	}
}

// RunTaskFlow executes a saved task, streaming step headers and command
// output to out. Connections open lazily per account through the same
// secret prompt as sync flows (cached per account per job). A canceled
// ctx stops the run; open connections are closed so the run cannot hang.
// trust wires host-key approval for SFTP clients (nil keeps verification
// fail-closed); terminal callers pass their trust prompt.
func RunTaskFlow(ctx context.Context, cfg *config.Config, secrets *config.Secrets, task config.Task, out io.Writer, prompt func(label string) (string, error), trust sftpclient.HostKeyPrompt) error {
	lookup := func(id string) (config.Account, error) {
		account, err := cfg.Account(id)
		if err != nil {
			return config.Account{}, err
		}
		return *account, nil
	}
	connect := func(account config.Account) (domain.RemoteClient, error) {
		fmt.Fprintf(out, "Connecting to %s...\n", account.Name)
		secretPrompt := CachedPrompt(PromptFor(account, secrets, prompt))
		client, err := remote.NewClient(account, secretPrompt)
		if err != nil {
			return nil, err
		}
		if sc, ok := client.(*sftpclient.Client); ok {
			sc.HostKeyPrompt = trust
		}
		if err := client.Connect(); err != nil {
			return nil, err
		}
		return client, nil
	}
	_, err := taskrun.Run(ctx, task, lookup, connect, out)
	return err
}

// ApplyIgnore appends the file's project-relative path to the project
// exclusions, persists config.yaml, and teaches the running ignore
// engine so rescanning skips it too. It backs the review TUI's [I]gnore
// key.
func ApplyIgnore(cfg *config.Config, configPath string, project *config.Project, ignores *ignoreengine.Engine, projectPath string) error {
	pattern := strings.ReplaceAll(projectPath, "\\", "/")
	for _, ex := range project.Exclusions {
		if ex == pattern {
			return nil
		}
	}
	project.Exclusions = append(project.Exclusions, pattern)
	if err := cfg.Save(configPath); err != nil {
		return err
	}
	ignores.Add(pattern)
	return nil
}
