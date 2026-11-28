package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

const (
	// windowsStopWait bounds the wait for the worker to finish stopping.
	windowsStopWait = 30 * time.Second

	// recoveryDelay restarts a crashed worker, as Restart=on-failure does on
	// Linux; the failure count resets after a day.
	recoveryDelay = 5 * time.Second
	recoveryReset = 24 * 60 * 60

	logPollEvery = time.Second
	logTailLines = 200
)

// New is the Windows service, run as NT SERVICE\WatchoolsWorker. Its writes
// need an elevated prompt; without one they fail with fs.ErrPermission.
func New(runner Runner) (Service, error) {
	paths, err := thisWindowsPaths()
	if err != nil {
		return nil, err
	}

	executable, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("service: this executable: %w", err)
	}

	return &windowsService{
		runner:     runner,
		paths:      paths,
		executable: executable,
	}, nil
}

// thisWindowsPaths are the service's paths under this host's Program Files
// and ProgramData.
func thisWindowsPaths() (windowsPaths, error) {
	programFiles, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFiles, 0)
	if err != nil {
		return windowsPaths{}, fmt.Errorf("service: Program Files: %w", err)
	}

	programData, err := windows.KnownFolderPath(windows.FOLDERID_ProgramData, 0)
	if err != nil {
		return windowsPaths{}, fmt.Errorf("service: ProgramData: %w", err)
	}

	return newWindowsPaths(programFiles, programData), nil
}

type windowsService struct {
	runner     Runner
	paths      windowsPaths
	executable string
}

func (w *windowsService) Plan(ctx context.Context, want Settings) (string, error) {
	var notes strings.Builder

	plan, err := w.planInstall(ctx, want, &notes)
	if err != nil {
		return "", err
	}

	return notes.String() + plan.text(), nil
}

func (w *windowsService) Install(ctx context.Context, want Settings, log io.Writer) error {
	plan, err := w.planInstall(ctx, want, log)
	if err != nil {
		return err
	}

	return plan.apply(ctx)
}

func (w *windowsService) planInstall(ctx context.Context, want Settings, log io.Writer) (*planner, error) {
	// 1. Settle every input before anything changes. Windows has no default
	// root: the service account sees no user's Videos folder.
	installed, err := w.ReadSettings(ctx)

	var current *Settings
	switch {
	case err == nil:
		current = &installed
	case !errors.Is(err, ErrNotInstalled):
		return nil, err
	}

	settings, _, err := settle(current, want, "", log)
	if err != nil {
		return nil, err
	}

	if settings.Roots, err = windowsRoots(settings.Roots); err != nil {
		return nil, err
	}

	config := newWindowsConfig(w.paths, settings)
	plan := &planner{runner: w.runner}

	// 2. Stop the running service before its binary is replaced.
	plan.add("stop the "+windowsServiceName+" service", func(ctx context.Context) error {
		return withService(controlAccess, true, func(service *mgr.Service) error {
			return stopService(ctx, service)
		})
	})

	plan.mkdir(w.paths.binDir, 0o755)

	if !strings.EqualFold(w.executable, w.paths.binary) {
		plan.copyBinary(w.executable, w.paths.binary)
	}

	plan.add("add "+w.paths.binDir+" to the machine PATH", func(context.Context) error {
		return editMachinePath(func(path string) string {
			return withPathEntry(path, w.paths.binDir)
		})
	})

	if err := warnMissingWindowsTools(log); err != nil {
		return nil, err
	}

	// 3. The service, then the state directory locked to it.
	plan.add(
		fmt.Sprintf("create the %s service as %s: %s", windowsServiceName, windowsAccount, commandLineOf(config)),
		func(context.Context) error {
			return createOrUpdate(config)
		},
	)

	plan.add(
		"create "+w.paths.state+", owned by Administrators and restricted to SYSTEM, Administrators and "+
			windowsAccount,
		func(context.Context) error {
			return prepareState(w.paths.state)
		},
	)

	// 4. Start it.
	plan.add("start the "+windowsServiceName+" service", func(context.Context) error {
		return withService(controlAccess, false, startService)
	})

	return plan, nil
}

