package app

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/chimerakang/alice-core/fleet"
)

func toolUseEvent(t *testing.T, tool string, input any) fleet.Event {
	t.Helper()
	payload, err := json.Marshal(map[string]any{"id": "x", "tool": tool, "input": input})
	if err != nil {
		t.Fatal(err)
	}
	return fleet.Event{Type: fleet.EventAgentToolUse, Payload: payload}
}

func TestFleetToolEditedFiles(t *testing.T) {
	checkout := t.TempDir()
	events := []fleet.Event{
		toolUseEvent(t, "Edit", map[string]any{"file_path": checkout + "/internal/app/fleet.go", "old_string": "a"}),
		toolUseEvent(t, "Write", map[string]any{"file_path": "docs/new file.md", "content": "x"}),
		toolUseEvent(t, "NotebookEdit", map[string]any{"notebook_path": checkout + "/nb/a.ipynb"}),
		// An input too long to store whole is kept as a clipped preview.
		toolUseEvent(t, "Write", map[string]any{"truncated": true, "bytes": 9000,
			"preview": `{"file_path":"` + checkout + `/big \"quoted\".txt","content":"aaaa`}),
		// Stored as a string holding JSON.
		toolUseEvent(t, "MultiEdit", `{"file_path":"`+checkout+`/multi.go","edits":[]}`),
		// Not edits, or not in the checkout.
		toolUseEvent(t, "Read", map[string]any{"file_path": checkout + "/README.md"}),
		toolUseEvent(t, "Bash", map[string]any{"command": "make proto-gen"}),
		toolUseEvent(t, "Edit", map[string]any{"file_path": "/etc/hosts"}),
		toolUseEvent(t, "Edit", map[string]any{"old_string": "no path"}),
		{Type: "status", Payload: json.RawMessage(`{"to":"running"}`)},
		{Type: fleet.EventAgentToolUse, Payload: json.RawMessage(`not json`)},
	}
	want := map[string]bool{
		"internal/app/fleet.go": true, "docs/new file.md": true, "nb/a.ipynb": true,
		`big "quoted".txt`: true, "multi.go": true,
	}
	if got := fleetToolEditedFiles(events, checkout+"/"); !reflect.DeepEqual(got, want) {
		t.Fatalf("edited = %v, want %v", got, want)
	}
}

const scopePatch = `diff --git a/internal/app/fleet.go b/internal/app/fleet.go
index 1..2 100644
--- a/internal/app/fleet.go
+++ b/internal/app/fleet.go
@@ -1 +1 @@
-old
+new
diff --git a/internal/app/CLAUDE.md b/internal/app/CLAUDE.md
index 1..2 100644
--- a/internal/app/CLAUDE.md
+++ b/internal/app/CLAUDE.md
@@ -1 +0,0 @@
-notes
diff --git a/old name.go b/new name.go
similarity index 100%
rename from old name.go
rename to new name.go
diff --git a/gen/go/a b/x.pb.go b/gen/go/a b/x.pb.go
index 1..2 100644
`

func TestFleetDiffFiles(t *testing.T) {
	got := fleetDiffFiles(fleet.TaskDiff{Patch: scopePatch, Untracked: []string{"docs/new file.md", "internal/app/fleet.go"}})
	want := []string{"internal/app/fleet.go", "internal/app/CLAUDE.md", "new name.go", "gen/go/a b/x.pb.go", "docs/new file.md"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("files = %q, want %q", got, want)
	}
}

func TestFleetUnattributedFiles(t *testing.T) {
	diff := fleet.TaskDiff{Patch: scopePatch, Untracked: []string{"docs/new file.md"}}
	edited := map[string]bool{"internal/app/fleet.go": true, "docs/new file.md": true}
	want := []string{"gen/go/a b/x.pb.go", "internal/app/CLAUDE.md", "new name.go"}
	if got := fleetUnattributedFiles(diff, edited); !reflect.DeepEqual(got, want) {
		t.Fatalf("unattributed = %q, want %q", got, want)
	}
	// With no file named by a tool call there is nothing to compare with.
	if got := fleetUnattributedFiles(diff, nil); got != nil {
		t.Fatalf("no edits: unattributed = %q, want none", got)
	}
	if got := fleetUnattributedFiles(fleet.TaskDiff{}, edited); got != nil {
		t.Fatalf("no diff: unattributed = %q, want none", got)
	}
}
