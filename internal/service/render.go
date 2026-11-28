package service

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"
)

const (
	// DefaultCloud is the cloud a fresh install runs against.
	DefaultCloud = "https://api.watchools.com/api/v1"

	// DefaultRescanInterval is the worker's own --rescan-interval default.
	DefaultRescanInterval = 30 * time.Minute

	serviceName  = "watchools-worker"
	launchdLabel = "com.watchools.worker"

	// agentPath is the launchd agent's PATH, where it finds ffprobe and cloudflared.
	agentPath = "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin"

	linuxBinary      = "/usr/local/bin/watchools-worker"
	linuxStateDir    = "/var/lib/watchools-worker"
	linuxCacheDir    = "/var/cache/watchools-worker"
	linuxEnvFile     = "/etc/watchools-worker.env"
	linuxUnitFile    = "/etc/systemd/system/watchools-worker.service"
	linuxDropInDir   = "/etc/systemd/system/watchools-worker.service.d"
	linuxDropInFile  = linuxDropInDir + "/roots.conf"
	linuxAdminSocket = "/run/watchools-worker/admin.sock"
	linuxDefaultRoot = "/srv/media"

	windowsServiceName = "WatchoolsWorker"
	windowsAccount     = `NT SERVICE\` + windowsServiceName
	windowsDirName     = "Watchools Worker"

	envCloud  = "WATCHOOLS_CLOUD"
	envRoots  = "WATCHOOLS_WORKER_ROOTS"
	envName   = "WATCHOOLS_WORKER_NAME"
	envRescan = "WATCHOOLS_WORKER_RESCAN_INTERVAL"
)

// supplementaryGroups are the device groups that own /dev/dri, for hardware
// transcoding; the unit names only those that exist on the host.
var supplementaryGroups = []string{
	"render",
	"video",
}

// ownedEnvKeys are the env file keys the installer writes; every other line
// (the owner's WATCHOOLS_WORKER_TUNNEL_TOKEN, say) survives a rewrite.
var ownedEnvKeys = []string{
	envCloud,
	envRoots,
	envName,
	envRescan,
}

// validate refuses settings the worker could not run with.
func validate(s Settings) error {
	parsed, err := url.Parse(s.Cloud)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return fmt.Errorf("the cloud must be an http(s) URL: %q", s.Cloud)
	}

	if len(s.Roots) == 0 {
		return errors.New("at least one root is required")
	}

	if strings.ContainsAny(s.Name, "\r\n") {
		return errors.New("a newline in the name is not supported")
	}

	if s.RescanInterval < 0 {
		return errors.New("the rescan interval must not be negative")
	}

	return nil
}

// runArgs are the worker's arguments after the executable: run with every
// setting as a flag, so the service carries its whole configuration.
func runArgs(s Settings, stateDir string) []string {
	args := []string{
		"run",
		"--cloud",
		s.Cloud,
	}

	for _, root := range s.Roots {
		args = append(args, "--root", root)
	}

	args = append(args, "--state", stateDir)

	if s.Name != "" {
		args = append(args, "--name", s.Name)
	}

	return append(args, "--rescan-interval", s.RescanInterval.String())
}

// parseRunArgs reads Settings back from runArgs output; a missing
// --rescan-interval (an install.sh agent) is the default, other flags are
// ignored.
func parseRunArgs(args []string) (Settings, error) {
	settings := Settings{
		Cloud:          DefaultCloud,
		RescanInterval: DefaultRescanInterval,
	}

	for i := 0; i < len(args); i++ {
		flag := args[i]

		switch flag {
		case "--cloud", "--root", "--name", "--rescan-interval", "--state", "--admin":
		default:
			continue
		}

		if i+1 == len(args) {
			return Settings{}, fmt.Errorf("%s has no value", flag)
		}

		i++
		value := args[i]

		switch flag {
		case "--cloud":
			settings.Cloud = value
		case "--root":
			settings.Roots = append(settings.Roots, value)
		case "--name":
			settings.Name = value
		case "--rescan-interval":
			interval, err := time.ParseDuration(value)
			if err != nil {
				return Settings{}, fmt.Errorf("--rescan-interval: %w", err)
			}

			settings.RescanInterval = interval
		}
	}

	return settings, nil
}

// renderUnit is the systemd unit. groupExists answers whether a host group
// exists; its error fails the render.
func renderUnit(groupExists func(name string) (bool, error)) (string, error) {
	var groups []string

	for _, group := range supplementaryGroups {
		exists, err := groupExists(group)
		if err != nil {
			return "", fmt.Errorf("look up group %s: %w", group, err)
		}

		if exists {
			groups = append(groups, group)
		}
	}

	var unit strings.Builder

	unit.WriteString("[Unit]\n" +
		"Description=Watchools Worker\n" +
		"Wants=network-online.target\n" +
		"After=network-online.target\n" +
		"\n" +
		"[Service]\n" +
		"Type=simple\n" +
		"User=" + serviceName + "\n" +
		"Group=" + serviceName + "\n")

	if len(groups) > 0 {
		unit.WriteString("SupplementaryGroups=" + strings.Join(groups, " ") + "\n")
	}

	unit.WriteString("# The cloud, roots, name and rescan interval come from this file, written by\n" +
		"# watchools-worker install; the worker reads them itself.\n" +
		"EnvironmentFile=" + linuxEnvFile + "\n" +
		"StateDirectory=" + serviceName + "\n" +
		"RuntimeDirectory=" + serviceName + "\n" +
		"CacheDirectory=" + serviceName + "\n" +
		"ExecStart=" + linuxBinary + " run --state " + linuxStateDir + " --admin " + linuxAdminSocket + "\n" +
		"Restart=on-failure\n" +
		"RestartSec=5\n" +
		"\n" +
		"NoNewPrivileges=true\n" +
		"ProtectSystem=strict\n" +
		"ProtectHome=read-only\n" +
		"PrivateTmp=true\n" +
		"# ReadOnlyPaths for the media roots is in " + serviceName + ".service.d/roots.conf.\n" +
		"\n" +
		"[Install]\n" +
		"WantedBy=multi-user.target\n")

	return unit.String(), nil
}

// checkLinuxRoot refuses a root the env file's ":" list or the unit's quoting
// would mangle.
func checkLinuxRoot(root string) error {
	if strings.ContainsAny(root, "\":%\\\r\n") {
		return fmt.Errorf(`unsupported character in root (one of " : %% \ or a newline): %q`, root)
	}

	return nil
}