// windowsRoots makes every root absolute and refuses a mapped drive.
func windowsRoots(roots []string) ([]string, error) {
	resolved := make([]string, 0, len(roots))

	for _, root := range roots {
		if err := checkWindowsRoot(root, driveTypeOf); err != nil {
			return nil, err
		}

		absolute, err := filepath.Abs(root)
		if err != nil {
			return nil, fmt.Errorf("root %s: %w", root, err)
		}

		resolved = append(resolved, absolute)
	}

	return resolved, nil
}

// driveTypeOf asks GetDriveType about a drive root such as `Z:\`.
func driveTypeOf(drive string) driveKind {
	root := []uint16{
		uint16(drive[0]),
		':',
		'\\',
		0,
	}

	if windows.GetDriveType(&root[0]) == windows.DRIVE_REMOTE {
		return driveRemote
	}

	return driveLocal
}

func commandLineOf(config windowsConfig) string {
	return windows.ComposeCommandLine(append([]string{config.BinaryPath}, config.Args...))
}

const (
	// queryAccess lets status and settings reads work from a prompt that is
	// not elevated; mgr.Connect and mgr.OpenService ask for all access.
	queryAccess   = windows.SERVICE_QUERY_STATUS | windows.SERVICE_QUERY_CONFIG
	controlAccess = windows.SERVICE_ALL_ACCESS
)

// withService opens the worker's service with access; a missing one is
// ErrNotInstalled, or nothing to do when optional.
func withService(access uint32, optional bool, do func(service *mgr.Service) error) error {
	manager, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return fmt.Errorf("service manager: %w", err)
	}
	defer windows.CloseServiceHandle(manager)

	name, err := windows.UTF16PtrFromString(windowsServiceName)
	if err != nil {
		return err
	}

	handle, err := windows.OpenService(manager, name, access)
	if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		if optional {
			return nil
		}

		return ErrNotInstalled
	}

	if err != nil {
		return fmt.Errorf("open the %s service: %w", windowsServiceName, err)
	}

	service := &mgr.Service{
		Name:   windowsServiceName,
		Handle: handle,
	}
	defer service.Close()

	return do(service)
}

func createOrUpdate(config windowsConfig) error {
	manager, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("service manager: %w", err)
	}
	defer manager.Disconnect()

	wanted := mgr.Config{
		StartType:        mgr.StartAutomatic,
		DelayedAutoStart: true,
		ServiceStartName: config.ServiceStartName,
		DisplayName:      config.DisplayName,
		Description:      config.Description,
		SidType:          windows.SERVICE_SID_TYPE_UNRESTRICTED,
	}

	service, err := manager.OpenService(windowsServiceName)
	switch {
	case errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST):
		service, err = manager.CreateService(windowsServiceName, config.BinaryPath, wanted, config.Args...)
		if err != nil {
			return fmt.Errorf("create the %s service: %w", windowsServiceName, err)
		}
	case err != nil:
		return fmt.Errorf("open the %s service: %w", windowsServiceName, err)
	default:
		if err := updateCommandLine(service, config, &wanted); err != nil {
			service.Close()

			return err
		}
	}
	defer service.Close()

	actions := []mgr.RecoveryAction{
		{
			Type:  mgr.ServiceRestart,
			Delay: recoveryDelay,
		},
	}

	if err := service.SetRecoveryActions(actions, recoveryReset); err != nil {
		return fmt.Errorf("set the recovery actions: %w", err)
	}

	return nil
}

