package app

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/chimerakang/alice-core/fleet"
)

// What a review session may read (issue #311): the task's checkout, and the
// directories the project's owner lists in the binding below. The CLI
// enforces it (see fleetReviewArgs); this file decides the list, and keeps
// a record of what a session asked for beyond it.

// FleetProjectBindingAIReviewReadPaths lists, comma separated, the absolute
// directories outside the checkout that the project's reviewer may read, for
// projects that share a format with another one. No binding allows none.
const FleetProjectBindingAIReviewReadPaths = "ai_review_read_paths"

const (
	maxFleetReviewRefusedReads = 50
	maxFleetReviewRefusedPath  = 500
)

// fleetReviewReadPathList is the project's list as configured.
func fleetReviewReadPathList(p fleet.Project) []string {
	return append([]string{}, splitBindingList(p.Bindings[FleetProjectBindingAIReviewReadPaths])...)
}

// fleetReviewReadPaths is the project's list, checked again for use: a
// directory that is gone, or that now leads elsewhere, is an error rather
// than a silently different scope.
func fleetReviewReadPaths(p fleet.Project) ([]string, error) {
	paths := fleetReviewReadPathList(p)
	for _, dir := range paths {
		resolved, err := fleetReviewResolveReadPath(dir)
		if err != nil {
			return nil, err
		}
		if resolved != dir {
			return nil, fmt.Errorf("review read path %q now resolves to %q; set the project's read_paths again", dir, resolved)
		}
	}
	return paths, nil
}

// fleetReviewResolveReadPath checks one directory for the list and returns
// it with symbolic links resolved. Directories that would undo the limit
// are refused: the file system root, the home directory or anything above
// it, and the hidden directories of the home, where tools keep logins.
func fleetReviewResolveReadPath(dir string) (string, error) {
	dir = strings.TrimSpace(dir)
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("review read path %q must be absolute", dir)
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", fmt.Errorf("review read path %q: %w", dir, err)
	}
	// The binding is a comma separated list.
	if strings.ContainsAny(resolved, ",\r\n") || strings.TrimSpace(resolved) != resolved {
		return "", fmt.Errorf("review read path %q must not hold commas, line breaks or outer spaces", resolved)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("review read path %q: %w", dir, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("review read path %q is not a directory", dir)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("review read path %q: %w", dir, err)
	}
	if home, err = filepath.EvalSymlinks(home); err != nil {
		return "", fmt.Errorf("review read path %q: %w", dir, err)
	}
	homeInfo, err := os.Stat(home)
	if err != nil {
		return "", fmt.Errorf("review read path %q: %w", dir, err)
	}
	// Compared as files, not names: the file system may ignore case.
	for up := home; ; up = filepath.Dir(up) {
		if st, err := os.Stat(up); err == nil && os.SameFile(st, info) {
			return "", fmt.Errorf("review read path %q is too wide: it holds the home directory", dir)
		}
		if up == filepath.Dir(up) {
			break
		}
	}
	for d := resolved; d != filepath.Dir(d); d = filepath.Dir(d) {
		if !strings.HasPrefix(filepath.Base(d), ".") {
			continue
		}
		if st, err := os.Stat(filepath.Dir(d)); err == nil && os.SameFile(st, homeInfo) {
			return "", fmt.Errorf("review read path %q is in a hidden directory of the home, where credentials are kept", dir)
		}
	}
	return resolved, nil
}

// fleetReviewInstructionNames and fleetReviewInstructionDirs are the files
// coding agents take instructions, permissions, hooks or tools from. The
// reviewer does not load them; a change to one is pointed out to it.
var (
	fleetReviewInstructionNames = []string{"claude.md", "claude.local.md", "agents.md", "agents.override.md", "gemini.md",
		"copilot-instructions.md", ".mcp.json", ".cursorrules"}
	fleetReviewInstructionDirs = []string{".claude", ".codex", ".cursor", ".agents", ".gemini"}
)

// fleetReviewInstructionFile reports whether a repository path is one.
func fleetReviewInstructionFile(p string) bool {
	p = strings.ToLower(p)
	for _, name := range fleetReviewInstructionNames {
		if path.Base(p) == name {
			return true
		}
	}
	for _, part := range strings.Split(path.Dir(p), "/") {
		for _, dir := range fleetReviewInstructionDirs {
			if part == dir {
				return true
			}
		}
	}
	return false
}

// fleetReviewRefusedRead is one read a session asked for and did not get.
type fleetReviewRefusedRead struct {
	Tool string `json:"tool"`
	Path string `json:"path"`
	// Outside tells a path beyond the readable directories from a protected
	// file within them.
	Outside bool `json:"outside"`
}

func fleetReviewOutsideCount(reads []fleetReviewRefusedRead) int {
	n := 0
	for _, r := range reads {
		if r.Outside {
			n++
		}
	}
	return n
}

// claudePermissionDenial is one entry of the CLI result's permission_denials.
type claudePermissionDenial struct {
	ToolName  string `json:"tool_name"`
	ToolInput struct {
		FilePath string `json:"file_path"`
		Path     string `json:"path"`
		Pattern  string `json:"pattern"`
	} `json:"tool_input"`
}

// fleetReviewRefusedReads turns the CLI's denials into the round's record,
// each path once per tool.
func fleetReviewRefusedReads(denials []claudePermissionDenial, dir string, readPaths []string) []fleetReviewRefusedRead {
	roots := append([]string{dir}, readPaths...)
	seen := map[fleetReviewRefusedRead]bool{}
	var out []fleetReviewRefusedRead
	for _, d := range denials {
		p := d.ToolInput.FilePath
		if p == "" {
			p = d.ToolInput.Path
		}
		if p == "" && d.ToolName == "Glob" {
			p = d.ToolInput.Pattern
		}
		if p == "" {
			p = "."
		}
		read := fleetReviewRefusedRead{Tool: d.ToolName, Path: p, Outside: fleetReviewOutside(p, dir, roots)}
		if len(read.Path) > maxFleetReviewRefusedPath {
			read.Path = strings.ToValidUTF8(read.Path[:maxFleetReviewRefusedPath], "")
		}
		if seen[read] {
			continue
		}
		seen[read] = true
		if out = append(out, read); len(out) == maxFleetReviewRefusedReads {
			break
		}
	}
	return out
}

// fleetReviewOutside reports whether p, relative to dir, leads outside every
// root once symbolic links are followed.
func fleetReviewOutside(p, dir string, roots []string) bool {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(home, p[1:])
		}
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(dir, p)
	}
	p = fleetReviewRealPath(p)
	for _, root := range roots {
		rel, err := filepath.Rel(fleetReviewRealPath(root), p)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, "../") {
			return false
		}
	}
	return true
}

// fleetReviewRealPath resolves the links of the part of p that exists.
func fleetReviewRealPath(p string) string {
	p = filepath.Clean(p)
	rest := ""
	for cur := p; ; cur = filepath.Dir(cur) {
		real, err := filepath.EvalSymlinks(cur)
		if err == nil {
			return filepath.Join(real, rest)
		}
		if cur == filepath.Dir(cur) || !errors.Is(err, os.ErrNotExist) {
			return p
		}
		rest = filepath.Join(filepath.Base(cur), rest)
	}
}