// renderEnv is the env file: the four keys the installer owns, then every
// other line of existing as it was.
func renderEnv(s Settings, existing string) string {
	var env strings.Builder

	fmt.Fprintf(&env, "%s=%s\n", envCloud, envQuote(s.Cloud))
	fmt.Fprintf(&env, "%s=%s\n", envRoots, envQuote(strings.Join(s.Roots, ":")))
	fmt.Fprintf(&env, "%s=%s\n", envName, envQuote(s.Name))
	fmt.Fprintf(&env, "%s=%s\n", envRescan, envQuote(s.RescanInterval.String()))

	for _, line := range foreignEnvLines(existing) {
		env.WriteString(line + "\n")
	}

	return env.String()
}

// renderEnvShown is what a dry run prints for the env file: the owned keys
// and a count of the rest, which may hold the tunnel token.
func renderEnvShown(s Settings, existing string) string {
	owned := renderEnv(s, "")
	kept := len(foreignEnvLines(existing))

	switch kept {
	case 0:
		return owned
	case 1:
		return owned + "1 other line kept\n"
	default:
		return owned + fmt.Sprintf("%d other lines kept\n", kept)
	}
}

// foreignEnvLines are the non-empty lines of an env file that set no owned key.
func foreignEnvLines(text string) []string {
	var lines []string

	for line := range strings.SplitSeq(text, "\n") {
		if line == "" || ownedEnvLine(line) {
			continue
		}

		lines = append(lines, line)
	}

	return lines
}