// updateCommandLine rewrites the service's registered command line, which
// carries every setting, and the rest of wanted when given.
func updateCommandLine(service *mgr.Service, config windowsConfig, wanted *mgr.Config) error {
	current, err := service.Config()
	if err != nil {
		return fmt.Errorf("read the %s service: %w", windowsServiceName, err)
	}

	current.BinaryPathName = commandLineOf(config)

	if wanted != nil {
		current.StartType = wanted.StartType
		current.DelayedAutoStart = wanted.DelayedAutoStart
		current.ServiceStartName = wanted.ServiceStartName
		current.DisplayName = wanted.DisplayName
		current.Description = wanted.Description
		current.SidType = wanted.SidType
	}

	if err := service.UpdateConfig(current); err != nil {
		return fmt.Errorf("update the %s service: %w", windowsServiceName, err)
	}

	return nil
}

// prepareState creates the state directory, which holds the worker token,
// owned by Administrators with a protected DACL: SYSTEM, Administrators and
// the service's virtual account, inherited by everything below it. Creating
// it with that descriptor leaves no moment in which it is open. A directory
// that already exists is adopted only when SYSTEM or Administrators own it,
// then given the same owner and DACL. The service SID resolves only once
// the service exists, so this runs after createOrUpdate.
func prepareState(state string) error {
	// 1. The descriptor, with the service SID.
	sid, _, _, err := windows.LookupSID("", windowsAccount)
	if err != nil {
		return fmt.Errorf("look up %s: %w", windowsAccount, err)
	}

	descriptor, err := windows.SecurityDescriptorFromString(
		"O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;" + sid.String() + ")",
	)
	if err != nil {
		return fmt.Errorf("state ACL: %w", err)
	}

	// 2. A new directory gets it at creation.
	name, err := windows.UTF16PtrFromString(state)
	if err != nil {
		return fmt.Errorf("state %s: %w", state, err)
	}

	err = windows.CreateDirectory(name, &windows.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		SecurityDescriptor: descriptor,
	})
	if err == nil {
		return nil
	}

	if !errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		return fmt.Errorf("create %s: %w", state, err)
	}

	// 3. An existing one only from a trusted owner, else whoever made it
	// could rewrite its ACL after this install locked it.
	current, err := windows.GetNamedSecurityInfo(state, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("read the owner of %s: %w", state, err)
	}

	owner, _, err := current.Owner()
	if err != nil {
		return fmt.Errorf("read the owner of %s: %w", state, err)
	}

	if !trustedStateOwner(owner.String()) {
		return fmt.Errorf(
			"%s already exists and is owned by %s, not SYSTEM or Administrators: delete it (or take ownership "+
				"of it as Administrators), then run the install again",
			state,
			owner.String(),
		)
	}

	return restrictState(state, descriptor)
}

// restrictState puts descriptor's owner and protected DACL on an existing
// state directory; the DACL's inheritable entries reach what is inside.
func restrictState(state string, descriptor *windows.SECURITY_DESCRIPTOR) error {
	owner, _, err := descriptor.Owner()
	if err != nil {
		return fmt.Errorf("state ACL: %w", err)
	}

	dacl, _, err := descriptor.DACL()
	if err != nil {
		return fmt.Errorf("state ACL: %w", err)
	}

	err = windows.SetNamedSecurityInfo(
		state,
		windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION|
			windows.PROTECTED_DACL_SECURITY_INFORMATION,
		owner,
		nil,
		dacl,
		nil,
	)
	if err != nil {
		return fmt.Errorf("restrict %s: %w", state, err)
	}

	return nil
}

// environmentKey holds the machine environment, the PATH every service and
// every new session starts with.
const environmentKey = `SYSTEM\CurrentControlSet\Control\Session Manager\Environment`

// machinePath is the machine PATH as stored, %SystemRoot% and the like
// unexpanded; a missing value is empty.
func machinePath() (string, error) {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, environmentKey, registry.QUERY_VALUE)
	if err != nil {
		return "", fmt.Errorf("open the machine environment: %w", err)
	}
	defer key.Close()

	path, _, err := key.GetStringValue("Path")
	if errors.Is(err, registry.ErrNotExist) {
		return "", nil
	}

	if err != nil {
		return "", fmt.Errorf("read the machine PATH: %w", err)
	}

	return path, nil
}

