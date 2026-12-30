package cmd

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStartFailure(t *testing.T) {
	if os.Getenv("OCTOPUS_TEST_START_CHILD") == "1" {
		os.Args = []string{"octopus", "start", "--config", "config.json"}
		Execute()
		return
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	for _, tc := range []struct{ name, config, want string }{
		{"invalid", `{`, "load config:"},
		{"occupied", fmt.Sprintf(`{"server":{"host":"127.0.0.1","port":%d},"database":{"type":"sqlite","path":"test.db"}}`, ln.Addr().(*net.TCPAddr).Port), "server start error: listen tcp"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(tc.config), 0600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestStartFailure$")
			cmd.Dir = dir
			for _, env := range os.Environ() {
				if !strings.HasPrefix(strings.ToUpper(env), "OCTOPUS_") {
					cmd.Env = append(cmd.Env, env)
				}
			}
			cmd.Env = append(cmd.Env, "OCTOPUS_TEST_START_CHILD=1")
			out, err := cmd.CombinedOutput()
			if err == nil || ctx.Err() != nil || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 1 || !strings.Contains(string(out), tc.want) || strings.Contains(string(out), "Program started") {
				t.Fatalf("unexpected startup result: %v, expected %q", err, tc.want)
			}
		})
	}
}
