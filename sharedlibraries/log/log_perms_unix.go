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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

const (
	defaultOTELogMaxSizeBytes = 25 * 1024 * 1024 // 25 MB, matching lumberjack
	defaultOTELogMaxBackups   = 3
)

var logGeteuid = os.Geteuid

func validateDirFD(fd int, dirPath string, euid uint32, isLeaf bool) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return fmt.Errorf("log directory %q is not a directory", dirPath)
	}
	if st.Uid != euid && st.Uid != 0 {
		return fmt.Errorf("log directory %q is owned by uid %d, want %d or 0", dirPath, st.Uid, euid)
	}
	if isLeaf {
		// Reject any world-writable leaf directory (even sticky directories such
		// as /tmp) so other local users cannot collide with log or rotated files.
		if st.Mode&0002 != 0 {
			return fmt.Errorf("log directory %q is world-writable (mode %04o)", dirPath, uint32(st.Mode)&07777)
		}
	} else if st.Mode&0002 != 0 && st.Mode&unix.S_ISVTX == 0 {
		return fmt.Errorf("log ancestor directory %q is world-writable without sticky bit (mode %04o)", dirPath, uint32(st.Mode)&07777)
	}
	return nil
}

// openOrCreateDirFDNoFollow walks dir component by component using
// openat(O_RDONLY|O_DIRECTORY|O_NOFOLLOW|O_CLOEXEC) and mkdirat, refusing both
// absolute and relative symlinks, avoiding blocking on FIFOs, and verifying
// directory ownership and safe permissions at every directory component.
func openOrCreateDirFDNoFollow(dir string, mode os.FileMode) (int, error) {
	cleanDir := filepath.Clean(dir)
	if runtime.GOOS == "darwin" {
		// Account for standard macOS system symlinks (/var -> /private/var,
		// /tmp -> /private/tmp) while still rejecting symlinks below them.
		for _, prefix := range []string{"/var", "/tmp"} {
			if cleanDir == prefix || strings.HasPrefix(cleanDir, prefix+"/") {
				cleanDir = "/private" + cleanDir
				break
			}
		}
	}

	euid := uint32(logGeteuid())
	var (
		dirFD int
		rel   string
		err   error
	)
	if filepath.IsAbs(cleanDir) {
		dirFD, err = unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		rel = strings.TrimPrefix(cleanDir, "/")
	} else {
		dirFD, err = unix.Open(".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		rel = cleanDir
	}
	if err != nil {
		return -1, err
	}

	var parts []string
	if rel != "" && rel != "." {
		for _, part := range strings.Split(rel, string(filepath.Separator)) {
			if part == "" || part == "." {
				continue
			}
			parts = append(parts, part)
		}
	}

	if err := validateDirFD(dirFD, cleanDir, euid, len(parts) == 0); err != nil {
		_ = unix.Close(dirFD)
		return -1, err
	}

	for i, part := range parts {
		nextFD, err := unix.Openat(dirFD, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if errors.Is(err, unix.ENOENT) {
			if mkErr := unix.Mkdirat(dirFD, part, uint32(mode)); mkErr != nil && !errors.Is(mkErr, unix.EEXIST) {
				_ = unix.Close(dirFD)
				return -1, mkErr
			}
			nextFD, err = unix.Openat(dirFD, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		}
		if err != nil {
			_ = unix.Close(dirFD)
			return -1, err
		}
		_ = unix.Close(dirFD)
		dirFD = nextFD
		if err := validateDirFD(dirFD, cleanDir, euid, i == len(parts)-1); err != nil {
			_ = unix.Close(dirFD)
			return -1, err
		}
	}
	return dirFD, nil
}

func openRegularFileInDir(dirFD int, base, fullPath string, mode os.FileMode) (*os.File, int64, error) {
	fd, err := unix.Openat(dirFD, base, unix.O_CREAT|unix.O_WRONLY|unix.O_APPEND|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, uint32(mode))
	if err != nil {
		return nil, 0, err
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		return nil, 0, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		_ = unix.Close(fd)
		return nil, 0, fmt.Errorf("log path %q is not a regular file", fullPath)
	}
	if euid := uint32(logGeteuid()); st.Uid != euid {
		_ = unix.Close(fd)
		return nil, 0, fmt.Errorf("log path %q is owned by uid %d, want %d", fullPath, st.Uid, euid)
	}
	if err := unix.Fchmod(fd, uint32(mode)); err != nil {
		_ = unix.Close(fd)
		return nil, 0, err
	}
	return os.NewFile(uintptr(fd), fullPath), int64(st.Size), nil
}

type safeRotatingLogWriter struct {
	mu         sync.Mutex
	dirFD      int
	base       string
	fullPath   string
	mode       os.FileMode
	maxSize    int64
	maxBackups int
	file       *os.File
	size       int64
}

func (w *safeRotatingLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return 0, os.ErrClosed
	}
	if w.maxSize > 0 && w.size > 0 && w.size+int64(len(p)) > w.maxSize {
		if err := w.rotateLocked(); err != nil {
			return 0, err
		}
	}
	n, err := w.file.Write(p)
	w.size += int64(n)
	return n, err
}

func (w *safeRotatingLogWriter) rotateLocked() error {
	if w.dirFD < 0 {
		return os.ErrClosed
	}
	if w.maxBackups > 0 {
		for i := w.maxBackups - 1; i >= 1; i-- {
			oldName := fmt.Sprintf("%s.%d", w.base, i)
			newName := fmt.Sprintf("%s.%d", w.base, i+1)
			_ = unix.Renameat(w.dirFD, oldName, w.dirFD, newName)
		}
		if err := unix.Renameat(w.dirFD, w.base, w.dirFD, w.base+".1"); err != nil && !errors.Is(err, unix.ENOENT) {
			return err
		}
	} else {
		_ = unix.Unlinkat(w.dirFD, w.base, 0)
	}
	f, size, err := openRegularFileInDir(w.dirFD, w.base, w.fullPath, w.mode)
	if err != nil {
		return err
	}
	oldFile := w.file
	w.file = f
	w.size = size
	if oldFile != nil {
		_ = oldFile.Close()
	}
	return nil
}

func (w *safeRotatingLogWriter) Sync() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return nil
	}
	return w.file.Sync()
}

