package daemon

import (
	"cmp"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/context-labs/whip/internal/agentdef"
	"github.com/context-labs/whip/internal/protocol"
	"github.com/context-labs/whip/internal/rlm"
)

type (
	CompletionParams = protocol.CompletionParams
	CompletionResult = protocol.CompletionResult
)

type completionWalkLimits struct {
	maxScanned int
	maxFiles   int
	maxBytes   int
	timeout    time.Duration
}

var defaultCompletionWalkLimits = completionWalkLimits{
	maxScanned: 50000,
	maxFiles:   20000,
	maxBytes:   4 << 20,
	timeout:    2 * time.Second,
}

var completionIndex struct {
	sync.Mutex
	root      string
	files     []string
	truncated bool
	built     time.Time
}

func (s *Server) completeWorkspace(ctx context.Context, p CompletionParams) (CompletionResult, error) {
	maxLimit := 64
	if p.Kind == "skill" {
		maxLimit = maxSkillCompletionLimit
	}
	if p.RootID == "" || p.Limit < 1 || p.Limit > maxLimit || len(p.Prefix) > 4096 {
		return CompletionResult{}, errors.New("completion requires root, prefix up to 4096 bytes and limit 1..64 (1..1024 for skills)")
	}
	id := p.AgentID
	if id == "" {
		id = p.RootID
	}
	agent, err := s.daemon.store.LoadAgent(ctx, p.RootID, id)
	if err != nil {
		return CompletionResult{}, err
	}
	if p.Kind == "skill" {
		options, err := s.completionPromptOptions(ctx, agent)
		if err != nil {
			return CompletionResult{}, err
		}
		return completePromptSkills(ctx, options, p.Prefix, p.Limit)
	}
	return completeAt(ctx, agent.CWD, p)
}

