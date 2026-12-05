package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"mount-manager/internal/config"
)

func TestVersionCommand(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run([]string{"version"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if stdout.String() != "mount-manager dev\n" {
		t.Fatalf("stdout = %q, want %q", stdout.String(), "mount-manager dev\n")
	}
}

func TestUnknownCommand(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run([]string{"nope"}, &stdout, &stderr)
	if code != 3 {
		t.Fatalf("exit code = %d, want 3", code)
	}
	if !strings.Contains(stderr.String(), "usage") {
		t.Fatalf("stderr = %q, want to contain %q", stderr.String(), "usage")
	}
}

func TestNoArgs(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run(nil, &stdout, &stderr)
	if code != 3 {
		t.Fatalf("exit code = %d, want 3", code)
	}
}

func TestProbeCommandOK(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	code := run([]string{"probe", "--path", dir}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0, stderr = %q", code, stderr.String())
	}

	var res struct {
		OK         bool `json:"ok"`
		HasEntries bool `json:"has_entries"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
		t.Fatalf("decode stdout %q: %s", stdout.String(), err)
	}
	if !res.OK || !res.HasEntries {
		t.Fatalf("res = %+v, want OK && HasEntries", res)
	}
}

func TestProbeCommandMissingPath(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run([]string{"probe"}, &stdout, &stderr)
	if code != 3 {
		t.Fatalf("exit code = %d, want 3", code)
	}
}

func TestCheckCommandConfigError(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run([]string{"check", "--config", "/nonexistent/config.yml"}, &stdout, &stderr)
	if code != 3 {
		t.Fatalf("exit code = %d, want 3", code)
	}
	if stderr.String() == "" {
		t.Fatalf("stderr is empty, want a config error")
	}
}

func TestRunCommandMissingConfig(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run([]string{"run", "--config", "/nonexistent/config.yml"}, &stdout, &stderr)
	if code != 3 {
		t.Fatalf("exit code = %d, want 3", code)
	}
	if !strings.Contains(stderr.String(), "config") {
		t.Fatalf("stderr = %q, want to contain %q", stderr.String(), "config")
	}
}

func TestRunCommandInvalidConfig(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yml")
	if err := os.WriteFile(cfgPath, []byte("unknown_field: true\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	code := run([]string{"run", "--config", cfgPath}, &stdout, &stderr)
	if code != 3 {
		t.Fatalf("exit code = %d, want 3", code)
	}
	if stderr.String() == "" {
		t.Fatalf("stderr is empty, want a config error")
	}
}

func TestRunCommandMissingDocker(t *testing.T) {
	dir := t.TempDir()
	composeFile := filepath.Join(dir, "compose.yml")
	if err := os.WriteFile(composeFile, []byte("services: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfgYAML := "mount_path: " + filepath.Join(dir, "mnt") + "\n" +
		"compose_file: " + composeFile + "\n" +
		"docker_binary: /nonexistent/docker\n"
	cfgPath := filepath.Join(dir, "config.yml")
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	code := run([]string{"run", "--config", cfgPath}, &stdout, &stderr)
	if code != 3 {
		t.Fatalf("exit code = %d, want 3, stderr = %q", code, stderr.String())
	}
	if stderr.String() == "" {
		t.Fatalf("stderr is empty, want a docker lookup error")
	}
}

func TestUsageListsCommands(t *testing.T) {
	var stderr bytes.Buffer
	usage(&stderr)
	out := stderr.String()
	for _, cmd := range []string{"run", "check", "probe", "version"} {
		if !strings.Contains(out, cmd) {
			t.Fatalf("usage = %q, want to contain %q", out, cmd)
		}
	}
}

func TestFilePermWarnings(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yml")
	composePath := filepath.Join(dir, "compose.yml")
	for _, p := range []string{cfgPath, composePath} {
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	withHook := &config.Config{ComposeFile: composePath, Webhook: config.Webhook{URL: "https://user:secret@example.invalid/x"}}
	noHook := &config.Config{ComposeFile: composePath}

	cases := []struct {
		name              string
		cfgMode, compMode os.FileMode
		cfg               *config.Config
		want              []string
	}{
		{"private", 0o600, 0o644, withHook, nil},
		{"readable without webhook", 0o644, 0o644, noHook, nil},
		{"readable with webhook", 0o644, 0o644, withHook, []string{"config readable"}},
		{"config group writable", 0o664, 0o644, noHook, []string{"config writable"}},
		{"compose other writable", 0o600, 0o646, withHook, []string{"compose writable"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.Chmod(cfgPath, tc.cfgMode); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(composePath, tc.compMode); err != nil {
				t.Fatal(err)
			}
			got := filePermWarnings(cfgPath, tc.cfg)
			var kinds []string
			for _, w := range got {
				if strings.Contains(w, "secret") && strings.Contains(w, "example.invalid") {
					t.Errorf("warning leaks the webhook URL: %q", w)
				}
				file := "config"
				if strings.HasPrefix(w, "compose file") {
					file = "compose"
				}
				kind := "readable"
				if strings.Contains(w, "writable") {
					kind = "writable"
				}
				kinds = append(kinds, file+" "+kind)
			}
			if !slices.Equal(kinds, tc.want) {
				t.Errorf("warnings = %q, want kinds %v", got, tc.want)
			}
		})
	}
}

func TestShutdownSignals(t *testing.T) {
	if signal.Ignored(syscall.SIGHUP) {
		t.Skip("SIGHUP ignored by the test runner")
	}
	if !slices.Contains(shutdownSignals(), os.Signal(syscall.SIGHUP)) {
		t.Fatalf("shutdownSignals() = %v, want SIGHUP included", shutdownSignals())
	}
	signal.Ignore(syscall.SIGHUP)
	defer signal.Reset(syscall.SIGHUP)
	if slices.Contains(shutdownSignals(), os.Signal(syscall.SIGHUP)) {
		t.Fatalf("shutdownSignals() includes SIGHUP while it is ignored (nohup)")
	}
}

// fakeDockerEnv writes a config whose docker_binary is a script running body,
// with the exec and HTTP checks off. The script first writes its PID to the
// returned pid file.
func fakeDockerEnv(t *testing.T, body string, extraYAML string) (cfgPath, pidFile string) {
	t.Helper()
	dir := t.TempDir()
	composeFile := filepath.Join(dir, "compose.yml")
	if err := os.WriteFile(composeFile, []byte("services: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pidFile = filepath.Join(dir, "docker.pid")
	docker := filepath.Join(dir, "docker")
	script := "#!/bin/sh\necho $$ > " + pidFile + ".tmp && mv " + pidFile + ".tmp " + pidFile + "\n" + body + "\n"
	if err := os.WriteFile(docker, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgYAML := "mount_path: " + filepath.Join(dir, "mnt") + "\n" +
		"compose_file: " + composeFile + "\n" +
		"docker_binary: " + docker + "\n" +
		"checks:\n  http:\n    url: \"\"\n" + extraYAML
	cfgPath = filepath.Join(dir, "config.yml")
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	return cfgPath, pidFile
}

// runUntilSignal runs args, sends sig to this process once the fake docker
// has started and returns the exit code and the docker PID.
func runUntilSignal(t *testing.T, args []string, pidFile string, sig syscall.Signal) (code int, stderr string, dockerPID int) {
	t.Helper()
	var stdout, errBuf bytes.Buffer
	done := make(chan int, 1)
	go func() { done <- run(args, &stdout, &errBuf) }()

	deadline := time.Now().Add(10 * time.Second)
	for {
		if b, err := os.ReadFile(pidFile); err == nil {
			if _, err := fmt.Sscan(string(b), &dockerPID); err == nil {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("fake docker not started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := syscall.Kill(os.Getpid(), sig); err != nil {
		t.Fatal(err)
	}
	select {
	case code = <-done:
	case <-time.After(15 * time.Second):
		t.Fatalf("%v did not return after %v", args, sig)
	}
	return code, errBuf.String(), dockerPID
}

func TestCheckCommandInterruptedKillsDocker(t *testing.T) {
	cfgPath, pidFile := fakeDockerEnv(t, "exec sleep 30", "")
	code, stderr, pid := runUntilSignal(t, []string{"check", "--config", cfgPath}, pidFile, syscall.SIGINT)
	if code != 130 || !strings.Contains(stderr, "interrupted") {
		t.Fatalf("exit code = %d, stderr = %q; want 130, interrupted", code, stderr)
	}
	// The runner reaps the killed leader before Run returns.
	if err := syscall.Kill(pid, 0); err == nil {
		t.Fatalf("docker command (pid %d) still running after check returned", pid)
	}
}

func TestRunCommandWarnsExecDisabledAndStops(t *testing.T) {
	cfgPath, pidFile := fakeDockerEnv(t, "exit 0", "")
	code, stderr, _ := runUntilSignal(t, []string{"run", "--config", cfgPath}, pidFile, syscall.SIGTERM)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr = %q", code, stderr)
	}
	if !strings.Contains(stderr, "checks.exec disabled") {
		t.Fatalf("stderr = %q, want the checks.exec warning", stderr)
	}
}

func TestRunCommandNoExecWarningWhenEnabled(t *testing.T) {
	cfgPath, pidFile := fakeDockerEnv(t, "exit 0", "  exec:\n    service: superdufs\n")
	code, stderr, _ := runUntilSignal(t, []string{"run", "--config", cfgPath}, pidFile, syscall.SIGTERM)
	if code != 0 || strings.Contains(stderr, "checks.exec disabled") {
		t.Fatalf("exit code = %d, stderr = %q; want 0 and no checks.exec warning", code, stderr)
	}
}