func (w *safeRotatingLogWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	var firstErr error
	if w.file != nil {
		firstErr = w.file.Close()
		w.file = nil
	}
	if w.dirFD >= 0 {
		if err := unix.Close(w.dirFD); err != nil && firstErr == nil {
			firstErr = err
		}
		w.dirFD = -1
	}
	return firstErr
}

// openLogWriterNoFollow safely opens or creates a regular log file at path
// without following symlinks in any directory component or the filename,
// without blocking on FIFOs, enforces mode on the opened descriptor, and
// performs size-bounded rotation via openat/renameat on the verified dirfd.
func openLogWriterNoFollow(path string, mode os.FileMode) (safeLogWriter, error) {
	return openRotatingLogWriterNoFollow(path, mode, defaultOTELogMaxSizeBytes, defaultOTELogMaxBackups)
}

func openRotatingLogWriterNoFollow(path string, mode os.FileMode, maxSize int64, maxBackups int) (safeLogWriter, error) {
	if path == "" {
		return nil, nil
	}
	cleanPath := filepath.Clean(path)
	dir := filepath.Dir(cleanPath)
	base := filepath.Base(cleanPath)
	if base == "" || base == "." || base == ".." || base == string(filepath.Separator) {
		return nil, fmt.Errorf("invalid log path %q", path)
	}

	dirMode := os.FileMode(0700)
	if logGeteuid() == 0 {
		dirMode = 0750
	}
	dirFD, err := openOrCreateDirFDNoFollow(dir, dirMode)
	if err != nil {
		return nil, err
	}

	f, size, err := openRegularFileInDir(dirFD, base, cleanPath, mode)
	if err != nil {
		_ = unix.Close(dirFD)
		return nil, err
	}
	return &safeRotatingLogWriter{
		dirFD:      dirFD,
		base:       base,
		fullPath:   cleanPath,
		mode:       mode,
		maxSize:    maxSize,
		maxBackups: maxBackups,
		file:       f,
		size:       size,
	}, nil
}
