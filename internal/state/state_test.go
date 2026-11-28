package state

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
)

func sampleState(t *testing.T, dir string) *State {
	t.Helper()

	st, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	st.WorkerID = "9d2f6c1e-4b7a-4c55-9e0d-2a8b3f71c6d4"
	st.Token = "secret-token"
	st.CloudKeys = []CloudKey{
		{Kid: "e1b1a5f9e8f9e14f", Pub: "DcPTJIRklYtV6-s4rMKRYdgG1kwGE1H6UvflVZg4n3E"},
	}
	st.ClockOffset = -42
	st.Folders = []Folder{
		{ID: "0c7e3b52-1a9d-4f60-8b2e-5d4c9a1f7e38", Path: "/Volumes/Media/Movies"},
	}
	st.Roots = []string{"/Volumes/Media"}

	return st
}

func TestLoadMissingFileGivesZeroState(t *testing.T) {
	st, err := Load(t.TempDir())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if st.WorkerID != "" || st.Token != "" || len(st.CloudKeys) != 0 || len(st.Folders) != 0 {
		t.Fatalf("expected a zero state, got %+v", st)
	}
}

func TestSaveThenLoadRoundTrips(t *testing.T) {
	dir := t.TempDir()
	want := sampleState(t, dir)

	if err := want.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}

	got, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if !reflect.DeepEqual(got, want) {
		t.Fatalf("round trip differs:\n got %+v\nwant %+v", got, want)
	}
}

func TestSaveCreatesMissingDirAndLeavesNoTempFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested", "state")
	st := sampleState(t, dir)

	if err := st.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}

	if len(entries) != 1 || entries[0].Name() != FileName {
		t.Fatalf("expected only %s in the state dir, got %v", FileName, entries)
	}
}

func TestSaveRestrictsFileMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file modes do not apply")
	}

	dir := t.TempDir()
	st := sampleState(t, dir)

	if err := st.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}

	info, err := os.Stat(filepath.Join(dir, FileName))
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}

	if info.Mode().Perm() != 0o600 {
		t.Fatalf("state file holds the worker token, mode is %v", info.Mode().Perm())
	}
}

func TestLoadCorruptFileReturnsError(t *testing.T) {
	dir := t.TempDir()

	if err := os.WriteFile(filepath.Join(dir, FileName), []byte("{not json"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	if _, err := Load(dir); err == nil {
		t.Fatal("expected an error for a corrupt state file")
	}
}

func TestWipeRemovesFileResetsFieldsAndKeepsRoots(t *testing.T) {
	dir := t.TempDir()
	st := sampleState(t, dir)

	if err := st.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}

	if err := st.Wipe(); err != nil {
		t.Fatalf("Wipe: %v", err)
	}

	if _, err := os.Stat(filepath.Join(dir, FileName)); !os.IsNotExist(err) {
		t.Fatalf("expected the state file gone, Stat err = %v", err)
	}

	if st.WorkerID != "" || st.Token != "" || st.ClockOffset != 0 || len(st.CloudKeys) != 0 || len(st.Folders) != 0 {
		t.Fatalf("expected paired fields reset, got %+v", st)
	}

	if !reflect.DeepEqual(st.Roots, []string{"/Volumes/Media"}) {
		t.Fatalf("Roots must survive a wipe, got %v", st.Roots)
	}
}

func TestDormantSurvivesARestartAndAWipeClearsIt(t *testing.T) {
	dir := t.TempDir()
	st := sampleState(t, dir)

	if err := st.Wipe(); err != nil {
		t.Fatalf("Wipe: %v", err)
	}

	st.Dormant = true
	if err := st.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}

	got, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if !got.Dormant || got.Token != "" || !reflect.DeepEqual(got.Roots, []string{"/Volumes/Media"}) {
		t.Fatalf("loaded %+v, want a dormant state with the roots and no token", got)
	}

	if err := got.Wipe(); err != nil {
		t.Fatalf("Wipe: %v", err)
	}

	if got.Dormant {
		t.Fatal("a wipe must reset Dormant with the pairing")
	}
}

func TestWipeWithoutFileIsNotAnError(t *testing.T) {
	st, err := Load(t.TempDir())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if err := st.Wipe(); err != nil {
		t.Fatalf("Wipe: %v", err)
	}
}

func TestSaveAfterWipeWritesAgain(t *testing.T) {
	dir := t.TempDir()
	st := sampleState(t, dir)

	if err := st.Wipe(); err != nil {
		t.Fatalf("Wipe: %v", err)
	}

	st.WorkerID = "w-9"
	if err := st.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}

	got, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if got.WorkerID != "w-9" {
		t.Fatalf("expected worker w-9, got %q", got.WorkerID)
	}
}
