package app

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/chimerakang/alice-core/fleet"
)

// What the projects' kinds of verify command need inside the sandbox. They
// run for real, through the fleet's own Verifier, in a checkout made by the
// task. Slow and needs the network, so only on request:
//
//	FLEET_TOOLCHAIN_TESTS=1 go test ./internal/app -run TestContainedToolchains -v
//
// The results are recorded in docs/FLEET_CONTAINMENT.md. A case with wantFail
// documents a limit: it passes when the plain command is refused.
func TestContainedToolchains(t *testing.T) {
	if os.Getenv("FLEET_TOOLCHAIN_TESTS") == "" {
		t.Skip("set FLEET_TOOLCHAIN_TESTS=1")
	}
	const godot = "/Applications/Godot.app/Contents/MacOS/Godot"
	goFiles := map[string]string{
		"go.mod":     "module example.test/app\n\ngo 1.23\n\nrequire golang.org/x/text v0.21.0\n",
		"go.sum":     "golang.org/x/text v0.21.0 h1:zyQAAkrwaneQ066sspRyJaG9VNi/YJ1NfzcGB3hZ/qo=\ngolang.org/x/text v0.21.0/go.mod h1:4IBbMaMmOPCJ8SecivzSH54+73PCFmPWxNTLm+vZkEQ=\n",
		"a_test.go":  "package app\n\nimport (\n\t\"net/http\"\n\t\"net/http/httptest\"\n\t\"os\"\n\t\"testing\"\n\n\t\"golang.org/x/text/language\"\n)\n\nfunc TestA(t *testing.T) {\n\ts := httptest.NewServer(http.NotFoundHandler())\n\tdefer s.Close()\n\tif _, err := http.Get(s.URL); err != nil {\n\t\tt.Fatal(err)\n\t}\n\tif err := os.WriteFile(t.TempDir()+\"/x\", nil, 0o600); err != nil {\n\t\tt.Fatal(err)\n\t}\n\t_ = language.English\n}\n",
		".gitignore": "node_modules\n.venv\n.godot\ntest-results\n*.tsbuildinfo\n",
	}
	npmFiles := map[string]string{
		"package.json": `{"name":"app","version":"1.0.0","scripts":{"test":"node --test"},"dependencies":{"is-odd":"3.0.1"}}`,
		"a.test.js":    "const t=require('node:test');const a=require('node:assert');t('odd',()=>a(require('is-odd')(3)));",
		".gitignore":   "node_modules\n",
	}
	uvFiles := map[string]string{
		"pyproject.toml": "[project]\nname='app'\nversion='0.1.0'\nrequires-python='>=3.10'\ndependencies=[]\n[dependency-groups]\ndev=['pytest']\n",
		"test_a.py":      "def test_a(tmp_path):\n    (tmp_path / 'x').write_text('x')\n",
		".gitignore":     ".venv\n__pycache__\n.pytest_cache\n",
	}
	godotFiles := map[string]string{
		"project.godot": "config_version=5\n[application]\nconfig/name=\"fleet-containment-probe\"\n",
		"t.gd":          "extends SceneTree\nfunc _init():\n\tvar f := FileAccess.open(\"user://x.txt\", FileAccess.WRITE)\n\tif f == null:\n\t\tprint(\"user:// refused\")\n\t\tquit(3)\n\t\treturn\n\tprint(\"ok\")\n\tquit(0)\n",
		".gitignore":    ".godot\n*.uid\n",
	}
	playwrightFiles := map[string]string{
		"package.json":         `{"name":"app","version":"1.0.0","devDependencies":{"@playwright/test":"` + envOr("FLEET_PLAYWRIGHT_VERSION", "1.59.1") + `"}}`,
		"playwright.config.js": "module.exports={testDir:'.',use:{baseURL:'http://127.0.0.1:43117'},webServer:{command:'node s.js',port:43117}};",
		"s.js":                 "require('http').createServer((q,r)=>r.end('<title>hi</title>')).listen(43117,'127.0.0.1');",
		"a.spec.js":            "const {test,expect}=require('@playwright/test');test('t',async({page})=>{await page.goto('/');await expect(page).toHaveTitle('hi');});",
		".gitignore":           "node_modules\ntest-results\n",
	}
	for _, tc := range []struct {
		name, needs string
		files       map[string]string
		verify      []string
		wantFail    bool
	}{
		{"go", "go", goFiles, []string{"go build ./...", "go vet ./...", "go test ./..."}, false},
		{"npm", "npm", npmFiles, []string{"npm install --no-audit --no-fund", "npm test"}, false},
		{"uv", "uv", uvFiles, []string{"uv sync", "uv run pytest -q"}, false},
		{"claude-starts", "claude", nil, []string{"claude --version"}, false},
		{"godot-plain", godot, godotFiles, []string{godot + " --headless --path . --script t.gd"}, true},
		{"godot-home", godot, godotFiles, []string{`HOME="$TMPDIR" ` + godot + " --headless --path . --script t.gd"}, false},
		{"playwright", "npx", playwrightFiles, []string{"npm install --no-audit --no-fund", "npx playwright test"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := exec.LookPath(tc.needs); err != nil {
				t.Skipf("%s is not installed", tc.needs)
			}
			e := newAcceptEnv(t, `"true"`)
			useContainment(t, e.svc, FleetContainmentConfig{}, true)
			state := e.svc.Runner.Containment.StateRoot
			// Go's module cache is read-only, which t.TempDir cannot remove.
			t.Cleanup(func() { _ = exec.Command("chmod", "-R", "u+w", state).Run() })
			if _, err := e.svc.Commander.UpdateProject(context.Background(), fleetActor(42), e.project.ID, "test", func(p *fleet.Project) error {
				p.VerifyCommands = tc.verify
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			e.setIssue(1, "Build it")
			e.agentSays(nil, "Done.")
			script, err := os.ReadFile(e.agent)
			if err != nil {
				t.Fatal(err)
			}
			var writes strings.Builder
			for name, body := range tc.files {
				fmt.Fprintf(&writes, "cat > %s <<'FIXTURE'\n%s\nFIXTURE\n", name, strings.TrimSuffix(body, "\n"))
			}
			if err := os.WriteFile(e.agent, []byte(strings.Replace(string(script), "set -eu\n", "set -eu\n"+writes.String(), 1)), 0o700); err != nil {
				t.Fatal(err)
			}
			id := e.dispatch(1)
			e.run()
			code, out := e.call(http.MethodGet, "/api/fleet/tasks/"+id+"/verifications", "", false)
			if code != http.StatusOK {
				t.Fatalf("verifications: %d %v", code, out)
			}
			checks := list(t, out, "verifications")
			passed := len(checks) >= len(tc.verify)
			for _, c := range checks {
				ok, _ := c["passed"].(bool)
				passed = passed && ok
				t.Logf("%v: passed=%v\n%v", c["command"], ok, c["output_tail"])
			}
			if passed == tc.wantFail {
				t.Errorf("passed = %v, want %v", passed, !tc.wantFail)
			}
		})
	}
}

func envOr(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}