// editMachinePath rewrites the machine PATH as edit returns it, kept a
// REG_EXPAND_SZ so its %SystemRoot% entries still expand, and tells running
// programs. An edit that changes nothing writes nothing.
func editMachinePath(edit func(path string) string) error {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, environmentKey, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return fmt.Errorf("open the machine environment: %w", err)
	}
	defer key.Close()

	current, _, err := key.GetStringValue("Path")
	if err != nil && !errors.Is(err, registry.ErrNotExist) {
		return fmt.Errorf("read the machine PATH: %w", err)
	}

	next := edit(current)
	if next == current {
		return nil
	}

	if err := key.SetExpandStringValue("Path", next); err != nil {
		return fmt.Errorf("write the machine PATH: %w", err)
	}

	broadcastEnvironmentChange()

	return nil
}

const (
	hwndBroadcast    = 0xffff
	wmSettingChange  = 0x001a
	smtoAbortIfHung  = 0x0002
	broadcastTimeout = 5000
)

var (
	user32             = windows.NewLazySystemDLL("user32.dll")
	sendMessageTimeout = user32.NewProc("SendMessageTimeoutW")

	// environmentArea is the lParam of WM_SETTINGCHANGE for the environment.
	environmentArea = utf16.Encode([]rune("Environment\x00"))
)

// broadcastEnvironmentChange sends WM_SETTINGCHANGE, so Explorer, and the
// terminals it opens from now on, read the new PATH. Its result is not
// checked on purpose: a window that does not answer within the timeout
// keeps its old PATH until it restarts, which fails nothing the install did.
func broadcastEnvironmentChange() {
	var result uintptr

	sendMessageTimeout.Call(
		hwndBroadcast,
		wmSettingChange,
		0,
		uintptr(unsafe.Pointer(&environmentArea[0])),
		smtoAbortIfHung,
		broadcastTimeout,
		uintptr(unsafe.Pointer(&result)),
	)
}

// warnMissingWindowsTools warns of ffmpeg and ffprobe the service will not
// find: it sees the machine PATH only, never a user's own.
func warnMissingWindowsTools(log io.Writer) error {
	raw, err := machinePath()
	if err != nil {
		return err
	}

	expanded, err := registry.ExpandString(raw)
	if err != nil {
		return fmt.Errorf("expand the machine PATH: %w", err)
	}

	exists := func(path string) bool {
		info, err := os.Stat(path)

		return err == nil && info.Mode().IsRegular()
	}

	for _, tool := range missingWindowsTools(expanded, exists) {
		fmt.Fprintf(log, "warning: %s.exe is not on the machine PATH, which is the only PATH the service sees; "+
			"install ffmpeg for all users (winget install --scope machine Gyan.FFmpeg) or add its bin folder to "+
			"the system PATH\n", tool)
	}

	return nil
}

// stopService asks the service to stop and waits until it has.
func stopService(ctx context.Context, service *mgr.Service) error {
	status, err := service.Query()
	if err != nil {
		return fmt.Errorf("query the %s service: %w", windowsServiceName, err)
	}

	if status.State == svc.Stopped {
		return nil
	}

	if status.State != svc.StopPending {
		_, err := service.Control(svc.Stop)
		if err != nil && !errors.Is(err, windows.ERROR_SERVICE_NOT_ACTIVE) {
			return fmt.Errorf("stop the %s service: %w", windowsServiceName, err)
		}
	}

	deadline := time.Now().Add(windowsStopWait)

	for time.Now().Before(deadline) {
		status, err := service.Query()
		if err != nil {
			return fmt.Errorf("query the %s service: %w", windowsServiceName, err)
		}

		if status.State == svc.Stopped {
			return nil
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(defaultPoll):
		}
	}

	return fmt.Errorf("the %s service did not stop within %s", windowsServiceName, windowsStopWait)
}