func completeAt(ctx context.Context, root string, p CompletionParams) (CompletionResult, error) {
	result := CompletionResult{Candidates: []protocol.CompletionCandidate{}}
	add := func(text, description string) {
		if len(result.Candidates) >= p.Limit {
			result.Truncated = true
			return
		}
		result.Candidates = append(result.Candidates, protocol.CompletionCandidate{Text: text, Description: description})
	}
	switch p.Kind {
	case "skill":
		return completePromptSkills(ctx, agentdef.Coding().PromptOptions(rlm.PromptOptions{WorkingDirectory: root}), p.Prefix, p.Limit)
	case "mention":
		if mentionUsesDirectPath(p.Prefix) {
			return completePaths(ctx, root, p, true)
		}
		if strings.HasSuffix(p.Prefix, "/") || strings.HasSuffix(p.Prefix, `\`) {
			direct, err := completePaths(ctx, root, p, true)
			if err != nil || len(direct.Candidates) > 0 {
				return direct, err
			}
		}
		files, truncated, err := completionFileList(ctx, root)
		if err != nil {
			return result, err
		}
		result.Truncated = truncated
		query := strings.ToLower(strings.ReplaceAll(p.Prefix, `\`, "/"))
		type match struct {
			path string
			rank int
		}
		var matches []match
		for _, path := range files {
			if rank := completionRank(path, query); rank >= 0 {
				matches = append(matches, match{path: path, rank: rank})
			}
		}
		slices.SortFunc(matches, func(a, b match) int {
			return cmp.Or(
				cmp.Compare(a.rank, b.rank),
				cmp.Compare(strings.Count(a.path, "/"), strings.Count(b.path, "/")),
				cmp.Compare(len(a.path), len(b.path)),
				strings.Compare(a.path, b.path),
			)
		})
		for _, m := range matches {
			add("@"+m.path, "")
		}
	case "path":
		return completePaths(ctx, root, p, false)
	default:
		return result, errors.New("unsupported completion kind")
	}
	return result, nil
}

func completePaths(ctx context.Context, root string, p CompletionParams, mention bool) (CompletionResult, error) {
	result := CompletionResult{Candidates: []protocol.CompletionCandidate{}}
	prefix := p.Prefix
	absolute := filepath.IsAbs(prefix) || strings.HasPrefix(prefix, "~")
	if prefix == "~" || strings.HasPrefix(prefix, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return result, err
		}
		prefix = home + prefix[1:]
	}
	if !filepath.IsAbs(prefix) {
		prefix = filepath.Join(root, prefix)
	}
	// filepath.Join removes a final slash; preserve the user's request to list
	// the directory's children rather than its siblings.
	if p.Prefix == "" || strings.HasSuffix(p.Prefix, "/") {
		prefix += string(filepath.Separator)
	}
	directory, base := filepath.Split(prefix)
	file, err := os.Open(directory) //nolint:gosec // G304: completion intentionally lists user-selected directories without reading file contents
	if errors.Is(err, os.ErrNotExist) {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	defer func() { _ = file.Close() }()
	entries := []fs.DirEntry{}
	for len(entries) < 20000 {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		batch, err := file.ReadDir(128)
		entries = append(entries, batch...)
		if err == io.EOF {
			break
		}
		if err != nil {
			return result, err
		}
	}
	if len(entries) >= 20000 {
		result.Truncated = true
	}
	slices.SortFunc(entries, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	lowerBase := strings.ToLower(base)
	for _, entry := range entries {
		if lowerBase != "" && !strings.HasPrefix(strings.ToLower(entry.Name()), lowerBase) {
			continue
		}
		if len(result.Candidates) == p.Limit {
			result.Truncated = true
			break
		}
		text := filepath.Join(directory, entry.Name())
		if !absolute {
			if relative, err := filepath.Rel(root, text); err == nil {
				text = relative
			}
		}
		text = filepath.ToSlash(text)
		description := ""
		isDir := entry.IsDir()
		if entry.Type()&os.ModeSymlink != 0 {
			if info, err := os.Stat(filepath.Join(directory, entry.Name())); err == nil {
				isDir = info.IsDir()
			}
		}
		if isDir {
			text += "/"
			description = "dir"
		}
		if mention {
			text = "@" + text
		}
		result.Candidates = append(result.Candidates, protocol.CompletionCandidate{Text: text, Description: description})
	}
	return result, nil
}

// mentionUsesDirectPath reports whether an @ mention prefix asks for explicit
// filesystem browsing (empty, absolute, home-relative, or explicit ./ or ../)
// rather than workspace-wide fuzzy search.
func mentionUsesDirectPath(prefix string) bool {
	if prefix == "" || filepath.IsAbs(prefix) {
		return true
	}
	if strings.HasPrefix(prefix, "/") || strings.HasPrefix(prefix, `\`) {
		return true
	}
	if prefix == "~" || strings.HasPrefix(prefix, "~/") {
		return true
	}
	return prefix == "." || prefix == ".." ||
		strings.HasPrefix(prefix, "./") || strings.HasPrefix(prefix, "../") ||
		strings.HasPrefix(prefix, `.\`) || strings.HasPrefix(prefix, `..\`)
}

func completionFileList(ctx context.Context, root string) ([]string, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	root = filepath.Clean(root)
	completionIndex.Lock()
	if completionIndex.root == root && time.Since(completionIndex.built) < 2*time.Second {
		files, truncated := slices.Clone(completionIndex.files), completionIndex.truncated
		completionIndex.Unlock()
		return files, truncated, nil
	}
	completionIndex.Unlock()
	files, truncated, err := completionFileListWithLimits(ctx, root, defaultCompletionWalkLimits)
	if err != nil {
		return nil, false, err
	}
	completionIndex.Lock()
	completionIndex.root, completionIndex.files, completionIndex.truncated, completionIndex.built = root, files, truncated, time.Now()
	completionIndex.Unlock()
	return slices.Clone(files), truncated, nil
}

// completionFileListWithLimits walks root breadth-first with deterministic
// sibling ordering so shallower workspace files are indexed before deep
// subtrees can exhaust scan, file, byte, or time budgets.
func completionFileListWithLimits(ctx context.Context, root string, limits completionWalkLimits) ([]string, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	files := []string{}
	queue := []string{root}
	scanned, totalBytes := 0, 0
	truncated := false
	deadline := time.Now().Add(limits.timeout)
	for head := 0; head < len(queue) && !truncated; head++ {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		directory := queue[head]
		file, err := os.Open(directory) //nolint:gosec // G304: completion intentionally lists user-selected directories without reading file contents
		if err != nil {
			continue
		}
		var subdirs []string
		for !truncated {
			if err := ctx.Err(); err != nil {
				_ = file.Close()
				return nil, false, err
			}
			entries, readErr := file.ReadDir(128)
			for _, entry := range entries {
				scanned++
				if scanned > limits.maxScanned || len(files) >= limits.maxFiles || totalBytes > limits.maxBytes || time.Now().After(deadline) {
					truncated = true
					break
				}
				name := entry.Name()
				path := filepath.Join(directory, name)
				if entry.IsDir() {
					if !strings.HasPrefix(name, ".") && name != "vendor" && name != "node_modules" {
						subdirs = append(subdirs, path)
					}
				} else if relative, err := filepath.Rel(root, path); err == nil {
					slash := filepath.ToSlash(relative)
					files = append(files, slash)
					totalBytes += len(slash)
				}
			}
			if readErr != nil {
				break
			}
		}
		_ = file.Close()
		slices.Sort(subdirs)
		queue = append(queue, subdirs...)
	}
	slices.Sort(files)
	return files, truncated, nil
}

func completionRank(path, query string) int {
	lp := strings.ToLower(path)
	base := lp[strings.LastIndexByte(lp, '/')+1:]
	if lp == query || base == query {
		return 0
	}
	segmentSuffix := "/" + query
	if strings.HasSuffix(lp, segmentSuffix) {
		return 1
	}
	if strings.HasPrefix(base, query) {
		return 2
	}
	if strings.Contains(base, query) {
		return 3
	}
	if strings.HasPrefix(lp, query) || strings.Contains(lp, segmentSuffix) {
		return 4
	}
	if strings.Contains(lp, query) {
		return 5
	}
	if completionSubsequence(base, query) {
		return 6
	}
	if completionSubsequence(lp, query) {
		return 7
	}
	return -1
}

func completionSubsequence(value, query string) bool {
	for _, r := range query {
		index := strings.IndexRune(value, r)
		if index < 0 {
			return false
		}
		value = value[index+utf8.RuneLen(r):]
	}
	return true
}
