package adharplatform

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The kit release died with StepOOM (exit 137) in its 4 GiB test step after
// adhar-kit raised surefire.forkCount: `.mvn/maven.config -T 2C` built several
// modules at once, each forking test JVMs (2026-12-07). The maven Task sizes
// test parallelism to the container: one module at a time, and as many test
// JVMs as its memory limit holds. This runs the task's own block against fake
// cgroup limits.
func TestMavenTestParallelismFitsTheContainer(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(stackPackagesDir(t), "application", "adhar-libraries", "manifests", "maven-release.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?s)\n( +)PARALLEL=""\n.*?\n( +)esac\n( +)mvn -B`).FindStringSubmatch(string(raw))
	if m == nil {
		t.Fatal("the maven Task does not size test parallelism to its container (PARALLEL block missing before mvn)")
	}
	block := strings.TrimSuffix(strings.TrimPrefix(m[0], "\n"), m[3]+"mvn -B")
	if !strings.Contains(string(raw), "${PARALLEL} ${PARAM_ARGS} ${PARAM_GOALS}") {
		t.Error("mvn is not given ${PARALLEL} before the task's args")
	}
	block = strings.ReplaceAll(block, "/sys/fs/cgroup/memory.max", `"$MEMFILE"`)
	run := func(mem, goals, args string) string {
		dir := t.TempDir()
		f := filepath.Join(dir, "memory.max")
		if err := os.WriteFile(f, []byte(mem), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", "-c", "set -euo pipefail\n{\n"+block+"\n} >&2\nprintf '%s' \"$PARALLEL\"")
		cmd.Env = append(os.Environ(), "MEMFILE="+f, "PARAM_GOALS="+goals, "PARAM_ARGS="+args)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("block failed (mem=%s goals=%s): %v", mem, goals, err)
		}
		return string(out)
	}
	for _, c := range []struct{ mem, goals, args, want string }{
		{"4294967296", "test", "-Dtest=!**/*TestContainerTest", "-T 1 -Dsurefire.forkCount=2"},
		{"2147483648", "test", "", "-T 1 -Dsurefire.forkCount=1"},
		{"8589934592", "verify", "", "-T 1 -Dsurefire.forkCount=4"},
		{"max", "test", "", ""},
		{"4294967296", "package", "-DskipTests", ""},
		{"4294967296", "test", "-T 2", ""},
	} {
		if got := run(c.mem, c.goals, c.args); got != c.want {
			t.Errorf("mem=%s goals=%q args=%q: PARALLEL=%q, want %q", c.mem, c.goals, c.args, got, c.want)
		}
	}
}
