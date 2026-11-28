package service

import (
	"context"
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/windows/svc"
)

// IsService reports whether the service manager started this process.
func IsService() (bool, error) {
	return svc.IsWindowsService()
}

// RunAsService runs run under the service manager until run returns or the
// manager stops the service, which cancels run's context. Before run starts,
// os.Stdout and os.Stderr point at worker.log under %ProgramData%\Watchools
// Worker, so a logger built from os.Stderr inside run writes there. A run
// error is returned and reported to the manager as a failure, which its
// recovery action restarts.
func RunAsService(ctx context.Context, run func(context.Context) error) error {
	paths, err := thisWindowsPaths()
	if err != nil {
		return err
	}

	logFile, err := os.OpenFile(paths.log, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("service: open the log: %w", err)
	}
	defer logFile.Close()

	os.Stdout = logFile
	os.Stderr = logFile

	handler := &serviceHandler{
		ctx: ctx,
		run: run,
	}

	if err := svc.Run(windowsServiceName, handler); err != nil {
		return fmt.Errorf("service: %w", err)
	}

	return handler.err
}

// serviceHandler runs the worker for svc.Run and keeps its error.
type serviceHandler struct {
	ctx context.Context
	run func(context.Context) error
	err error
}

func (h *serviceHandler) Execute(
	_ []string,
	requests <-chan svc.ChangeRequest,
	status chan<- svc.Status,
) (bool, uint32) {
	status <- svc.Status{State: svc.StartPending}

	ctx, cancel := context.WithCancel(h.ctx)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- h.run(ctx)
	}()

	status <- svc.Status{
		State:   svc.Running,
		Accepts: svc.AcceptStop | svc.AcceptShutdown,
	}

	for {
		select {
		case err := <-done:
			return h.finish(err)
		case request := <-requests:
			switch request.Cmd {
			case svc.Interrogate:
				status <- request.CurrentStatus
			case svc.Stop, svc.Shutdown:
				status <- svc.Status{State: svc.StopPending}
				cancel()

				// A run that ends on the cancel it was asked for stopped cleanly.
				err := <-done
				if errors.Is(err, context.Canceled) {
					err = nil
				}

				return h.finish(err)
			}
		}
	}
}

// finish keeps err and turns it into the service exit code: 1 is a
// service-specific failure, which triggers the recovery action.
func (h *serviceHandler) finish(err error) (bool, uint32) {
	h.err = err
	if err != nil {
		return true, 1
	}

	return false, 0
}
