package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func writeFixtureFiles(t *testing.T, root string, names ...string) {
	t.Helper()
	for _, name := range names {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func candidateTexts(result CompletionResult) []string {
	out := make([]string, len(result.Candidates))
	for i, c := range result.Candidates {
		out[i] = c.Text
	}
	return out
}

func completionFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, name := range []string{"docs/roadmap.md", "internal/tui/roadmap_notes.txt", "README.md", "cmd/whip/main.go", ".git/config", "vendor/pkg/mod.go"} {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestHostFileCompletionUsesWorkspaceAndRanksFuzzyMatches(t *testing.T) {
	root := completionFixture(t)
	for _, test := range []struct {
		prefix string
		count  int
		first  string
	}{
		{prefix: "roadmap", count: 2, first: "@docs/roadmap.md"},
		{prefix: "rdmp", count: 2, first: "@docs/roadmap.md"},
		{prefix: "main", count: 1, first: "@cmd/whip/main.go"},
		{prefix: "zzz", count: 0},
		{prefix: "docs/r", count: 1, first: "@docs/roadmap.md"},
	} {
		result, err := completeAt(t.Context(), root, CompletionParams{Kind: "mention", Prefix: test.prefix, Limit: 8})
		if err != nil || len(result.Candidates) != test.count {
			t.Fatalf("prefix=%s result=%+v err=%v", test.prefix, result, err)
		}
		if test.count > 0 && result.Candidates[0].Text != test.first {
			t.Fatalf("prefix=%s result=%+v", test.prefix, result)
		}
	}
	files, _, err := completionFileList(t.Context(), root)
	if err != nil || len(files) != 4 {
		t.Fatalf("hidden/vendor indexing=%v err=%v", files, err)
	}
}

func TestHostPathCompletionPreservesAbsoluteAndRelativePaths(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "alpha.txt"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "alphadir"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, absolute := range []bool{false, true} {
		prefix := "al"
		if absolute {
			prefix = filepath.Join(root, prefix)
		}
		result, err := completeAt(t.Context(), root, CompletionParams{Kind: "path", Prefix: prefix, Limit: 8})
		if err != nil || len(result.Candidates) != 2 {
			t.Fatalf("paths=%+v err=%v", result, err)
		}
		expected := "alphadir/"
		if absolute {
			expected = filepath.ToSlash(filepath.Join(root, "alphadir")) + "/"
		}
		if result.Candidates[1].Text != expected || result.Candidates[1].Description != "dir" {
			t.Fatal("directory completion lost slash or origin")
		}
	}
	result, err := completeAt(t.Context(), root, CompletionParams{Kind: "path", Prefix: "al", Limit: 1})
	if err != nil || len(result.Candidates) != 1 || !result.Truncated {
		t.Fatal("completion response was not explicitly bounded")
	}
}

func TestHostSkillCompletionUsesHostWorkspace(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	path := filepath.Join(root, ".agents", "skills", "go-style")
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "SKILL.md"), []byte("---\nname: go-style\ndescription: Go style guidance\n---\nUse Go."), 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := completeAt(t.Context(), root, CompletionParams{Kind: "skill", Prefix: "go", Limit: 8})
	if err != nil || len(result.Candidates) != 1 || result.Candidates[0].Text != "$go-style" || !strings.Contains(result.Candidates[0].Description, "Go style") {
		t.Fatalf("host skills=%+v err=%v", result, err)
	}
}

func TestHostCompletionCancellation(t *testing.T) {
	root := completionFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := completionFileList(ctx, root); err == nil {
		t.Fatal("cancelled file scan continued")
	}
}

func TestHostFileCompletionLargeTreeFuzzyPathSearch(t *testing.T) {
	root := t.TempDir()
	files := []string{
		"AGENTS.md",
		".golangci.yml",
		"apps/docs/AGENTS.md",
		"apps/mobile/AGENTS.md",
		"apps/web/AGENTS.md",
		"apps/web/.env.example",
		"apps/web/src/components/Button.tsx",
		"apps/web/src/routes/[id].tsx",
		"packages/web-ui/AGENTS.md",
		"services/web/src/AGENTS.md",
		"docs/old_agents_md_notes.txt",
		"a/deep/other_agents.md.bak",
		".git/HEAD",
		"node_modules/pkg/AGENTS.md",
		"vendor/pkg/AGENTS.md",
	}
	for i := range 20 {
		files = append(files,
			fmt.Sprintf("agents/%02d.go", i),
			fmt.Sprintf("services/billing/pkg%02d/handler.go", i),
			fmt.Sprintf("packages/core/mod%02d/index.ts", i),
		)
	}
	writeFixtureFiles(t, root, files...)

	for _, prefix := range []string{"web/AGENTS.md", `web\AGENTS.md`} {
		result, err := completeAt(t.Context(), root, CompletionParams{Kind: "mention", Prefix: prefix, Limit: 16})
		if err != nil {
			t.Fatalf("prefix=%q err=%v", prefix, err)
		}
		got := candidateTexts(result)
		if len(got) < 3 || got[0] != "@apps/web/AGENTS.md" {
			t.Fatalf("prefix=%q expected @apps/web/AGENTS.md first, got=%v", prefix, got)
		}
		for _, want := range []string{"@packages/web-ui/AGENTS.md", "@services/web/src/AGENTS.md"} {
			if !slices.Contains(got, want) {
				t.Fatalf("prefix=%q missing %s in %v", prefix, want, got)
			}
		}
		for _, forbidden := range []string{"@node_modules/pkg/AGENTS.md", "@vendor/pkg/AGENTS.md"} {
			if slices.Contains(got, forbidden) {
				t.Fatalf("prefix=%q unexpectedly included ignored path %s", prefix, forbidden)
			}
		}
	}

	exactAgents, err := completeAt(t.Context(), root, CompletionParams{Kind: "mention", Prefix: "AGENTS.md", Limit: 16})
	if err != nil {
		t.Fatalf("AGENTS.md err=%v", err)
	}
	gotExact := candidateTexts(exactAgents)
	wantTop := []string{
		"@AGENTS.md",
		"@apps/web/AGENTS.md",
		"@apps/docs/AGENTS.md",
		"@apps/mobile/AGENTS.md",
		"@packages/web-ui/AGENTS.md",
		"@services/web/src/AGENTS.md",
	}
	if len(gotExact) < len(wantTop)+1 || !slices.Equal(gotExact[:len(wantTop)], wantTop) {
		t.Fatalf("AGENTS.md top results=%v want prefix=%v", gotExact, wantTop)
	}
	if gotExact[len(wantTop)] != "@a/deep/other_agents.md.bak" {
		t.Fatalf("AGENTS.md expected non-exact match after exact basenames, got=%v", gotExact)
	}

	lowerAgents, err := completeAt(t.Context(), root, CompletionParams{Kind: "mention", Prefix: "agents.md", Limit: 16})
	if err != nil || !slices.Equal(candidateTexts(lowerAgents), gotExact) {
		t.Fatalf("case-insensitive AGENTS.md mismatch: %v vs %v err=%v", candidateTexts(lowerAgents), gotExact, err)
	}

	prefixAgents, err := completeAt(t.Context(), root, CompletionParams{Kind: "mention", Prefix: "agents", Limit: 16})
	if err != nil {
		t.Fatalf("agents prefix err=%v", err)
	}
	gotPrefix := candidateTexts(prefixAgents)
	if len(gotPrefix) < len(wantTop) || !slices.Equal(gotPrefix[:len(wantTop)], wantTop) {
		t.Fatalf("basename prefix should outrank directory prefix: got=%v", gotPrefix)
	}

	appsAgents, err := completeAt(t.Context(), root, CompletionParams{Kind: "mention", Prefix: "apps/AGENTS.md", Limit: 16})
	if err != nil {
		t.Fatalf("apps/AGENTS.md err=%v", err)
	}
	gotApps := candidateTexts(appsAgents)
	for _, want := range []string{"@apps/docs/AGENTS.md", "@apps/mobile/AGENTS.md", "@apps/web/AGENTS.md"} {
		if !slices.Contains(gotApps, want) {
			t.Fatalf("apps/AGENTS.md missing %s in %v", want, gotApps)
		}
	}

	webBtn, err := completeAt(t.Context(), root, CompletionParams{Kind: "mention", Prefix: "web/btn", Limit: 8})
	if err != nil || !slices.Contains(candidateTexts(webBtn), "@apps/web/src/components/Button.tsx") {
		t.Fatalf("web/btn got=%v err=%v", candidateTexts(webBtn), err)
	}

	for _, tc := range []struct {
		prefix string
		want   string
	}{
		{prefix: ".env.example", want: "@apps/web/.env.example"},
		{prefix: ".golangci.yml", want: "@.golangci.yml"},
	} {
		res, err := completeAt(t.Context(), root, CompletionParams{Kind: "mention", Prefix: tc.prefix, Limit: 8})
		if err != nil || len(res.Candidates) == 0 || res.Candidates[0].Text != tc.want {
			t.Fatalf("dotfile prefix=%q got=%+v err=%v", tc.prefix, res, err)
		}
	}

	// Trailing slash browses an existing top-level directory directly, and falls
	// back to workspace fuzzy search when no top-level directory matches.
	directDocs, err := completeAt(t.Context(), root, CompletionParams{Kind: "mention", Prefix: "docs/", Limit: 8})
	if err != nil || !slices.Equal(candidateTexts(directDocs), []string{"@docs/old_agents_md_notes.txt"}) {
		t.Fatalf("docs/ direct browse got=%+v err=%v", directDocs, err)
	}
	fallbackWeb, err := completeAt(t.Context(), root, CompletionParams{Kind: "mention", Prefix: "web/", Limit: 16})
	if err != nil || !slices.Contains(candidateTexts(fallbackWeb), "@apps/web/AGENTS.md") {
		t.Fatalf("web/ fallback fuzzy search got=%+v err=%v", fallbackWeb, err)
	}

	// Explicit relative/empty prefixes remain direct filesystem browsing.
	directRoot, err := completeAt(t.Context(), root, CompletionParams{Kind: "mention", Prefix: "./apps/", Limit: 8})
	if err != nil || !slices.Contains(candidateTexts(directRoot), "@apps/web/") {
		t.Fatalf("./apps/ direct browse got=%+v err=%v", directRoot, err)
	}

	bounded, err := completeAt(t.Context(), root, CompletionParams{Kind: "mention", Prefix: "AGENTS.md", Limit: 2})
	if err != nil || len(bounded.Candidates) != 2 || !bounded.Truncated {
		t.Fatalf("expected truncated mention result, got=%+v err=%v", bounded, err)
	}
}

func TestHostPathCompletionCaseInsensitiveAndGlobMetaChars(t *testing.T) {
	root := t.TempDir()
	writeFixtureFiles(t, root, "README.md", "[id].tsx", "[slug].tsx")

	res, err := completeAt(t.Context(), root, CompletionParams{Kind: "path", Prefix: "read", Limit: 8})
	if err != nil || !slices.Equal(candidateTexts(res), []string{"README.md"}) {
		t.Fatalf("case-insensitive path completion got=%+v err=%v", res, err)
	}

	bracket, err := completeAt(t.Context(), root, CompletionParams{Kind: "path", Prefix: "[id", Limit: 8})
	if err != nil || !slices.Equal(candidateTexts(bracket), []string{"[id].tsx"}) {
		t.Fatalf("bracket filename completion got=%+v err=%v", bracket, err)
	}
}

func TestCompletionFileListBreadthFirstUnderLimits(t *testing.T) {
	root := t.TempDir()
	names := []string{
		"AGENTS.md",
		"apps/web/AGENTS.md",
		"packages/ui/AGENTS.md",
	}
	// Deep subtree sorts alphabetically ahead of apps/ and packages/.
	deepDir := "aaa_bulk"
	for level := range 6 {
		deepDir = filepath.Join(deepDir, fmt.Sprintf("d%d", level))
		for i := range 25 {
			names = append(names, filepath.Join(deepDir, fmt.Sprintf("file_%02d.txt", i)))
		}
	}
	writeFixtureFiles(t, root, names...)

	files, truncated, err := completionFileListWithLimits(t.Context(), root, completionWalkLimits{
		maxScanned: 200,
		maxFiles:   40,
		maxBytes:   1 << 20,
		timeout:    2 * time.Second,
	})
	if err != nil {
		t.Fatalf("bfs walk err=%v", err)
	}
	if !truncated {
		t.Fatalf("expected truncated walk on large fixture, indexed %d files", len(files))
	}
	for _, want := range []string{"AGENTS.md", "apps/web/AGENTS.md", "packages/ui/AGENTS.md"} {
		if !slices.Contains(files, want) {
			t.Fatalf("BFS walk dropped shallow file %s under limit; got=%v", want, files)
		}
	}

	_, byteTruncated, err := completionFileListWithLimits(t.Context(), root, completionWalkLimits{
		maxScanned: 50000,
		maxFiles:   20000,
		maxBytes:   16,
		timeout:    2 * time.Second,
	})
	if err != nil || !byteTruncated {
		t.Fatalf("expected byte-budget truncation, truncated=%v err=%v", byteTruncated, err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := completionFileListWithLimits(ctx, root, defaultCompletionWalkLimits); err == nil {
		t.Fatal("cancelled completionFileListWithLimits continued")
	}

	// Cache returns an isolated clone so caller mutation cannot corrupt cached entries.
	first, _, err := completionFileList(t.Context(), root)
	if err != nil || len(first) == 0 {
		t.Fatalf("first completionFileList=%d err=%v", len(first), err)
	}
	saved := first[0]
	first[0] = "mutated"
	second, _, err := completionFileList(t.Context(), root+string(filepath.Separator))
	if err != nil || len(second) == 0 || second[0] != saved {
		t.Fatalf("cached completionFileList leaked mutation: got=%q want=%q err=%v", second[0], saved, err)
	}
}

func TestCompletionRankAndHelpers(t *testing.T) {
	for _, tc := range []struct {
		path  string
		query string
		want  int
	}{
		{path: "AGENTS.md", query: "agents.md", want: 0},
		{path: "apps/web/AGENTS.md", query: "agents.md", want: 0},
		{path: "apps/web/AGENTS.md", query: "web/agents.md", want: 1},
		{path: "apps/web/AGENTS.md", query: "agents", want: 2},
		{path: "apps/web/my_agents.md", query: "agents", want: 3},
		{path: "docs/roadmap.md", query: "docs/r", want: 4},
		{path: "apps/docs/roadmap.md", query: "docs/r", want: 4},
		{path: "myweb/AGENTS.md", query: "web/agents.md", want: 5},
		{path: "docs/roadmap.md", query: "rdmp", want: 6},
		{path: "packages/web-ui/AGENTS.md", query: "web/agents.md", want: 7},
		{path: "docs/笔记-测试.md", query: "笔测", want: 6},
		{path: "docs/roadmap.md", query: "zzz", want: -1},
	} {
		if got := completionRank(tc.path, tc.query); got != tc.want {
			t.Fatalf("completionRank(%q, %q)=%d want %d", tc.path, tc.query, got, tc.want)
		}
	}

	for _, tc := range []struct {
		prefix string
		direct bool
	}{
		{prefix: "", direct: true},
		{prefix: "/etc/hosts", direct: true},
		{prefix: `\windows\system32`, direct: true},
		{prefix: "~", direct: true},
		{prefix: "~/docs", direct: true},
		{prefix: ".", direct: true},
		{prefix: "..", direct: true},
		{prefix: "./docs", direct: true},
		{prefix: "../docs", direct: true},
		{prefix: `.\docs`, direct: true},
		{prefix: `..\docs`, direct: true},
		{prefix: "web/AGENTS.md", direct: false},
		{prefix: ".golangci.yml", direct: false},
		{prefix: "docs/", direct: false},
	} {
		if got := mentionUsesDirectPath(tc.prefix); got != tc.direct {
			t.Fatalf("mentionUsesDirectPath(%q)=%v want %v", tc.prefix, got, tc.direct)
		}
	}

	root := t.TempDir()
	if _, err := completeAt(t.Context(), root, CompletionParams{Kind: "unknown", Prefix: "a", Limit: 4}); err == nil {
		t.Fatal("unsupported completion kind succeeded")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := completeAt(ctx, root, CompletionParams{Kind: "mention", Prefix: "agents", Limit: 4}); err == nil {
		t.Fatal("cancelled mention completion succeeded")
	}
}
