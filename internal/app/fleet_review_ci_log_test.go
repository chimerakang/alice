package app

import "testing"

func TestFleetCITestRan(t *testing.T) {
	const ts = "2027-01-02T01:00:00.1234567Z "
	echoed := ts + "##[group]Run go test -run TestSwift ./...\n" +
		ts + "\x1b[36;1mgo test -run TestSwift ./...\x1b[0m\n"
	for _, c := range []struct {
		name, test, log string
		want            bool
	}{
		// The three misreadings.
		{"command only", "TestSwift", echoed + ts + "##[endgroup]\n" + ts + "testing: warning: no tests to run\n" + ts + "ok  \tpkg\t0.1s [no tests to run]", false},
		{"command without endgroup", "TestSwift", "##[group]Run go test -run TestSwift ./...\ngo test -run TestSwift ./...\ntesting: warning: no tests to run\nok  \tpkg\t0.1s [no tests to run]", false},
		{"grep hit", "TestSwift", "internal/x_test.go:12:func TestSwift(t *testing.T) {", false},
		{"source listing", "TestSwift", "func TestSwift(t *testing.T) {\n\tt.Log(\"--- PASS: TestSwift (0.1s)\")\ninternal/x_test.go", false},
		{"failed, job green", "TestSwift", "--- FAIL: TestSwift (0.1s)", false},
		// A result printed by the command echo is not output.
		{"echoed result", "TestSwift", "##[group]Run cat <<'EOF'\n--- PASS: TestSwift (0.1s)\n##[endgroup]", false},
		{"echoed in colour", "TestSwift", ts + "\x1b[36;1mPASS TestSwift\x1b[0m", false},

		{"go pass", "TestSwift", echoed + ts + "##[endgroup]\n" + ts + "=== RUN   TestSwift\n" + ts + "--- PASS: TestSwift (0.10s)\r", true},
		{"go subtest", "TestSwift/a", "    --- PASS: TestSwift/a (0.00s)", true},
		{"only a subtest passed", "TestSwift", "    --- PASS: TestSwift/a (0.00s)", false},
		{"longer name", "TestSwift", "--- PASS: TestSwiftly (0.10s)", false},
		{"go skip", "TestSwift", "=== RUN TestSwift\n--- SKIP: TestSwift (0.00s)", false},
		{"skipped subtest", "TestSwift", "--- PASS: TestSwift (0.1s)\n    --- SKIP: TestSwift/a (0.00s)", false},
		{"pass and fail", "TestSwift", "--- PASS: TestSwift (0.1s)\n--- FAIL: TestSwift (0.1s)", false},
		{"go without -v", "TestSwift", "ok  \tpkg\t0.1s", false},
		{"empty", "TestSwift", "", false},

		{"pytest", "test_a", "tests/test_x.py::test_a PASSED   [ 50%]", true},
		{"pytest summary", "tests/test_x.py::test_a", "PASSED tests/test_x.py::test_a", true},
		{"pytest skip", "test_a", "tests/test_x.py::test_a SKIPPED (no gpu)", false},
		{"pytest failed case", "test_a", "t.py::test_a PASSED\nFAILED t.py::test_a[2] - boom", false},
		{"pytest listing", "test_a", "tests/test_x.py::test_a", false},
		{"unittest", "test_a", "test_a (pkg.Case.test_a) ... ok", true},
		{"unittest skip", "test_a", "test_a (pkg.Case) ... skipped 'no gpu'", false},
		{"vitest", "adds", " ✓ src/a.test.ts > math > adds 3ms", true},
		{"vitest coloured", "adds", " \x1b[32m✓\x1b[39m src/a.test.ts > adds 3ms", true},
		{"vitest fail", "adds", " × src/a.test.ts > adds 3ms", false},
		{"vitest file", "src/a.test.ts", " ✓ src/a.test.ts (7 tests) 86ms", true},
		{"vitest file with skips", "src/a.test.ts", " ✓ src/a.test.ts (7 tests | 1 skipped) 86ms", false},
		{"playwright", "saves", "  ✓  1 [chromium] › a.spec.ts:3:1 › saves (2.1s)", true},
		{"playwright skip", "saves", "  -  2 [chromium] › a.spec.ts:9:1 › saves", false},
		{"tap", "adds", "ok 1 - adds", true},
		{"tap skip", "adds", "ok 1 - adds # SKIP", false},
		{"xctest", "testSwift", "Test Case '-[AppTests.MathTests testSwift]' passed (0.001 seconds).", true},
		{"xctest linux", "MathTests.testSwift", "Test Case 'MathTests.testSwift' passed (0.0 seconds)", true},
		{"xctest fail", "testSwift", "Test Case '-[AppTests.MathTests testSwift]' failed (0.001 seconds).", false},
		{"swift testing", "testSwift", "✔ Test testSwift() passed after 0.001 seconds.", true},
		{"swift testing skip", "testSwift", "➜ Test testSwift() skipped.", false},
		{"gradle", "testSwift", "MathTests > testSwift() PASSED", true},
		{"cargo", "adds", "test math::adds ... ok", true},
		{"cargo ignored", "adds", "test math::adds ... ignored", false},
		{"script", "cloud sync rules", "PASS cloud sync rules: 242 checks", true},
		{"script timed", "WebGL signed in", "ok   35.5s  WebGL signed in", true},
		{"script grep", "cloud sync rules", "grep -q '^PASS cloud sync rules' godot.log", false},
		{"script fail", "cloud sync rules", "PASS cloud sync rules\nFAIL cloud sync rules: 1 check", false},
	} {
		if got := fleetCITestRan(c.test, nil, c.log); got != c.want {
			t.Errorf("%s: got %v", c.name, got)
		}
	}

	ok := func(name string) []fleetCIStep { return []fleetCIStep{{Name: name, Conclusion: "success"}} }
	for _, c := range []struct {
		name, test, step, log string
		want                  bool
	}{
		{"step", "MCP smoke", "MCP smoke", "", true},
		{"step, part of a name", "MCP smoke", "Skip MCP smoke", "", false},
		{"unnamed step", "TestSwift", "Run go test -run TestSwift ./...", "testing: warning: no tests to run", false},
		{"unnamed step asked for", "Run go test -run TestSwift", "Run go test -run TestSwift", "", false},
		{"step named as a test", "TestSwift", "TestSwift", "internal/x_test.go:12:func TestSwift(t *testing.T) {", false},
		{"step, reported failed", "MCP smoke", "MCP smoke", "FAIL MCP smoke", false},
	} {
		if got := fleetCITestRan(c.test, ok(c.step), c.log); got != c.want {
			t.Errorf("%s: got %v", c.name, got)
		}
	}
	if fleetCITestRan("MCP smoke", []fleetCIStep{{Name: "MCP smoke", Conclusion: "skipped"}}, "") {
		t.Error("a skipped step counted")
	}
}