func startService(service *mgr.Service) error {
	err := service.Start()
	if err != nil && !errors.Is(err, windows.ERROR_SERVICE_ALREADY_RUNNING) {
		return fmt.Errorf("start the %s service: %w", windowsServiceName, err)
	}

	return nil
}

func (w *windowsService) Uninstall(ctx context.Context, purge bool) error {
	err := withService(controlAccess, true, func(service *mgr.Service) error {
		if err := stopService(ctx, service); err != nil {
			return err
		}

		if err := service.Delete(); err != nil {
			return fmt.Errorf("delete the %s service: %w", windowsServiceName, err)
		}

		return nil
	})
	if err != nil {
		return err
	}

	// The state first: a binary still in use must not stop a purge.
	if purge {
		if err := w.runner.RemoveAll(w.paths.state); err != nil {
			return err
		}
	}

	err = editMachinePath(func(path string) string {
		return withoutPathEntry(path, w.paths.binDir)
	})
	if err != nil {
		return err
	}

	return w.removeBinaries()
}

// removeBinaries deletes the binary directory. Windows refuses to delete a
// running executable, this uninstall's own included, but lets it be renamed:
// it is moved aside and, with the directory, deleted at the next restart.
func (w *windowsService) removeBinaries() error {
	removeErr := w.runner.RemoveAll(w.paths.binDir)
	if removeErr == nil {
		return nil
	}

	// 1. Rename the in-use binary aside; a failure here is not an in-use exe.
	aside := w.paths.binary + ".removed"
	if err := os.Rename(w.paths.binary, aside); err != nil {
		return errors.Join(removeErr, err)
	}

	// 2. Everything else in the directory goes now.
	entries, err := os.ReadDir(w.paths.binDir)
	if err != nil {
		return fmt.Errorf("remove %s: %w", w.paths.binDir, err)
	}

	for _, entry := range entries {
		path := filepath.Join(w.paths.binDir, entry.Name())
		if strings.EqualFold(path, aside) {
			continue
		}

		if err := os.RemoveAll(path); err != nil {
			return fmt.Errorf("remove %s: %w", path, err)
		}
	}

	// 3. The file, then its now empty directory, at the next restart.
	for _, path := range []string{
		aside,
		w.paths.binDir,
	} {
		if err := deleteAtRestart(path); err != nil {
			return err
		}
	}

	return nil
}

// deleteAtRestart has Windows delete path when it next starts.
func deleteAtRestart(path string) error {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return fmt.Errorf("schedule %s for removal: %w", path, err)
	}

	if err := windows.MoveFileEx(name, nil, windows.MOVEFILE_DELAY_UNTIL_REBOOT); err != nil {
		return fmt.Errorf("schedule %s for removal at restart: %w", path, err)
	}

	return nil
}

// Binary is the executable the registered service command line starts.
func (w *windowsService) Binary(context.Context) (string, error) {
	var binary string

	err := withService(queryAccess, false, func(service *mgr.Service) error {
		config, err := service.Config()
		if err != nil {
			return fmt.Errorf("read the %s service: %w", windowsServiceName, err)
		}

		args, err := windows.DecomposeCommandLine(config.BinaryPathName)
		if err != nil {
			return fmt.Errorf("the %s service command line: %w", windowsServiceName, err)
		}

		if len(args) == 0 {
			return fmt.Errorf("the %s service has an empty command line", windowsServiceName)
		}

		binary = args[0]

		return nil
	})

	return binary, err
}

func (w *windowsService) Start(context.Context) error {
	return withService(controlAccess, false, startService)
}

func (w *windowsService) Stop(ctx context.Context) error {
	return withService(controlAccess, false, func(service *mgr.Service) error {
		return stopService(ctx, service)
	})
}

func (w *windowsService) Restart(ctx context.Context) error {
	return withService(controlAccess, false, func(service *mgr.Service) error {
		if err := stopService(ctx, service); err != nil {
			return err
		}

		return startService(service)
	})
}

