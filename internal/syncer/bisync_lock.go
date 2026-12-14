package syncer

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const maxLockBytes = 16 << 10
const activeLockMessage = "Another synchronization process still holds this task's lock. The task will retry automatically after it exits."
const unknownLockMessage = "The synchronization lock could not be verified. The task is paused to protect both folders; check the lock before retrying."

// New bisync versions replace the initial numeric PID with a renewable JSON
// record. A timeout alone never grants permission to replace live history.
func lockPID(path string, raw []byte) (int, error) {
	text := strings.TrimSpace(string(raw))
	if strings.HasPrefix(text, "{") {
		var lock struct {
			Session, PID             string
			TimeRenewed, TimeExpires time.Time
		}
		if json.Unmarshal(raw, &lock) != nil || lock.Session != strings.TrimSuffix(path, ".lck") || lock.TimeRenewed.IsZero() || !lock.TimeExpires.After(lock.TimeRenewed) {
			return 0, problem(unknownLockMessage)
		}
		text = lock.PID
	} else if len(raw) > 64 {
		return 0, problem(unknownLockMessage)
	}
	pid, err := strconv.ParseInt(text, 10, 32)
	if err != nil || pid <= 0 || strconv.FormatInt(pid, 10) != text {
		return 0, problem(unknownLockMessage)
	}
	return int(pid), nil
}

// A dead PID proves interruption, not that the old bisync history is usable.
// Keep the lock with that history until recoverHistory archives the directory.
func bisyncLocks(work string) (bool, error) {
	paths, err := filepath.Glob(filepath.Join(work, "*.lck"))
	if err != nil {
		return false, err
	}
	stale := false
	for _, path := range paths {
		file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			return false, problem(unknownLockMessage)
		}
		info, statErr := file.Stat()
		if statErr != nil || !info.Mode().IsRegular() {
			file.Close()
			return false, problem(unknownLockMessage)
		}
		raw, readErr := io.ReadAll(io.LimitReader(file, maxLockBytes+1))
		file.Close()
		if readErr != nil || len(raw) > maxLockBytes {
			return false, problem(unknownLockMessage)
		}
		pid, err := lockPID(path, raw)
		if err != nil {
			return false, err
		}
		err = syscall.Kill(pid, 0)
		if err == nil || errors.Is(err, syscall.EPERM) {
			return false, problem(activeLockMessage)
		}
		if !errors.Is(err, syscall.ESRCH) {
			return false, problem(unknownLockMessage)
		}
		stale = true
	}
	return stale, nil
}
