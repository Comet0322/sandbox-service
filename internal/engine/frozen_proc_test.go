package engine

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Exercise PID reuse deterministically, without reading host processes
// or delivering a signal. stat can contain spaces and closing parentheses.
func TestFrozenEntryAcrossStop(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "17"), 0700); err != nil {
		t.Fatal(err)
	}
	script := strings.NewReplacer("/proc/", "./", `kill -STOP "$p"`, `mock_stop "$p"`).Replace(stopScript)
	if strings.Contains(script, "kill") || strings.Contains(script, "/proc/") {
		t.Fatal("unmocked process access")
	}
	stat := "17 (worker ) name) S 1 17 " + strings.Repeat("0 ", 16) + "777 0\n"
	for ticks, want := range map[string]string{"777": "17:777", "778": "none"} {
		if err := os.WriteFile(filepath.Join(dir, "17", "stat"), []byte(stat), 0600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("sh", "-c", `mock_stop() { sed -i 's/) S /) T /;s/777/`+ticks+`/' ./17/stat; }
`+script)
		cmd.Dir = dir
		cmd.Env = []string{"STOP_ROOT=1"}
		out, err := cmd.Output()
		if err != nil || strings.TrimSpace(string(out)) != "ENTRY "+want+" STOPPED 17" {
			t.Fatalf("ticks=%s: %q %v", ticks, out, err)
		}
	}
}