func ownedEnvLine(line string) bool {
	for _, key := range ownedEnvKeys {
		if strings.HasPrefix(line, key+"=") {
			return true
		}
	}

	return false
}

// parseEnv reads Settings from an env file; a key it lacks is the worker's
// own default.
func parseEnv(text string) (Settings, error) {
	settings := Settings{
		Cloud:          DefaultCloud,
		RescanInterval: DefaultRescanInterval,
	}

	for line := range strings.SplitSeq(text, "\n") {
		key, raw, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}

		value := envUnquote(raw)

		switch key {
		case envCloud:
			if value != "" {
				settings.Cloud = value
			}
		case envRoots:
			settings.Roots = nil

			for root := range strings.SplitSeq(value, ":") {
				if root != "" {
					settings.Roots = append(settings.Roots, root)
				}
			}
		case envName:
			settings.Name = value
		case envRescan:
			if value == "" {
				continue
			}

			interval, err := time.ParseDuration(value)
			if err != nil {
				return Settings{}, fmt.Errorf("%s: %w", envRescan, err)
			}

			settings.RescanInterval = interval
		}
	}

	return settings, nil
}

// envQuote double-quotes a value the way systemd's EnvironmentFile reads it
// back, with backslash and double quote escaped.
func envQuote(value string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(value) + `"`
}

// envUnquote undoes envQuote, a single-quoted value, or nothing (an
// install.sh WATCHOOLS_CLOUD line was unquoted).
func envUnquote(raw string) string {
	if len(raw) >= 2 && raw[0] == '\'' && raw[len(raw)-1] == '\'' {
		return raw[1 : len(raw)-1]
	}

	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return raw
	}

	inner := raw[1 : len(raw)-1]

	var value strings.Builder
	for i := 0; i < len(inner); i++ {
		if inner[i] == '\\' && i+1 < len(inner) {
			i++
		}

		value.WriteByte(inner[i])
	}

	return value.String()
}

// renderDropIn lets the service read every root; "-" lets the unit start
// while a root (an unmounted share) is missing.
func renderDropIn(roots []string) string {
	var dropIn strings.Builder

	dropIn.WriteString("[Service]\n")

	for _, root := range roots {
		fmt.Fprintf(&dropIn, "ReadOnlyPaths=\"-%s\"\n", root)
	}

	return dropIn.String()
}

// darwinPaths are where the launchd agent lives under one user's home.
type darwinPaths struct {
	state  string
	binDir string
	binary string
	log    string
	plist  string
}

func newDarwinPaths(home string) darwinPaths {
	state := home + "/.watchools-worker"

	return darwinPaths{
		state:  state,
		binDir: state + "/bin",
		binary: state + "/bin/watchools-worker",
		log:    home + "/Library/Logs/watchools-worker.log",
		plist:  home + "/Library/LaunchAgents/" + launchdLabel + ".plist",
	}
}

// renderPlist is the launchd agent; ProgramArguments carry every setting,
// the admin socket takes its default, <state>/admin.sock.
func renderPlist(paths darwinPaths, s Settings) string {
	var plist strings.Builder

	plist.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>` + launchdLabel + `</string>
	<key>ProgramArguments</key>
	<array>
`)

	for _, arg := range append([]string{paths.binary}, runArgs(s, paths.state)...) {
		plist.WriteString("\t\t<string>" + xmlEscape(arg) + "</string>\n")
	}

	plist.WriteString(`	</array>
	<key>EnvironmentVariables</key>
	<dict>
		<key>PATH</key>
		<string>` + agentPath + `</string>
	</dict>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>StandardOutPath</key>
	<string>` + xmlEscape(paths.log) + `</string>
	<key>StandardErrorPath</key>
	<string>` + xmlEscape(paths.log) + `</string>
</dict>
</plist>
`)

	return plist.String()
}

var xmlEscaper = strings.NewReplacer(
	"&", "&amp;",
	"<", "&lt;",
	">", "&gt;",
	`"`, "&quot;",
	"'", "&apos;",
)

