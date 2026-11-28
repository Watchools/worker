package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/watchools/worker/internal/admin"
	"github.com/watchools/worker/internal/service"
)

const cloudProbeTimeout = 10 * time.Second

// tools are what the worker shells out to; none is needed to start, each
// loses something when it is missing.
var tools = []struct {
	name string
	lost string
}{
	{"ffmpeg", "video cannot be converted"},
	{"ffprobe", "files are indexed without codec details"},
	{"cloudflared", "the worker serves the LAN only"},
}

// doctor checks what the worker needs and prints one line per check. Only a
// failed check is a failing exit; a missing tool is a warning.
func (c *cli) doctor(args []string) int {
	flags := c.flags("doctor")
	c.adminFlag(flags)

	if code, done := parse(flags, args); done {
		return code
	}

	failed := false
	line := func(mark, format string, values ...any) {
		fmt.Fprintf(c.stdout, "[%s] %s\n", mark, fmt.Sprintf(format, values...))

		if mark == "FAIL" {
			failed = true
		}
	}

	// 1. Tools on PATH.
	for _, tool := range tools {
		path, err := c.lookPath(tool.name)
		if err != nil {
			line("warn", "%s not found on PATH: %s", tool.name, tool.lost)

			continue
		}

		line(" ok ", "%s: %s", tool.name, path)
	}

	// 2. What the service is installed with; a container has no service.
	settings, err := c.installedSettings()
	if err != nil {
		line("warn", "service settings: %v", err)
	}

	// 3. The daemon on its admin socket.
	roots := settings.Roots
	status, err := c.adminStatus()

	if err != nil {
		line("FAIL", "admin socket: %v", err)
	} else {
		line(" ok ", "admin socket: the worker answers (phase %s, %s)", status.Phase, status.Version)

		if len(roots) == 0 {
			roots = status.Roots
		}
	}

	// 4. The cloud.
	cloud := settings.Cloud
	if cloud == "" {
		cloud = envOr(cloudEnv, defaultCloud)
	}

	if err := c.probeCloud(c.ctx, cloud); err != nil {
		line("FAIL", "cloud %s: %v", cloud, err)
	} else {
		line(" ok ", "cloud %s answers", cloud)
	}

	// 5. Every root the worker may serve.
	if len(roots) == 0 {
		line("warn", "roots: unknown, no installed service and no running worker to ask")
	}

	for _, root := range roots {
		if err := readable(root); err != nil {
			line("FAIL", "root %s: %v%s", root, err, c.unreadableHint())

			continue
		}

		line(" ok ", "root %s is readable", root)
	}

	if failed {
		return exitFailure
	}

	return exitOK
}

// unreadableHint is what to check of a root doctor could not read. On
// Windows the service reaches a UNC share as the computer account, never as
// the person who typed the path.
func (c *cli) unreadableHint() string {
	if c.goos != "windows" {
		return ""
	}

	return "; if it is a UNC share, the share and its folders must grant the computer account " +
		`(<DOMAIN or WORKGROUP>\<PC name>$) or Everyone read access`
}

func (c *cli) installedSettings() (service.Settings, error) {
	svc, err := c.service()
	if err != nil {
		return service.Settings{}, err
	}

	settings, err := svc.ReadSettings(c.ctx)
	if err != nil {
		return service.Settings{}, err
	}

	return settings, nil
}

// adminStatus is the running worker's status, with the permission hint in
// the error when its socket is out of reach.
func (c *cli) adminStatus() (admin.StatusResponse, error) {
	client, err := c.dial(c.ctx, admin.DefaultPaths(c.adminPath))
	if errors.Is(err, os.ErrPermission) {
		return admin.StatusResponse{}, fmt.Errorf("no permission (log out and back in, or run with sudo): %w", err)
	}

	if err != nil {
		return admin.StatusResponse{}, err
	}

	return client.Status(c.ctx)
}

// readable opens root and reads one entry, which is what a scan needs.
func readable(root string) error {
	dir, err := os.Open(root)
	if err != nil {
		return err
	}

	defer dir.Close()

	if _, err := dir.Readdirnames(1); err != nil && !errors.Is(err, io.EOF) {
		return err
	}

	return nil
}

// probeCloud is nil when the cloud answers at all: any HTTP status is a
// reachable cloud, a dial or TLS failure is not.
func probeCloud(ctx context.Context, url string) error {
	ctx, cancel := context.WithTimeout(ctx, cloudProbeTimeout)
	defer cancel()

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}

	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return err
	}

	return response.Body.Close()
}
