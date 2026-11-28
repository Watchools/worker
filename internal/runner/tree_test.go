package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/watchools/worker/internal/cloud"
	"github.com/watchools/worker/internal/state"
)

// treeJSON is the wire form of roots, for comparing a walk or an upload.
func treeJSON(t *testing.T, roots any) string {
	t.Helper()

	encoded, err := json.Marshal(roots)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	return string(encoded)
}

// uploadedTrees returns the wire form of each PUT /tree body so far.
func (h *harness) uploadedTrees() []string {
	h.cloud.mu.Lock()
	defer h.cloud.mu.Unlock()

	trees := make([]string, 0, len(h.cloud.trees))
	for _, body := range h.cloud.trees {
		trees = append(trees, treeJSON(h.t, body))
	}

	return trees
}

// blockReadDir makes the first ReadDir block until the returned release is
// called; every other call reads the disk. calls counts every call.
func blockReadDir(t *testing.T) (release func(), calls *atomic.Int32) {
	t.Helper()

	gate := make(chan struct{})
	calls = &atomic.Int32{}

	readDir = func(path string) ([]os.DirEntry, error) {
		if calls.Add(1) == 1 {
			<-gate
		}

		return os.ReadDir(path)
	}

	var once atomic.Bool

	release = func() {
		if once.CompareAndSwap(false, true) {
			close(gate)
		}
	}

	// Cleanups run last in, first out: release, then restore.
	t.Cleanup(func() {
		readDir = os.ReadDir
	})
	t.Cleanup(release)

	return release, calls
}

