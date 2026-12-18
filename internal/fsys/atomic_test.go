package fsys_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/fsys"
)

func TestWriteFileAtomic(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.toml")

	data := []byte("hello = true\n")
	if err := fsys.WriteFileAtomic(fsys.OSFS{}, path, data, 0o644); err != nil {
		t.Fatalf("WriteFileAtomic: %v", err)
	}

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading result: %v", err)
	}
	if string(got) != string(data) {
		t.Errorf("content = %q, want %q", got, data)
	}
}

func TestWriteFileAtomic_Overwrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.toml")

	// Write initial content.
	if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Overwrite atomically.
	data := []byte("new")
	if err := fsys.WriteFileAtomic(fsys.OSFS{}, path, data, 0o644); err != nil {
		t.Fatalf("WriteFileAtomic: %v", err)
	}

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "new" {
		t.Errorf("content = %q, want %q", got, "new")
	}

	// No temp files left behind.
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if e.Name() != "test.toml" {
			t.Errorf("leftover temp file: %s", e.Name())
		}
	}
}

func TestWriteFileIfChangedAtomic_SkipsMatchingContent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.toml")
	data := []byte("hello = true\n")

	if err := fsys.WriteFileAtomic(fsys.OSFS{}, path, data, 0o644); err != nil {
		t.Fatalf("WriteFileAtomic: %v", err)
	}
	past := time.Unix(123456789, 0)
	if err := os.Chtimes(path, past, past); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}

	if err := fsys.WriteFileIfChangedAtomic(fsys.OSFS{}, path, data, 0o644); err != nil {
		t.Fatalf("WriteFileIfChangedAtomic: %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Equal(past) {
		t.Fatalf("file was rewritten: modtime = %s, want %s", info.ModTime(), past)
	}
}

func TestWriteFileIfChangedAtomic_SkipsMatchingContentWhenModeDiffers(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.toml")
	data := []byte("hello = true\n")

	if err := fsys.WriteFileAtomic(fsys.OSFS{}, path, data, 0o644); err != nil {
		t.Fatalf("WriteFileAtomic: %v", err)
	}
	past := time.Unix(123456789, 0)
	if err := os.Chtimes(path, past, past); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}

	if err := fsys.WriteFileIfChangedAtomic(fsys.OSFS{}, path, data, 0o755); err != nil {
		t.Fatalf("WriteFileIfChangedAtomic: %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Equal(past) {
		t.Fatalf("file was rewritten: modtime = %s, want %s", info.ModTime(), past)
	}
	if info.Mode().Perm() != 0o644 {
		t.Fatalf("mode = %v, want unchanged 0644", info.Mode().Perm())
	}
}

func TestWriteFileIfChangedAtomic_ReplacesMatchingSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.toml")
	link := filepath.Join(dir, "link.toml")
	data := []byte("hello = true\n")

	if err := os.WriteFile(target, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	if err := fsys.WriteFileIfChangedAtomic(fsys.OSFS{}, link, data, 0o644); err != nil {
		t.Fatalf("WriteFileIfChangedAtomic: %v", err)
	}

	info, err := os.Lstat(link)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("matching symlink was preserved, want replacement with regular file")
	}
}

func TestWriteFileIfContentOrModeChangedAtomic_RepairsModeMismatch(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "script.sh")
	data := []byte("#!/bin/sh\n")

	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := fsys.WriteFileIfContentOrModeChangedAtomic(fsys.OSFS{}, path, data, 0o755); err != nil {
		t.Fatalf("WriteFileIfContentOrModeChangedAtomic: %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("mode = %v, want 0755", info.Mode().Perm())
	}
}

func TestWriteFileIfContentOrModeChangedAtomic_RepairsSpecialModeBits(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "script.sh")
	data := []byte("#!/bin/sh\n")

	if err := os.WriteFile(path, data, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o4755); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSetuid == 0 {
		t.Skipf("filesystem did not preserve setuid bit in test mode: %v", info.Mode())
	}

	if err := fsys.WriteFileIfContentOrModeChangedAtomic(fsys.OSFS{}, path, data, 0o755); err != nil {
		t.Fatalf("WriteFileIfContentOrModeChangedAtomic: %v", err)
	}

	info, err = os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSetuid != 0 {
		t.Fatalf("setuid bit was not repaired: mode = %v", info.Mode())
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("mode = %v, want 0755", info.Mode().Perm())
	}
}

func TestWriteFileIfContentOrModeChangedAtomic_ReplacesMatchingSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.sh")
	link := filepath.Join(dir, "link.sh")
	data := []byte("#!/bin/sh\n")

	if err := os.WriteFile(target, data, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	if err := fsys.WriteFileIfContentOrModeChangedAtomic(fsys.OSFS{}, link, data, 0o755); err != nil {
		t.Fatalf("WriteFileIfContentOrModeChangedAtomic: %v", err)
	}

	info, err := os.Lstat(link)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("matching symlink was preserved, want replacement with regular file")
	}
}

