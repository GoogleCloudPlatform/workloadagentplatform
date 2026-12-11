//go:build !windows

/*
Copyright 2026 Google LLC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    https://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package log

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"go.uber.org/zap/zapcore"
)

func TestSetupLoggingForOTE_RejectsSymlinkFIFOAndSetsMode0640(t *testing.T) {
	t.Cleanup(SetupLoggingForTest)
	tmpDir := t.TempDir()

	regularLog := filepath.Join(tmpDir, "regular.log")
	gotParams := SetupLoggingForOTE("test-agent", "status", Parameters{
		OSType:      "linux",
		Level:       zapcore.InfoLevel,
		LogFileName: regularLog,
	})
	if gotParams.LogFileName != regularLog {
		t.Fatalf("SetupLoggingForOTE() LogFileName = %q, want %q", gotParams.LogFileName, regularLog)
	}
	Logger.Info("regular ote log entry")
	_ = Logger.Sync()
	fi, err := os.Stat(regularLog)
	if err != nil {
		t.Fatalf("os.Stat(%q) failed: %v", regularLog, err)
	}
	if got := fi.Mode().Perm(); got != 0640 {
		t.Errorf("os.Stat(%q).Mode().Perm() = %04o, want 0640", regularLog, got)
	}
	data, err := os.ReadFile(regularLog)
	if err != nil {
		t.Fatalf("os.ReadFile(%q) failed: %v", regularLog, err)
	}
	if !strings.Contains(string(data), "regular ote log entry") {
		t.Errorf("os.ReadFile(%q) = %q, want to contain log message", regularLog, string(data))
	}

	// Both absolute and relative file symlinks must be rejected without modifying target.
	targetFile := filepath.Join(tmpDir, "target")
	if err := os.WriteFile(targetFile, []byte("original"), 0600); err != nil {
		t.Fatalf("os.WriteFile(%q) failed: %v", targetFile, err)
	}
	absSymlinkLog := filepath.Join(tmpDir, "abs-status.log")
	if err := os.Symlink(targetFile, absSymlinkLog); err != nil {
		t.Fatalf("os.Symlink(%q, %q) failed: %v", targetFile, absSymlinkLog, err)
	}
	relSymlinkLog := filepath.Join(tmpDir, "rel-status.log")
	if err := os.Symlink("target", relSymlinkLog); err != nil {
		t.Fatalf("os.Symlink(%q, %q) failed: %v", "target", relSymlinkLog, err)
	}

	// Ensure rejecting a symlink does not cause lumberjack to fall back to
	// os.TempDir()/<processname>-lumberjack.log.
	lumberjackFallback := filepath.Join(os.TempDir(), filepath.Base(os.Args[0])+"-lumberjack.log")
	_ = os.Remove(lumberjackFallback)

	for _, symlinkLog := range []string{absSymlinkLog, relSymlinkLog} {
		gotParams = SetupLoggingForOTE("test-agent", "status", Parameters{
			OSType:      "linux",
			Level:       zapcore.InfoLevel,
			LogFileName: symlinkLog,
		})
		if gotParams.LogFileName != "" {
			t.Errorf("SetupLoggingForOTE(%q) LogFileName = %q, want empty", symlinkLog, gotParams.LogFileName)
		}
		Logger.Info("symlink rejection fallback test")
	}
	if _, err := os.Stat(lumberjackFallback); !os.IsNotExist(err) {
		t.Errorf("lumberjack fallback log %q was created on empty LogFileName, want console fallback", lumberjackFallback)
	}
	targetInfo, err := os.Stat(targetFile)
	if err != nil {
		t.Fatalf("os.Stat(%q) failed: %v", targetFile, err)
	}
	if got := targetInfo.Mode().Perm(); got != 0600 {
		t.Errorf("os.Stat(%q).Mode().Perm() = %04o, want 0600", targetFile, got)
	}
	targetData, err := os.ReadFile(targetFile)
	if err != nil {
		t.Fatalf("os.ReadFile(%q) failed: %v", targetFile, err)
	}
	if string(targetData) != "original" {
		t.Errorf("os.ReadFile(%q) = %q, want %q", targetFile, string(targetData), "original")
	}

	// Both absolute and relative symlinked parent/ancestor directories must be rejected.
	realDir := filepath.Join(tmpDir, "real-dir")
	if err := os.Mkdir(realDir, 0750); err != nil {
		t.Fatalf("os.Mkdir(%q) failed: %v", realDir, err)
	}
	absSymlinkDir := filepath.Join(tmpDir, "abs-link-dir")
	if err := os.Symlink(realDir, absSymlinkDir); err != nil {
		t.Fatalf("os.Symlink(%q, %q) failed: %v", realDir, absSymlinkDir, err)
	}
	relSymlinkDir := filepath.Join(tmpDir, "rel-link-dir")
	if err := os.Symlink("real-dir", relSymlinkDir); err != nil {
		t.Fatalf("os.Symlink(%q, %q) failed: %v", "real-dir", relSymlinkDir, err)
	}
	for _, linkDir := range []string{absSymlinkDir, relSymlinkDir} {
		for _, p := range []string{
			filepath.Join(linkDir, "status.log"),
			filepath.Join(linkDir, "nested", "status.log"),
		} {
			gotParams = SetupLoggingNoFollow(Parameters{
				OSType:      "linux",
				Level:       zapcore.InfoLevel,
				LogFileName: p,
			})
			if gotParams.LogFileName != "" {
				t.Errorf("SetupLoggingNoFollow(%q) LogFileName = %q, want empty", p, gotParams.LogFileName)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(realDir, "nested")); !os.IsNotExist(err) {
		t.Errorf("SetupLoggingNoFollow() created directory through symlinked ancestor")
	}

	// Pre-created FIFO at file or directory component must be rejected without blocking.
	fifoLog := filepath.Join(tmpDir, "fifo.log")
	if err := syscall.Mkfifo(fifoLog, 0600); err != nil {
		t.Fatalf("syscall.Mkfifo(%q) failed: %v", fifoLog, err)
	}
	gotParams = SetupLoggingForOTE("test-agent", "status", Parameters{
		OSType:      "linux",
		Level:       zapcore.InfoLevel,
		LogFileName: fifoLog,
	})
	if gotParams.LogFileName != "" {
		t.Errorf("SetupLoggingForOTE(%q) LogFileName for FIFO = %q, want empty", fifoLog, gotParams.LogFileName)
	}

	fifoDir := filepath.Join(tmpDir, "fifo-dir")
	if err := syscall.Mkfifo(fifoDir, 0600); err != nil {
		t.Fatalf("syscall.Mkfifo(%q) failed: %v", fifoDir, err)
	}
	fifoChildLog := filepath.Join(fifoDir, "status.log")
	gotParams = SetupLoggingNoFollow(Parameters{
		OSType:      "linux",
		Level:       zapcore.InfoLevel,
		LogFileName: fifoChildLog,
	})
	if gotParams.LogFileName != "" {
		t.Errorf("SetupLoggingNoFollow(%q) LogFileName for FIFO dir = %q, want empty", fifoChildLog, gotParams.LogFileName)
	}
}

func TestSafeRotatingLogWriter_RotatesAndBoundsBackups(t *testing.T) {
	tmpDir := t.TempDir()
	logPath := filepath.Join(tmpDir, "backint.log")
	w, err := openRotatingLogWriterNoFollow(logPath, 0640, 20, 2)
	if err != nil {
		t.Fatalf("openRotatingLogWriterNoFollow(%q) failed: %v", logPath, err)
	}
	defer w.Close()

	entries := []string{
		"entry-1-1234567890\n",
		"entry-2-1234567890\n",
		"entry-3-1234567890\n",
		"entry-4-1234567890\n",
	}
	for _, entry := range entries {
		if _, err := w.Write([]byte(entry)); err != nil {
			t.Fatalf("w.Write(%q) failed: %v", entry, err)
		}
	}
	if err := w.Sync(); err != nil {
		t.Fatalf("w.Sync() failed: %v", err)
	}

	for _, p := range []string{logPath, logPath + ".1", logPath + ".2"} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatalf("os.Stat(%q) failed: %v", p, err)
		}
		if got := fi.Mode().Perm(); got != 0640 {
			t.Errorf("os.Stat(%q).Mode().Perm() = %04o, want 0640", p, got)
		}
	}
	if _, err := os.Stat(logPath + ".3"); !os.IsNotExist(err) {
		t.Errorf("os.Stat(%q) err = %v, want NotExist (maxBackups=2)", logPath+".3", err)
	}
	gotCurrent, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("os.ReadFile(%q) failed: %v", logPath, err)
	}
	if string(gotCurrent) != entries[3] {
		t.Errorf("os.ReadFile(%q) = %q, want %q", logPath, string(gotCurrent), entries[3])
	}
}

func TestOpenLogWriterNoFollow_OwnershipAndDirPermissions(t *testing.T) {
	tmpDir := t.TempDir()

	// World-writable non-sticky ancestor must be rejected.
	worldAnc := filepath.Join(tmpDir, "world-anc")
	if err := os.Mkdir(worldAnc, 0700); err != nil {
		t.Fatalf("os.Mkdir(%q) failed: %v", worldAnc, err)
	}
	if err := os.Chmod(worldAnc, 0777); err != nil {
		t.Fatalf("os.Chmod(%q, 0777) failed: %v", worldAnc, err)
	}
	childDir := filepath.Join(worldAnc, "owned-child")
	if err := os.Mkdir(childDir, 0700); err != nil {
		t.Fatalf("os.Mkdir(%q) failed: %v", childDir, err)
	}
	if w, err := openLogWriterNoFollow(filepath.Join(childDir, "app.log"), 0640); err == nil {
		_ = w.Close()
		t.Errorf("openLogWriterNoFollow() with world-writable non-sticky ancestor succeeded, want error")
	}

	// Sticky world-writable ancestor with owned non-world-writable child succeeds.
	if err := os.Chmod(worldAnc, os.ModeSticky|0777); err != nil {
		t.Fatalf("os.Chmod(%q, sticky|0777) failed: %v", worldAnc, err)
	}
	w, err := openLogWriterNoFollow(filepath.Join(childDir, "app.log"), 0640)
	if err != nil {
		t.Fatalf("openLogWriterNoFollow() under sticky ancestor failed: %v", err)
	}
	_ = w.Close()

	// World-writable leaf directory (even with sticky bit) must be rejected.
	if w, err := openLogWriterNoFollow(filepath.Join(worldAnc, "leaf.log"), 0640); err == nil {
		_ = w.Close()
		t.Errorf("openLogWriterNoFollow() directly in sticky world-writable leaf dir succeeded, want error")
	}

	// Directory or pre-created regular file owned by another UID must be rejected.
	origGeteuid := logGeteuid
	t.Cleanup(func() { logGeteuid = origGeteuid })

	precreatedDir := filepath.Join(tmpDir, "other-owner")
	if err := os.Mkdir(precreatedDir, 0700); err != nil {
		t.Fatalf("os.Mkdir(%q) failed: %v", precreatedDir, err)
	}
	precreatedFile := filepath.Join(precreatedDir, "precreated.log")
	if err := os.WriteFile(precreatedFile, []byte("untrusted"), 0600); err != nil {
		t.Fatalf("os.WriteFile(%q) failed: %v", precreatedFile, err)
	}

	// Simulate running as another UID (e.g. root euid=0 or another user) while
	// directory/file are owned by the test user's actual UID.
	fakeUID := os.Geteuid() + 1
	if os.Geteuid() != 0 {
		fakeUID = 0
	}
	logGeteuid = func() int { return fakeUID }

	if w, err := openLogWriterNoFollow(precreatedFile, 0640); err == nil {
		_ = w.Close()
		t.Errorf("openLogWriterNoFollow(%q) with mismatched directory UID succeeded, want error", precreatedFile)
	}

	// Also verify openRegularFileInDir rejects a file with mismatched UID directly
	// without modifying its mode or contents.
	dirFD, err := os.Open(precreatedDir)
	if err != nil {
		t.Fatalf("os.Open(%q) failed: %v", precreatedDir, err)
	}
	defer dirFD.Close()
	if f, _, err := openRegularFileInDir(int(dirFD.Fd()), "precreated.log", precreatedFile, 0640); err == nil {
		_ = f.Close()
		t.Errorf("openRegularFileInDir(%q) with mismatched file UID succeeded, want error", precreatedFile)
	}
	fi, err := os.Stat(precreatedFile)
	if err != nil {
		t.Fatalf("os.Stat(%q) failed: %v", precreatedFile, err)
	}
	if got := fi.Mode().Perm(); got != 0600 {
		t.Errorf("precreated file mode = %04o, want unchanged 0600", got)
	}
}
