package service

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// groupsOf is a group lookup that knows only the named groups.
func groupsOf(names ...string) func(string) (bool, error) {
	return func(name string) (bool, error) {
		return slices.Contains(names, name), nil
	}
}

func sampleSettings() Settings {
	return Settings{
		Cloud: "https://api.example.test/api/v1",
		Roots: []string{
			"/srv/media/movies",
			"/mnt/tv shows",
		},
		Name:           "Living room",
		RescanInterval: 45 * time.Minute,
	}
}

func TestRenderUnitKeepsTheHardeningAndAddsTheRuntimeAndCacheDirectories(t *testing.T) {
	unit, err := renderUnit(groupsOf("render"))
	if err != nil {
		t.Fatalf("renderUnit: %v", err)
	}

	for _, line := range []string{
		"User=watchools-worker",
		"Group=watchools-worker",
		"EnvironmentFile=/etc/watchools-worker.env",
		"StateDirectory=watchools-worker",
		"RuntimeDirectory=watchools-worker",
		"CacheDirectory=watchools-worker",
		"ExecStart=/usr/local/bin/watchools-worker run --state /var/lib/watchools-worker" +
			" --admin /run/watchools-worker/admin.sock",
		"NoNewPrivileges=true",
		"ProtectSystem=strict",
		"ProtectHome=read-only",
		"PrivateTmp=true",
		"SupplementaryGroups=render",
		"WantedBy=multi-user.target",
	} {
		if !slices.Contains(strings.Split(unit, "\n"), line) {
			t.Errorf("unit lacks %q:\n%s", line, unit)
		}
	}
}

func TestRenderUnitNamesOnlyTheGroupsThatExist(t *testing.T) {
	tests := []struct {
		name   string
		groups []string
		want   string
	}{
		{
			name:   "both",
			groups: []string{"render", "video"},
			want:   "SupplementaryGroups=render video",
		},
		{
			name:   "video only",
			groups: []string{"video"},
			want:   "SupplementaryGroups=video",
		},
		{
			name: "none",
			want: "",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			unit, err := renderUnit(groupsOf(test.groups...))
			if err != nil {
				t.Fatalf("renderUnit: %v", err)
			}

			var got string
			for line := range strings.SplitSeq(unit, "\n") {
				if strings.HasPrefix(line, "SupplementaryGroups=") {
					got = line
				}
			}

			if got != test.want {
				t.Errorf("SupplementaryGroups line = %q, want %q", got, test.want)
			}
		})
	}
}

func TestRenderEnvWritesTheFourKeysAndKeepsTheLinesItDoesNotOwn(t *testing.T) {
	existing := strings.Join(
		[]string{
			"WATCHOOLS_CLOUD=https://old.example.test",
			`WATCHOOLS_WORKER_ROOTS="/old"`,
			"WATCHOOLS_WORKER_TUNNEL_TOKEN=invented-token",
			"WATCHOOLS_WORKER_REMOTE_URL=https://media.example.test",
		},
		"\n",
	) + "\n"

	env := renderEnv(sampleSettings(), existing)

	want := strings.Join(
		[]string{
			`WATCHOOLS_CLOUD="https://api.example.test/api/v1"`,
			`WATCHOOLS_WORKER_ROOTS="/srv/media/movies:/mnt/tv shows"`,
			`WATCHOOLS_WORKER_NAME="Living room"`,
			`WATCHOOLS_WORKER_RESCAN_INTERVAL="45m0s"`,
			"WATCHOOLS_WORKER_TUNNEL_TOKEN=invented-token",
			"WATCHOOLS_WORKER_REMOTE_URL=https://media.example.test",
		},
		"\n",
	) + "\n"

	if env != want {
		t.Errorf("env =\n%s\nwant\n%s", env, want)
	}
}

func TestParseEnvReadsWhatRenderEnvWrote(t *testing.T) {
	settings := sampleSettings()
	settings.Name = `Anil's "den" \ office`

	got, err := parseEnv(renderEnv(settings, "WATCHOOLS_WORKER_TUNNEL_TOKEN=invented-token\n"))
	if err != nil {
		t.Fatalf("parseEnv: %v", err)
	}

	if !reflect.DeepEqual(got, settings) {
		t.Errorf("parseEnv = %+v, want %+v", got, settings)
	}
}

func TestParseEnvReadsTheInstallScriptFileWithDefaults(t *testing.T) {
	got, err := parseEnv("WATCHOOLS_CLOUD=https://api.example.test/api/v1\nWATCHOOLS_WORKER_ROOTS=\"/a:/b\"\n")
	if err != nil {
		t.Fatalf("parseEnv: %v", err)
	}

	want := Settings{
		Cloud: "https://api.example.test/api/v1",
		Roots: []string{
			"/a",
			"/b",
		},
		RescanInterval: DefaultRescanInterval,
	}

	if !reflect.DeepEqual(got, want) {
		t.Errorf("parseEnv = %+v, want %+v", got, want)
	}
}

func TestRenderDropInHasOneOptionalReadOnlyPathPerRoot(t *testing.T) {
	got := renderDropIn(sampleSettings().Roots)
	want := "[Service]\n" +
		`ReadOnlyPaths="-/srv/media/movies"` + "\n" +
		`ReadOnlyPaths="-/mnt/tv shows"` + "\n"

	if got != want {
		t.Errorf("drop-in =\n%s\nwant\n%s", got, want)
	}
}

