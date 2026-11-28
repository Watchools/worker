package runner

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/watchools/worker/internal/cloud"
)

// The bounds of the folder tree the app's folder browser reads, which are
// the cloud's limits on PUT /tree.
const (
	treeMaxDepth = 3
	treeMaxDirs  = 2000
	treeMaxRoots = 16
	treeMaxRel   = 1024
)

// treeDeadline bounds one walk of the roots; tests shorten it.
var treeDeadline = 30 * time.Second

// errTreeWalkBusy refuses a walk while an abandoned one is still stuck.
var errTreeWalkBusy = errors.New("the last walk of the roots has not returned yet")

// The filesystem calls walkTree makes. Tests swap them to block a ReadDir or
// to put a mount point where a test cannot mount one.
var (
	readDir  = os.ReadDir
	deviceOf = deviceID
)

// treeNode is a directory walkTree will read.
type treeNode struct {
	root   int
	rel    string
	abs    string
	depth  int
	device uint64
	known  bool
}

// walkTree lists the directories below each root, breadth first across all
// roots so a crowded first root cannot starve the others: at most three
// levels down and 2000 in total, relative and `/`-separated. It skips dot
// names and symlinks (never following one), lists a directory on another
// device than its parent (a mount point) without entering it, and skips a
// name the cloud could not take back as a path (invalid UTF-8, over 1024
// characters). A directory that cannot be read lists nothing. It returns
// ctx's error when ctx ends between two reads.
func walkTree(ctx context.Context, roots []string) ([]cloud.TreeRoot, error) {
	// 1. Every root is reported, an unreadable one with no directories, so
	// the cloud knows where folders may live.
	roots = roots[:min(len(roots), treeMaxRoots)]
	tree := make([]cloud.TreeRoot, len(roots))
	queue := make([]treeNode, 0, len(roots))

	for i, root := range roots {
		cleaned := filepath.Clean(root)
		device, known := deviceOf(cleaned)

		tree[i] = cloud.TreeRoot{Path: cleaned, Dirs: []string{}}
		queue = append(queue, treeNode{root: i, abs: cleaned, device: device, known: known})
	}

	// 2. Read level by level until the queue or the budget runs out.
	listed := 0

	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		node := queue[0]
		queue = queue[1:]

		entries, err := readDir(node.abs)
		if err != nil {
			continue
		}

		for _, entry := range entries {
			name := entry.Name()
			if !entry.IsDir() || strings.HasPrefix(name, ".") || !utf8.ValidString(name) {
				continue
			}

			rel := path.Join(node.rel, name)
			if len(rel) > treeMaxRel {
				continue
			}

			tree[node.root].Dirs = append(tree[node.root].Dirs, rel)

			listed++
			if listed == treeMaxDirs {
				return tree, nil
			}

			// 3. Descend only within the parent's device: a share mounted
			// below a root can be a whole NAS.
			if node.depth+1 == treeMaxDepth {
				continue
			}

			child := treeNode{root: node.root, rel: rel, abs: filepath.Join(node.abs, name), depth: node.depth + 1}
			child.device, child.known = deviceOf(child.abs)

			if node.known && child.known && child.device != node.device {
				continue
			}

			queue = append(queue, child)
		}
	}

	return tree, nil
}

// deviceID is the id of the device path lives on, where the platform's stat
// carries one (a Dev field: every unix); false elsewhere, which treats every
// directory as on its parent's device. Reflection reads the field because
// its type differs per unix (int32 on darwin, uint64 on linux) and Windows
// has none.
func deviceID(path string) (uint64, bool) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, false
	}

	sys := reflect.ValueOf(info.Sys())
	if sys.Kind() != reflect.Pointer || sys.IsNil() || sys.Elem().Kind() != reflect.Struct {
		return 0, false
	}

	dev := sys.Elem().FieldByName("Dev")

	switch {
	case dev.CanInt():
		return uint64(dev.Int()), true
	case dev.CanUint():
		return dev.Uint(), true
	default:
		return 0, false
	}
}

// startTreeUpload uploads the tree on its own goroutine and returns the
// channel it closes when done. A failure is logged: the next scan tries
// again.
func (r *Runner) startTreeUpload(ctx context.Context) chan struct{} {
	done := make(chan struct{})

	go func() {
		defer close(done)

		if err := r.uploadTree(ctx); err != nil && ctx.Err() == nil {
			r.log.Printf("Folder tree: %v", err)
		}
	}()

	return done
}

// uploadTree walks the roots and uploads the tree when it differs from the
// last one this pairing uploaded. A cloud without the route turns uploads off
// for the process, logged once. Only the poll loop's tree goroutine calls it,
// one at a time.
func (r *Runner) uploadTree(ctx context.Context) error {
	if r.treeOff.Load() {
		return nil
	}

	// 1. Walk within the deadline.
	roots, err := r.walkRoots(ctx)
	if err != nil {
		return err
	}

	// 2. Skip what the cloud already holds.
	encoded, err := json.Marshal(roots)
	if err != nil {
		return fmt.Errorf("encode the tree: %w", err)
	}

	hash := sha256.Sum256(encoded)
	if hash == r.treeHash {
		return nil
	}

	// 3. Upload; an older cloud is no failure.
	err = r.client.UploadTree(ctx, roots)
	if errors.Is(err, cloud.ErrTreeUnsupported) {
		r.treeOff.Store(true)
		r.log.Print("The cloud does not take the folder tree; no longer sending it.")

		return nil
	}

	if err != nil {
		return err
	}

	r.treeHash = hash

	return nil
}

// walkRoots runs walkTree on a goroutine of its own and gives up on it at
// treeDeadline. A ReadDir stuck in the kernel (a dead network share) cannot
// be cancelled, so the walk is abandoned rather than waited for; it ends at
// its next ctx check once the call returns, and until then no other walk
// starts, so at most one goroutine is ever stuck.
func (r *Runner) walkRoots(ctx context.Context) ([]cloud.TreeRoot, error) {
	if !r.treeWalking.CompareAndSwap(false, true) {
		return nil, errTreeWalkBusy
	}

	walkCtx, cancel := context.WithTimeout(ctx, treeDeadline)
	defer cancel()

	type result struct {
		roots []cloud.TreeRoot
		err   error
	}

	done := make(chan result, 1)
	roots := r.config.Roots

	go func() {
		tree, err := walkTree(walkCtx, roots)

		// Cleared before the send, so the caller never sees its own walk busy.
		r.treeWalking.Store(false)
		done <- result{roots: tree, err: err}
	}()

	select {
	case walked := <-done:
		return walked.roots, walked.err
	case <-walkCtx.Done():
		return nil, fmt.Errorf("walk the roots: %w", walkCtx.Err())
	}
}
