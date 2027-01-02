package app

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestMain(m *testing.M) {
	skipGitShim()
	os.Exit(m.Run())
}

// skipGitShim puts the real git first in PATH where git is Apple's shim. The
// shim looks the same binary up again on every call, which takes longer than
// git itself does; these tests run git well over ten thousand times, and that
// alone pushed the package past go test's ten minutes.
func skipGitShim() {
	const shim = "/usr/bin/git"
	if path, err := exec.LookPath("git"); runtime.GOOS != "darwin" || err != nil || path != shim {
		return
	}
	out, err := exec.Command("/usr/bin/xcrun", "-f", "git").Output()
	real := strings.TrimSpace(string(out))
	if err != nil || !filepath.IsAbs(real) || real == shim {
		return // slower, but the same git
	}
	_ = os.Setenv("PATH", filepath.Dir(real)+string(os.PathListSeparator)+os.Getenv("PATH"))
}