func TestCheckLinuxRootRefusesWhatTheEnvFileAndUnitWouldMangle(t *testing.T) {
	for _, root := range []string{
		`/a"b`,
		"/a:b",
		"/a%b",
		`/a\b`,
		"/a\nb",
	} {
		if err := checkLinuxRoot(root); err == nil {
			t.Errorf("checkLinuxRoot(%q) = nil, want an error", root)
		}
	}

	if err := checkLinuxRoot("/srv/media/tv shows"); err != nil {
		t.Errorf("checkLinuxRoot(plain) = %v", err)
	}
}

func TestRenderPlistCarriesTheRunFlags(t *testing.T) {
	paths := newDarwinPaths("/Users/owner")
	plist := renderPlist(paths, sampleSettings())

	args, err := parsePlistArgs([]byte(plist))
	if err != nil {
		t.Fatalf("parsePlistArgs: %v", err)
	}

	want := []string{
		"/Users/owner/.watchools-worker/bin/watchools-worker",
		"run",
		"--cloud",
		"https://api.example.test/api/v1",
		"--root",
		"/srv/media/movies",
		"--root",
		"/mnt/tv shows",
		"--state",
		"/Users/owner/.watchools-worker",
		"--name",
		"Living room",
		"--rescan-interval",
		"45m0s",
	}

	if !slices.Equal(args, want) {
		t.Errorf("ProgramArguments = %q, want %q", args, want)
	}

	for _, fragment := range []string{
		"<string>com.watchools.worker</string>",
		"<string>/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin</string>",
		"<string>/Users/owner/Library/Logs/watchools-worker.log</string>",
		"<key>KeepAlive</key>",
	} {
		if !strings.Contains(plist, fragment) {
			t.Errorf("plist lacks %q", fragment)
		}
	}
}

func TestParseRunArgsReadsWhatTheRenderedPlistCarries(t *testing.T) {
	settings := sampleSettings()
	settings.Name = `<Tom & "Jerry">`

	args, err := parsePlistArgs([]byte(renderPlist(newDarwinPaths("/Users/owner"), settings)))
	if err != nil {
		t.Fatalf("parsePlistArgs: %v", err)
	}

	got, err := parseRunArgs(args[1:])
	if err != nil {
		t.Fatalf("parseRunArgs: %v", err)
	}

	if !reflect.DeepEqual(got, settings) {
		t.Errorf("parseRunArgs = %+v, want %+v", got, settings)
	}
}

func TestParseRunArgsDefaultsWhatAnInstallScriptAgentLacks(t *testing.T) {
	got, err := parseRunArgs([]string{
		"run",
		"--cloud",
		"https://api.example.test/api/v1",
		"--root",
		"/Users/owner/Movies",
		"--state",
		"/Users/owner/.watchools-worker",
	})
	if err != nil {
		t.Fatalf("parseRunArgs: %v", err)
	}

	want := Settings{
		Cloud: "https://api.example.test/api/v1",
		Roots: []string{
			"/Users/owner/Movies",
		},
		RescanInterval: DefaultRescanInterval,
	}

	if !reflect.DeepEqual(got, want) {
		t.Errorf("parseRunArgs = %+v, want %+v", got, want)
	}
}

func TestWindowsConfigRunsAsTheVirtualServiceAccount(t *testing.T) {
	paths := newWindowsPaths(`C:\Program Files`, `C:\ProgramData`)
	settings := Settings{
		Cloud: "https://api.example.test/api/v1",
		Roots: []string{
			`D:\Media`,
			`\\nas\movies`,
		},
		RescanInterval: DefaultRescanInterval,
	}

	config := newWindowsConfig(paths, settings)

	if config.ServiceStartName != `NT SERVICE\WatchoolsWorker` {
		t.Errorf("ServiceStartName = %q", config.ServiceStartName)
	}

	if config.BinaryPath != `C:\Program Files\Watchools Worker\watchools-worker.exe` {
		t.Errorf("BinaryPath = %q", config.BinaryPath)
	}

	wantArgs := []string{
		"run",
		"--cloud",
		"https://api.example.test/api/v1",
		"--root",
		`D:\Media`,
		"--root",
		`\\nas\movies`,
		"--state",
		`C:\ProgramData\Watchools Worker`,
		"--rescan-interval",
		"30m0s",
	}

	if !slices.Equal(config.Args, wantArgs) {
		t.Errorf("Args = %q, want %q", config.Args, wantArgs)
	}

	if paths.log != `C:\ProgramData\Watchools Worker\worker.log` {
		t.Errorf("log = %q", paths.log)
	}

	got, err := parseRunArgs(config.Args)
	if err != nil {
		t.Fatalf("parseRunArgs: %v", err)
	}

	if !reflect.DeepEqual(got, settings) {
		t.Errorf("parseRunArgs = %+v, want %+v", got, settings)
	}
}

func TestCheckWindowsRootRefusesAMappedDriveWithAUNCHint(t *testing.T) {
	driveOf := func(drive string) driveKind {
		if drive == `Z:\` {
			return driveRemote
		}

		return driveLocal
	}

	err := checkWindowsRoot(`Z:\Media`, driveOf)
	if err == nil {
		t.Fatal(`checkWindowsRoot(Z:\Media) = nil, want a refusal`)
	}

	if !strings.Contains(err.Error(), `\\server\share`) {
		t.Errorf("error %q has no UNC hint", err)
	}

	for _, root := range []string{
		`C:\Media`,
		`d:/films`,
		`\\nas\movies`,
	} {
		if err := checkWindowsRoot(root, driveOf); err != nil {
			t.Errorf("checkWindowsRoot(%q) = %v", root, err)
		}
	}

	for _, root := range []string{
		`Media`,
		`C:Media`,
		`\Media`,
	} {
		if err := checkWindowsRoot(root, driveOf); err == nil {
			t.Errorf("checkWindowsRoot(%q) = nil, want a refusal", root)
		}
	}
}
