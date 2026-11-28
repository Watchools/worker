package main

import (
	"bytes"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func execute(args ...string) (int, string, string) {
	var stdout, stderr bytes.Buffer
	code := run(args, &stdout, &stderr)

	return code, stdout.String(), stderr.String()
}

func TestVersionPrintsProtocol(t *testing.T) {
	code, stdout, _ := execute("version")

	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if !strings.Contains(stdout, "protocol 1") {
		t.Fatalf("stdout = %q, want it to contain %q", stdout, "protocol 1")
	}
}

func TestUnknownSubcommandPrintsUsage(t *testing.T) {
	code, _, stderr := execute("nope")

	if code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
	if !strings.Contains(stderr, "usage:") {
		t.Fatalf("stderr = %q, want usage text", stderr)
	}
}

func TestNoSubcommandPrintsUsage(t *testing.T) {
	code, _, stderr := execute()

	if code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
	if !strings.Contains(stderr, "usage:") {
		t.Fatalf("stderr = %q, want usage text", stderr)
	}
}

func TestRunHelpListsEveryFlag(t *testing.T) {
	code, _, stderr := execute("run", "--help")

	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}

	for _, flag := range []string{"-cloud", "-root", "-state", "-listen", "-advertise", "-name"} {
		if !strings.Contains(stderr, flag) {
			t.Fatalf("help = %q, want it to list %s", stderr, flag)
		}
	}
}

func TestRunAdvertiseDefaultsToTheEnvironment(t *testing.T) {
	t.Setenv("WATCHOOLS_WORKER_ADVERTISE", "nas.local:9000")

	_, _, stderr := execute("run", "--help")

	if !strings.Contains(stderr, `(default "nas.local:9000")`) {
		t.Fatalf("help = %q, want the advertise default to be the environment value", stderr)
	}
}

func TestPairHelpListsItsFlags(t *testing.T) {
	code, _, stderr := execute("pair", "--help")

	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}

	for _, flag := range []string{"-cloud", "-state", "-name"} {
		if !strings.Contains(stderr, flag) {
			t.Fatalf("help = %q, want it to list %s", stderr, flag)
		}
	}
}

func TestRunCloudDefaultsToProduction(t *testing.T) {
	t.Setenv("WATCHOOLS_CLOUD", "")

	for _, command := range []string{"run", "pair"} {
		_, _, stderr := execute(command, "--help")

		if !strings.Contains(stderr, `(default "https://api.watchools.com/api/v1")`) {
			t.Fatalf("%s help = %q, want the production cloud as the default", command, stderr)
		}
	}
}

func TestRunCloudDefaultsToTheEnvironment(t *testing.T) {
	t.Setenv("WATCHOOLS_CLOUD", "http://127.0.0.1:8191/api/v1")

	_, _, stderr := execute("run", "--help")

	if !strings.Contains(stderr, `(default "http://127.0.0.1:8191/api/v1")`) {
		t.Fatalf("help = %q, want the cloud default to be the environment value", stderr)
	}
}

func TestRootsReadTheEnvironmentWhenNoFlagNamesOne(t *testing.T) {
	separator := string(filepath.ListSeparator)
	t.Setenv("WATCHOOLS_WORKER_ROOTS", "/media/movies"+separator+separator+"/media/shows")

	got := rootsOrEnv(nil)
	if fmt.Sprint(got) != "[/media/movies /media/shows]" {
		t.Fatalf("roots = %v, want both environment roots", got)
	}

	flagged := rootsOrEnv(stringList{"/srv/films"})
	if fmt.Sprint(flagged) != "[/srv/films]" {
		t.Fatalf("roots = %v, want the flag to win", flagged)
	}
}

func TestRunRequiresCloudAndRoot(t *testing.T) {
	t.Setenv("WATCHOOLS_WORKER_ROOTS", "")

	cases := map[string][]string{
		"--cloud": {"run", "--cloud", "", "--root", "/media/a", "--state", t.TempDir()},
		"--root":  {"run", "--cloud", "http://127.0.0.1:1/api/v1", "--state", t.TempDir()},
	}

	for missing, args := range cases {
		code, _, stderr := execute(args...)

		if code != 2 {
			t.Fatalf("without %s: exit code = %d, want 2", missing, code)
		}
		if !strings.Contains(stderr, missing+" is required") {
			t.Fatalf("without %s: stderr = %q", missing, stderr)
		}
	}
}

func TestPairRequiresCloud(t *testing.T) {
	code, _, stderr := execute("pair", "--cloud", "", "--state", t.TempDir())

	if code != 2 || !strings.Contains(stderr, "--cloud is required") {
		t.Fatalf("exit code = %d, stderr = %q", code, stderr)
	}
}

func TestRunRejectsUnknownFlag(t *testing.T) {
	code, _, _ := execute("run", "--bogus")

	if code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
}