func (w *windowsService) Status(context.Context) (Status, error) {
	var status Status

	err := withService(queryAccess, false, func(service *mgr.Service) error {
		current, err := service.Query()
		if err != nil {
			return fmt.Errorf("query the %s service: %w", windowsServiceName, err)
		}

		status = Status{
			Running: current.State == svc.Running,
			PID:     int(current.ProcessId),
			State:   stateName(current.State),
		}

		return nil
	})

	return status, err
}

func stateName(state svc.State) string {
	switch state {
	case svc.Stopped:
		return "stopped"
	case svc.StartPending:
		return "starting"
	case svc.StopPending:
		return "stopping"
	case svc.Running:
		return "running"
	case svc.ContinuePending:
		return "continuing"
	case svc.PausePending:
		return "pausing"
	case svc.Paused:
		return "paused"
	default:
		return fmt.Sprintf("state %d", state)
	}
}

// Logs copies the last lines of worker.log, then with follow polls it for
// more until ctx ends. The log sits in the locked state directory, so this
// needs an elevated prompt.
func (w *windowsService) Logs(ctx context.Context, out io.Writer, follow bool) error {
	installed := func(*mgr.Service) error {
		return nil
	}

	if err := withService(queryAccess, false, installed); err != nil {
		return err
	}

	file, err := os.Open(w.paths.log)
	if err != nil {
		return fmt.Errorf("open the log: %w", err)
	}
	defer file.Close()

	offset, err := tailOffset(file, logTailLines)
	if err != nil {
		return fmt.Errorf("read the log: %w", err)
	}

	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return fmt.Errorf("read the log: %w", err)
	}

	for {
		if _, err := io.Copy(out, file); err != nil {
			return fmt.Errorf("read the log: %w", err)
		}

		if !follow {
			return nil
		}

		select {
		case <-ctx.Done():
			return nil
		case <-time.After(logPollEvery):
		}
	}
}

// tailOffset is the offset of the last lines lines of file.
func tailOffset(file *os.File, lines int) (int64, error) {
	info, err := file.Stat()
	if err != nil {
		return 0, err
	}

	buffer := make([]byte, 64<<10)
	end := info.Size()
	newlines := 0

	for end > 0 {
		size := min(int64(len(buffer)), end)
		start := end - size

		if _, err := file.ReadAt(buffer[:size], start); err != nil {
			return 0, err
		}

		for i := size - 1; i >= 0; i-- {
			if buffer[i] != '\n' {
				continue
			}

			// The file's own last newline ends the last line, so one more
			// than lines marks where they start.
			newlines++
			if newlines > lines {
				return start + i + 1, nil
			}
		}

		end = start
	}

	return 0, nil
}

func (w *windowsService) ReadSettings(context.Context) (Settings, error) {
	var settings Settings

	err := withService(queryAccess, false, func(service *mgr.Service) error {
		config, err := service.Config()
		if err != nil {
			return fmt.Errorf("read the %s service: %w", windowsServiceName, err)
		}

		args, err := windows.DecomposeCommandLine(config.BinaryPathName)
		if err != nil {
			return fmt.Errorf("the %s service command line: %w", windowsServiceName, err)
		}

		if len(args) == 0 {
			return fmt.Errorf("the %s service has an empty command line", windowsServiceName)
		}

		settings, err = parseRunArgs(args[1:])

		return err
	})

	return settings, err
}

func (w *windowsService) WriteSettings(ctx context.Context, settings Settings) error {
	if err := validate(settings); err != nil {
		return err
	}

	roots, err := windowsRoots(settings.Roots)
	if err != nil {
		return err
	}

	settings.Roots = roots
	config := newWindowsConfig(w.paths, settings)

	return withService(controlAccess, false, func(service *mgr.Service) error {
		if err := updateCommandLine(service, config, nil); err != nil {
			return err
		}

		if err := stopService(ctx, service); err != nil {
			return err
		}

		return startService(service)
	})
}