func TestTreeWalkKeepsThreeLevelsOfRealDirectoriesInsideTheRoots(t *testing.T) {
	// 1. Five levels, a dot directory, a link to /, a file, and a second root.
	movies := t.TempDir()
	shows := t.TempDir()

	mkdir(t, filepath.Join(movies, "Action", "1990s", "Heat", "Extras", "Deleted"))
	mkdir(t, filepath.Join(movies, ".hidden", "Inside"))
	mkdir(t, filepath.Join(movies, "Drama"))
	mkdir(t, filepath.Join(shows, "Lost"))

	if err := os.Symlink("/", filepath.Join(movies, "Everything")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	if err := os.WriteFile(filepath.Join(movies, "Ronin.mkv"), []byte("film"), 0o644); err != nil {
		t.Fatalf("write film: %v", err)
	}

	// 2. Each root lists its directories breadth first, at most three levels down.
	roots, err := walkTree(t.Context(), []string{movies, shows})
	if err != nil {
		t.Fatalf("walkTree: %v", err)
	}

	want := []cloud.TreeRoot{
		{
			Path: movies,
			Dirs: []string{
				"Action",
				"Drama",
				"Action/1990s",
				"Action/1990s/Heat",
			},
		},
		{
			Path: shows,
			Dirs: []string{
				"Lost",
			},
		},
	}

	if treeJSON(t, roots) != treeJSON(t, want) {
		t.Fatalf("walkTree = %s, want %s", treeJSON(t, roots), treeJSON(t, want))
	}
}

func TestTreeWalkStopsAtTwoThousandDirectories(t *testing.T) {
	root := t.TempDir()

	for i := range 50 {
		for j := range 50 {
			mkdir(t, filepath.Join(root, fmt.Sprintf("d%02d", i), fmt.Sprintf("e%02d", j)))
		}
	}

	roots, err := walkTree(t.Context(), []string{root})
	if err != nil {
		t.Fatalf("walkTree: %v", err)
	}

	dirs := roots[0].Dirs
	if len(dirs) != 2000 || dirs[0] != "d00" || dirs[49] != "d49" || dirs[50] != "d00/e00" {
		t.Fatalf("walkTree listed %d dirs starting %q, want 2000, the first level first", len(dirs), dirs[:3])
	}
}

func TestTreeWalkListsAMountPointWithoutDescendingIntoIt(t *testing.T) {
	root := t.TempDir()
	mount := mkdir(t, filepath.Join(root, "Share"))
	mkdir(t, filepath.Join(mount, "Films"))
	mkdir(t, filepath.Join(root, "Local", "Films"))

	deviceOf = func(path string) (uint64, bool) {
		if path == mount || strings.HasPrefix(path, mount+string(filepath.Separator)) {
			return 2, true
		}

		return 1, true
	}
	t.Cleanup(func() {
		deviceOf = deviceID
	})

	roots, err := walkTree(t.Context(), []string{root})
	if err != nil {
		t.Fatalf("walkTree: %v", err)
	}

	if got := fmt.Sprint(roots[0].Dirs); got != "[Local Share Local/Films]" {
		t.Fatalf("dirs = %s, want the mount point listed and not entered", got)
	}
}

func TestTreeWalkGivesUpAtTheDeadlineWhileReadDirBlocks(t *testing.T) {
	root := t.TempDir()
	mkdir(t, filepath.Join(root, "Movies"))

	release, calls := blockReadDir(t)
	h := newHarness(t, root)
	r := h.directRunner()

	previous := treeDeadline
	treeDeadline = 50 * time.Millisecond
	t.Cleanup(func() {
		treeDeadline = previous
	})

	// 1. The walk is abandoned at the deadline, and nothing is uploaded.
	started := time.Now()
	if err := r.uploadTree(t.Context()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("uploadTree err = %v, want the deadline", err)
	}

	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("uploadTree took %s, want it back at the deadline", elapsed)
	}

	// 2. While the abandoned walk is stuck in the kernel, no second one starts.
	if err := r.uploadTree(t.Context()); err == nil || calls.Load() != 1 {
		t.Fatalf("second uploadTree err = %v, ReadDir calls %d; want it refused while one is stuck", err, calls.Load())
	}

	if trees := h.uploadedTrees(); len(trees) != 0 {
		t.Fatalf("trees = %v, want none uploaded", trees)
	}

	// 3. Once the stuck call returns, the next walk uploads.
	release()

	deadline := time.Now().Add(10 * time.Second)
	for r.treeWalking.Load() {
		if time.Now().After(deadline) {
			t.Fatal("the abandoned walk never ended")
		}

		time.Sleep(time.Millisecond)
	}

	treeDeadline = previous
	if err := r.uploadTree(t.Context()); err != nil || len(h.uploadedTrees()) != 1 {
		t.Fatalf("uploadTree err = %v, trees %v; want one upload", err, h.uploadedTrees())
	}
}

func TestTreeUploadSkipsATreeTheCloudAlreadyHas(t *testing.T) {
	root := t.TempDir()
	mkdir(t, filepath.Join(root, "Movies"))

	h := newHarness(t, root)
	r := h.directRunner()

	// 1. Two walks of the same tree upload once.
	for range 2 {
		if err := r.uploadTree(t.Context()); err != nil {
			t.Fatalf("uploadTree: %v", err)
		}
	}

	want := treeJSON(t, map[string]any{
		"roots": []map[string]any{
			{"path": root, "dirs": []string{"Movies"}},
		},
	})

	if trees := h.uploadedTrees(); len(trees) != 1 || trees[0] != want {
		t.Fatalf("trees = %v, want one %s", trees, want)
	}

	// 2. A new directory makes the next walk upload again.
	mkdir(t, filepath.Join(root, "Shows"))

	if err := r.uploadTree(t.Context()); err != nil {
		t.Fatalf("uploadTree: %v", err)
	}

	if trees := h.uploadedTrees(); len(trees) != 2 || !strings.Contains(trees[1], `"Shows"`) {
		t.Fatalf("trees = %v, want a second upload with Shows", trees)
	}

	// 3. A new pairing has never had the tree.
	r.activate()

	if err := r.uploadTree(t.Context()); err != nil || len(h.uploadedTrees()) != 3 {
		t.Fatalf("uploadTree err = %v, trees %d; want the new pairing uploaded", err, len(h.uploadedTrees()))
	}
}

