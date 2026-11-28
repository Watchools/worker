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

	"golang.org/x/sys/windows"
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

	// 3. The service, then the state directory locked to it.
	plan.add(
		fmt.Sprintf("create the %s service as %s: %s", windowsServiceName, windowsAccount, commandLineOf(config)),
		func(context.Context) error {
			return createOrUpdate(config)
		},
	)

	plan.mkdir(w.paths.state, 0o755)
	plan.add(
		"restrict "+w.paths.state+" to SYSTEM, Administrators and "+windowsAccount,
		func(context.Context) error {
			return secureState(w.paths.state)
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

// secureState gives the state directory, which holds the worker token, a
// protected DACL: SYSTEM, Administrators and the service's virtual account,
// inherited by everything below it. The service SID resolves only once the
// service exists, so this runs after createOrUpdate.
func secureState(state string) error {
	sid, _, _, err := windows.LookupSID("", windowsAccount)
	if err != nil {
		return fmt.Errorf("look up %s: %w", windowsAccount, err)
	}

	descriptor, err := windows.SecurityDescriptorFromString(
		"D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;" + sid.String() + ")",
	)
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
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil,
		nil,
		dacl,
		nil,
	)
	if err != nil {
		return fmt.Errorf("restrict %s: %w", state, err)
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

	if err := w.runner.RemoveAll(w.paths.binDir); err != nil {
		return err
	}

	if purge {
		return w.runner.RemoveAll(w.paths.state)
	}

	return nil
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