func xmlEscape(value string) string {
	return xmlEscaper.Replace(value)
}

// parsePlistArgs reads the ProgramArguments strings of an XML plist.
func parsePlistArgs(data []byte) ([]string, error) {
	decoder := xml.NewDecoder(bytes.NewReader(data))

	var (
		lastKey string
		inArgs  bool
		args    []string
		found   bool
	)

	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			break
		}

		if err != nil {
			return nil, fmt.Errorf("parse plist: %w", err)
		}

		start, ok := token.(xml.StartElement)
		if !ok {
			if end, ok := token.(xml.EndElement); ok && inArgs && end.Name.Local == "array" {
				return args, nil
			}

			continue
		}

		switch {
		case start.Name.Local == "key":
			var key string
			if err := decoder.DecodeElement(&key, &start); err != nil {
				return nil, fmt.Errorf("parse plist: %w", err)
			}

			lastKey = key
		case start.Name.Local == "array" && lastKey == "ProgramArguments":
			inArgs = true
			found = true
		case start.Name.Local == "string" && inArgs:
			var arg string
			if err := decoder.DecodeElement(&arg, &start); err != nil {
				return nil, fmt.Errorf("parse plist: %w", err)
			}

			args = append(args, arg)
		}
	}

	if !found {
		return nil, errors.New("parse plist: no ProgramArguments")
	}

	return args, nil
}

// windowsPaths are the service's binary, state and log, rendered with
// backslashes on any host so the planner runs everywhere.
type windowsPaths struct {
	binDir string
	binary string
	state  string
	log    string
}

func newWindowsPaths(programFiles, programData string) windowsPaths {
	binDir := programFiles + `\` + windowsDirName
	state := programData + `\` + windowsDirName

	return windowsPaths{
		binDir: binDir,
		binary: binDir + `\watchools-worker.exe`,
		state:  state,
		log:    state + `\worker.log`,
	}
}

// windowsConfig is the part of mgr.Config the installer sets, kept free of
// x/sys/windows so it renders on any host.
type windowsConfig struct {
	DisplayName      string
	Description      string
	ServiceStartName string
	BinaryPath       string
	Args             []string
}

func newWindowsConfig(paths windowsPaths, s Settings) windowsConfig {
	return windowsConfig{
		DisplayName:      "Watchools Worker",
		Description:      "Serves the owner's media folders to Watchools on the home network.",
		ServiceStartName: windowsAccount,
		BinaryPath:       paths.binary,
		Args:             runArgs(s, paths.state),
	}
}

// driveKind is what GetDriveType says of a drive letter's root.
type driveKind int

const (
	driveLocal driveKind = iota
	driveRemote
)

// checkWindowsRoot accepts an absolute local path or a UNC path. A mapped
// drive letter belongs to one user's logon session, which the service never
// sees, so it is refused with the UNC form to use instead. driveOf gets the
// drive root, such as `Z:\`.
func checkWindowsRoot(root string, driveOf func(drive string) driveKind) error {
	normal := strings.ReplaceAll(root, "/", `\`)

	if strings.HasPrefix(normal, `\\`) {
		return nil
	}

	if len(normal) < 3 || !isDriveLetter(normal[0]) || normal[1] != ':' || normal[2] != '\\' {
		return fmt.Errorf(`root %q must be an absolute path such as D:\Media or a share such as \\server\share`, root)
	}

	drive := strings.ToUpper(normal[:1]) + `:\`
	if driveOf(drive) == driveRemote {
		return fmt.Errorf(
			`root %q is on the mapped network drive %s, which the service cannot see: use the share path, `+
				`such as \\server\share\Media`,
			root,
			drive[:2],
		)
	}

	return nil
}

func isDriveLetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}