func TestTreeUploadsStopForTheProcessOnACloudWithoutTheRoute(t *testing.T) {
	root := t.TempDir()
	mkdir(t, filepath.Join(root, "Movies"))

	h := newHarness(t, root)
	h.cloud.treeStatus = 404
	r := h.directRunner()

	// 1. The 404 is no failure: the cloud predates the tree.
	if err := r.uploadTree(t.Context()); err != nil {
		t.Fatalf("uploadTree: %v", err)
	}

	// 2. A changed tree, even in a new pairing, is never sent again.
	mkdir(t, filepath.Join(root, "Shows"))
	r.activate()

	if err := r.uploadTree(t.Context()); err != nil {
		t.Fatalf("uploadTree: %v", err)
	}

	if trees := h.uploadedTrees(); len(trees) != 1 {
		t.Fatalf("trees = %d, want the one refused attempt", len(trees))
	}

	if lines := strings.Count(h.logs.String(), "\n"); lines != 1 || !strings.Contains(h.logs.String(), "tree") {
		t.Fatalf("logs = %q, want one line about the tree", h.logs.String())
	}
}

func TestTreeWalkStuckInReadDirDoesNotDelayThePoll(t *testing.T) {
	root := t.TempDir()
	mkdir(t, filepath.Join(root, "Movies"))

	release, calls := blockReadDir(t)
	h := newHarness(t, root)

	stop := h.start()

	// 1. The walk is stuck, and the poll loop goes on.
	h.cloud.waitFor(func(f *fakeCloud) bool {
		return calls.Load() == 1 && len(f.polls) >= 4
	})

	if trees := h.uploadedTrees(); len(trees) != 0 {
		t.Fatalf("trees = %v, want none while the walk is stuck", trees)
	}

	// 2. Released, the walk finishes and uploads.
	release()
	h.cloud.waitFor(func(f *fakeCloud) bool {
		return len(f.trees) == 1
	})

	if err := stop(); err != nil {
		t.Fatalf("Run: %v", err)
	}
}

func TestTreeIsUploadedAfterPairingAndAfterAScanThatChangedIt(t *testing.T) {
	root := t.TempDir()
	movies := mkdir(t, filepath.Join(root, "Movies"))

	h := newHarness(t, root)
	h.config.Prober = &countingProber{}

	queue := func(command map[string]any) {
		h.cloud.mu.Lock()
		defer h.cloud.mu.Unlock()

		h.cloud.batches = append(h.cloud.batches, []map[string]any{command})
	}

	stop := h.start()

	// 1. The pairing uploads the tree.
	h.cloud.waitFor(func(f *fakeCloud) bool {
		return len(f.trees) == 1
	})

	// 2. A scan after a new directory uploads it again.
	mkdir(t, filepath.Join(root, "Shows"))
	queue(setFolders("c-folders", state.Folder{ID: "f-in", Path: movies}))

	h.cloud.waitFor(func(f *fakeCloud) bool {
		return len(f.trees) == 2
	})

	// 3. A scan of an unchanged tree uploads nothing.
	queue(map[string]any{"id": "c-scan", "type": "scan", "payload": map[string]any{}})

	var mark int
	h.cloud.waitFor(func(f *fakeCloud) bool {
		if len(f.acks) < 2 {
			return false
		}

		if mark == 0 {
			mark = len(f.polls)
		}

		return len(f.polls) >= mark+3
	})

	if err := stop(); err != nil {
		t.Fatalf("Run: %v", err)
	}

	trees := h.uploadedTrees()
	first := treeJSON(t, map[string]any{
		"roots": []map[string]any{
			{"path": root, "dirs": []string{"Movies"}},
		},
	})
	second := treeJSON(t, map[string]any{
		"roots": []map[string]any{
			{"path": root, "dirs": []string{"Movies", "Shows"}},
		},
	})

	if len(trees) != 2 || trees[0] != first || trees[1] != second {
		t.Fatalf("trees = %v, want %s then %s", trees, first, second)
	}
}
