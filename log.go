package main

import (
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
)

const (
	logRotateSize = 1 << 20   // rotate to mt.log.1 above 1 MiB at startup
	logCopyLimit  = 512 << 10 // "Copy log" copies at most the last 512 KiB
)

var (
	logger       *log.Logger
	logPath      string
	logFile      *os.File
	logSessionAt int64 // file offset where this session's lines start
)

// stderrWriter never fails, so a closed terminal can't stop file logging.
type stderrWriter struct{}

func (stderrWriter) Write(p []byte) (int, error) {
	_, _ = os.Stderr.Write(p)
	return len(p), nil
}

// logDirs returns candidate log directories, most preferred first. Every
// candidate is absolute.
func logDirs() []string {
	var dirs []string
	if c, err := os.UserCacheDir(); err == nil && filepath.IsAbs(c) {
		dirs = append(dirs, filepath.Join(c, "mt"))
	}
	if r := os.Getenv("XDG_RUNTIME_DIR"); filepath.IsAbs(r) {
		dirs = append(dirs, filepath.Join(r, "mt"))
	}
	return append(dirs, filepath.Join(os.TempDir(), fmt.Sprintf("mt-%d", os.Getuid())))
}

// ensurePrivateDir creates dir (0700) and checks it is a real directory owned
// by us, so a pre-planted directory or symlink in /tmp can't redirect writes.
func ensurePrivateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return errors.New("not a directory")
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("owned by uid %d", st.Uid)
	}
	return nil
}

func openLog(dir string) (*os.File, string, error) {
	if err := ensurePrivateDir(dir); err != nil {
		return nil, "", err
	}
	p := filepath.Join(dir, "mt.log")
	if fi, err := os.Lstat(p); err == nil && fi.Mode().IsRegular() && fi.Size() > logRotateSize {
		_ = os.Rename(p, p+".1")
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, "", err
	}
	return f, p, nil
}

// initLog sets up a file-backed logger under the user's cache directory
// (falling back to $XDG_RUNTIME_DIR, then a per-user /tmp directory). Output
// is mirrored to stderr.
func initLog() {
	var w io.Writer = stderrWriter{}
	for _, dir := range logDirs() {
		f, p, err := openLog(dir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "mt: log dir %s unusable: %v\n", dir, err)
			continue
		}
		logFile, logPath = f, p
		if fi, err := f.Stat(); err == nil {
			logSessionAt = fi.Size()
		}
		w = io.MultiWriter(f, stderrWriter{})
		break
	}
	logger = log.New(w, "", log.LstdFlags|log.Lmicroseconds)
	logger.Printf("---- mt starting (pid=%d, go=%s, %s/%s) ----", os.Getpid(), runtime.Version(), runtime.GOOS, runtime.GOARCH)
	logger.Printf("log file: %q", logPath)
}

func logf(format string, args ...any) {
	if logger == nil {
		return
	}
	_ = logger.Output(2, fmt.Sprintf(format, args...))
}

// closeLog flushes and closes the log file. Call before os.Exit.
func closeLog() {
	if logFile != nil {
		_ = logFile.Sync()
		_ = logFile.Close()
		logFile = nil
	}
}

// readLog returns this session's log lines, capped to the last logCopyLimit
// bytes. Reads the file on demand; callers should stay off the UI goroutine.
func readLog() ([]byte, error) {
	if logPath == "" {
		return nil, errors.New("no log file is open")
	}
	f, err := os.Open(logPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	start := logSessionAt
	if fi.Size()-start > logCopyLimit {
		start = fi.Size() - logCopyLimit
	}
	if start < 0 || start > fi.Size() {
		start = 0
	}
	buf := make([]byte, fi.Size()-start)
	n, err := f.ReadAt(buf, start)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return buf[:n], nil
}
