package app

import (
	"context"
	"encoding/json"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/chimerakang/alice-core/fleet"
)

// fleetEditTools are the agent tools that change a file they name.
var fleetEditTools = map[string]bool{"Edit": true, "Write": true, "MultiEdit": true, "NotebookEdit": true}

// fleetToolPathPattern finds the file a tool call names. The stored input
// may be cut short and so not parse as JSON; the path comes first and
// survives the cut.
var fleetToolPathPattern = regexp.MustCompile(`"(?:file_path|notebook_path)"\s*:\s*("(?:[^"\\]|\\.)*")`)

// fleetToolEditedFiles returns the files the agent's file-editing tool calls
// named, relative to the task's checkout. Paths outside it are left out.
func fleetToolEditedFiles(events []fleet.Event, checkout string) map[string]bool {
	roots := []string{}
	if checkout = strings.TrimRight(strings.TrimSpace(checkout), string(filepath.Separator)); checkout != "" {
		roots = append(roots, checkout)
		if resolved, err := filepath.EvalSymlinks(checkout); err == nil && resolved != checkout {
			roots = append(roots, resolved)
		}
	}
	edited := map[string]bool{}
	for _, ev := range events {
		if ev.Type != fleet.EventAgentToolUse {
			continue
		}
		var payload struct {
			Tool  string          `json:"tool"`
			Input json.RawMessage `json:"input"`
		}
		if json.Unmarshal(ev.Payload, &payload) != nil || !fleetEditTools[payload.Tool] {
			continue
		}
		input := string(payload.Input)
		// The input is stored as JSON, as a string holding JSON, or, when it
		// was too long, as the start of it under "preview".
		var text string
		var clipped struct {
			Preview string `json:"preview"`
		}
		if json.Unmarshal(payload.Input, &text) == nil {
			input = text
		} else if json.Unmarshal(payload.Input, &clipped) == nil && clipped.Preview != "" {
			input = clipped.Preview
		}
		m := fleetToolPathPattern.FindStringSubmatch(input)
		if m == nil {
			continue
		}
		var file string
		if json.Unmarshal([]byte(m[1]), &file) != nil || strings.TrimSpace(file) == "" {
			continue
		}
		file = filepath.Clean(file)
		if filepath.IsAbs(file) {
			rel := ""
			for _, root := range roots {
				if strings.HasPrefix(file, root+string(filepath.Separator)) {
					rel = strings.TrimPrefix(file, root+string(filepath.Separator))
					break
				}
			}
			if rel == "" {
				continue
			}
			file = rel
		}
		edited[filepath.ToSlash(file)] = true
	}
	return edited
}

// fleetDiffFiles returns the files a diff changes: those in the patch and
// the untracked ones.
func fleetDiffFiles(diff fleet.TaskDiff) []string {
	seen := map[string]bool{}
	var files []string
	add := func(file string) {
		if file = strings.Trim(strings.TrimSpace(file), `"`); file != "" && !seen[file] {
			seen[file] = true
			files = append(files, file)
		}
	}
	for _, line := range strings.Split(diff.Patch, "\n") {
		rest, ok := strings.CutPrefix(line, "diff --git a/")
		if !ok {
			continue
		}
		// "X b/X" for a file that kept its name; otherwise "old b/new".
		if half := (len(rest) - len(" b/")) / 2; half > 0 && rest == rest[:half]+" b/"+rest[:half] {
			add(rest[:half])
		} else if i := strings.LastIndex(rest, " b/"); i >= 0 {
			add(rest[i+len(" b/"):])
		}
	}
	for _, file := range diff.Untracked {
		add(file)
	}
	return files
}

// fleetUnattributedFiles lists the changed files that no file-editing tool
// call of the agent named: a hint that something else changed them (a
// command, a generator, a hook). It reports nothing when the tool calls
// named no file at all, since then every file would be listed.
func fleetUnattributedFiles(diff fleet.TaskDiff, edited map[string]bool) []string {
	if len(edited) == 0 {
		return nil
	}
	var out []string
	for _, file := range fleetDiffFiles(diff) {
		if !edited[file] {
			out = append(out, file)
		}
	}
	sort.Strings(out)
	return out
}

// unattributedFiles is fleetUnattributedFiles for a stored task.
func (f *FleetService) unattributedFiles(ctx context.Context, taskID string, diff fleet.TaskDiff) []string {
	task, err := f.Store.GetTask(ctx, taskID)
	if err != nil || task.Shape != fleet.ShapeShip {
		return nil
	}
	events, err := f.Store.ListEvents(ctx, taskID, 0, 0)
	if err != nil {
		return nil
	}
	return fleetUnattributedFiles(diff, fleetToolEditedFiles(events, task.WorktreePath))
}