func TestWriteFileIfContentOrModeChangedAtomic_LstatsBeforeRead(t *testing.T) {
	fake := fsys.NewFake()
	fake.Files["/target.sh"] = []byte("#!/bin/sh\n")
	fake.Symlinks["/link.sh"] = "/target.sh"

	if err := fsys.WriteFileIfContentOrModeChangedAtomic(fake, "/link.sh", []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("WriteFileIfContentOrModeChangedAtomic: %v", err)
	}

	for i, call := range fake.Calls {
		if call.Method == "Lstat" && call.Path == "/link.sh" {
			return
		}
		if call.Method == "ReadFile" && call.Path == "/link.sh" {
			t.Fatalf("ReadFile called before Lstat at call %d: %+v", i, fake.Calls)
		}
	}
	t.Fatalf("Lstat(/link.sh) not called; calls=%+v", fake.Calls)
}

func TestWriteFileIfContentOrModeChangedAtomic_FakeSkipsMatchingContentAndMode(t *testing.T) {
	fake := fsys.NewFake()
	data := []byte("hello = true\n")

	if err := fsys.WriteFileIfContentOrModeChangedAtomic(fake, "/test.toml", data, 0o644); err != nil {
		t.Fatalf("initial WriteFileIfContentOrModeChangedAtomic: %v", err)
	}
	fake.Calls = nil

	if err := fsys.WriteFileIfContentOrModeChangedAtomic(fake, "/test.toml", data, 0o644); err != nil {
		t.Fatalf("second WriteFileIfContentOrModeChangedAtomic: %v", err)
	}

	for _, call := range fake.Calls {
		if call.Method == "WriteFile" || call.Method == "Rename" || call.Method == "Chmod" {
			t.Fatalf("matching fake file should not be rewritten; calls=%+v", fake.Calls)
		}
	}
}

func TestWriteFileAtomic_SweepsDeadPIDOrphans(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "config.yaml")

	deadPID := unusedPID(t)
	deadOrphan := fmt.Sprintf("%s.tmp.%d.di258fvm6o6j", target, deadPID)
	if err := os.WriteFile(deadOrphan, nil, 0o644); err != nil {
		t.Fatalf("seed dead orphan: %v", err)
	}

	livePID := os.Getpid()
	liveOrphan := fmt.Sprintf("%s.tmp.%d.di258dn070o5", target, livePID)
	if err := os.WriteFile(liveOrphan, nil, 0o644); err != nil {
		t.Fatalf("seed live orphan: %v", err)
	}

	siblingOrphan := filepath.Join(dir, "other.json.tmp."+fmt.Sprint(deadPID)+".di258gflei66")
	if err := os.WriteFile(siblingOrphan, nil, 0o644); err != nil {
		t.Fatalf("seed sibling orphan: %v", err)
	}

	if err := fsys.WriteFileAtomic(fsys.OSFS{}, target, []byte("ok"), 0o644); err != nil {
		t.Fatalf("WriteFileAtomic: %v", err)
	}

	if _, err := os.Stat(deadOrphan); !os.IsNotExist(err) {
		t.Errorf("dead-PID orphan still present: stat err = %v", err)
	}
	if _, err := os.Stat(liveOrphan); err != nil {
		t.Errorf("live-PID orphan unexpectedly removed: stat err = %v", err)
	}
	if _, err := os.Stat(siblingOrphan); err != nil {
		t.Errorf("unrelated-basename orphan unexpectedly swept: stat err = %v", err)
	}
}

func TestWriteFileAtomic_PreservesUnparseablePeers(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "config.yaml")

	deadPID := unusedPID(t)
	noise := []string{
		target + ".tmp.notapid.suffix",
		target + ".tmp.",
		target + ".tmp",
		target + ".bak",
		filepath.Join(dir, "config.yaml.swp"),
		fmt.Sprintf("%s.tmp.%d.not-base36!", target, deadPID),
	}
	for _, name := range noise {
		if err := os.WriteFile(name, nil, 0o644); err != nil {
			t.Fatalf("seed %s: %v", name, err)
		}
	}

	if err := fsys.WriteFileAtomic(fsys.OSFS{}, target, []byte("ok"), 0o644); err != nil {
		t.Fatalf("WriteFileAtomic: %v", err)
	}

	for _, name := range noise {
		if _, err := os.Stat(name); err != nil {
			t.Errorf("preserved peer %s was removed: %v", name, err)
		}
	}
}

// unusedPID returns a PID large enough to be reasonably absent on the host.
// On Linux the default pid_max is 4194304; 4_000_001 leaves room without
// straddling that ceiling. The test fails closed if /proc says the PID is
// alive (extremely unlikely under test).
func unusedPID(t *testing.T) int {
	t.Helper()
	for _, candidate := range []int{4_000_001, 3_999_999, 999_999} {
		if _, err := os.Stat(fmt.Sprintf("/proc/%d", candidate)); os.IsNotExist(err) {
			return candidate
		}
	}
	t.Skip("no unused PID candidate found on this host")
	return 0
}

// methodsOf lists the recorded call methods in order, ignoring reads.
func methodsOf(f *fsys.Fake) []string {
	var out []string
	for _, c := range f.Calls {
		switch c.Method {
		case "WriteFile", "Chmod", "SyncFile", "Rename", "SyncDir":
			out = append(out, c.Method)
		}
	}
	return out
}

func TestWriteFileAtomicDurable_SyncsFileBeforeRenameAndDirectoryAfter(t *testing.T) {
	f := fsys.NewFake()
	f.Dirs["/city/.gc/nudges"] = true
	path := "/city/.gc/nudges/state.json"
	if err := fsys.WriteFileAtomicDurable(f, path, []byte("{}\n"), 0o644); err != nil {
		t.Fatalf("WriteFileAtomicDurable: %v", err)
	}
	want := []string{"WriteFile", "Chmod", "SyncFile", "Rename", "SyncDir"}
	got := methodsOf(f)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("call order = %v, want %v", got, want)
	}
	var synced string
	for _, c := range f.Calls {
		switch c.Method {
		case "SyncFile":
			synced = c.Path
			if c.Path == path {
				t.Errorf("synced the final path, want the temp file")
			}
		case "SyncDir":
			if c.Path != "/city/.gc/nudges" {
				t.Errorf("SyncDir(%q), want the parent directory", c.Path)
			}
		}
	}
	if synced == "" || string(f.Files[path]) != "{}\n" {
		t.Errorf("content = %q, synced temp = %q", f.Files[path], synced)
	}
}

func TestWriteFileAtomic_DoesNotSync(t *testing.T) {
	f := fsys.NewFake()
	f.Dirs["/d"] = true
	if err := fsys.WriteFileAtomic(f, "/d/x", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, c := range f.Calls {
		if c.Method == "SyncFile" || c.Method == "SyncDir" {
			t.Errorf("plain WriteFileAtomic called %s", c.Method)
		}
	}
}

func TestWriteFileAtomicDurable_FileSyncFailureLeavesTargetUntouched(t *testing.T) {
	f := fsys.NewFake()
	f.Dirs["/d"] = true
	f.Files["/d/x"] = []byte("old")
	boom := errors.New("disk on fire")
	// The temp name is not known up front: fail every SyncFile.
	failing := &syncFailFS{Fake: f, err: boom}
	err := fsys.WriteFileAtomicDurable(failing, "/d/x", []byte("new"), 0o644)
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want %v", err, boom)
	}
	if string(f.Files["/d/x"]) != "old" {
		t.Errorf("target = %q, want old content kept", f.Files["/d/x"])
	}
	for name := range f.Files {
		if name != "/d/x" {
			t.Errorf("temp file %s left behind", name)
		}
	}
}

type syncFailFS struct {
	*fsys.Fake
	err error
}

func (s *syncFailFS) SyncFile(string) error { return s.err }

func TestWriteFileAtomicDurable_DirectorySyncFailureIsReported(t *testing.T) {
	f := fsys.NewFake()
	f.Dirs["/d"] = true
	boom := errors.New("dir sync failed")
	f.Errors["/d"] = boom
	err := fsys.WriteFileAtomicDurable(f, "/d/x", []byte("new"), 0o644)
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want %v", err, boom)
	}
	var committed *fsys.CommittedWriteError
	if !errors.As(err, &committed) {
		t.Fatalf("err = %T %v, want *fsys.CommittedWriteError", err, err)
	}
	if committed.Path != "/d" {
		t.Errorf("CommittedWriteError.Path = %q, want /d", committed.Path)
	}
	if string(f.Files["/d/x"]) != "new" {
		t.Errorf("content = %q: the rename already happened", f.Files["/d/x"])
	}
}

// bareFS hides the Syncer methods of the wrapped file system.
type bareFS struct{ fsys.FS }

func TestWriteFileAtomicDurable_RefusesAFileSystemThatCannotSync(t *testing.T) {
	f := fsys.NewFake()
	f.Dirs["/d"] = true
	err := fsys.WriteFileAtomicDurable(bareFS{f}, "/d/x", []byte("x"), 0o644)
	if !errors.Is(err, fsys.ErrSyncUnsupported) {
		t.Fatalf("err = %v, want ErrSyncUnsupported", err)
	}
	if _, ok := f.Files["/d/x"]; ok || len(f.Calls) != 0 {
		t.Errorf("wrote anyway: files=%v calls=%v", f.Files, f.Calls)
	}
}

func TestWriteFileAtomicDurable_OSFS(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	if err := fsys.WriteFileAtomicDurable(fsys.OSFS{}, path, []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := fsys.WriteFileAtomicDurable(fsys.OSFS{}, path, []byte("two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "two\n" {
		t.Fatalf("read = %q, %v", got, err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("directory has %d entries, want only state.json", len(entries))
	}
	if err := (fsys.OSFS{}).SyncFile(filepath.Join(dir, "missing")); err == nil {
		t.Error("SyncFile of a missing file succeeded")
	}
}
