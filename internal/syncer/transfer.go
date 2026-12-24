package syncer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/PaNasMs/module-sdk/maintenance"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

var errRotated = errors.New("token rotated")
var errFolderBusy = errors.New("local folder busy")
var errPaused = errors.New("task paused")

const legacyRecoveryMessage = "Two-way sync history requires recovery. Preserve both folders and create a new task with an empty destination; automatic reset is disabled."

const recoveryMessage = "Two-way sync history will be rebuilt automatically from the cloud; local changes will be backed up."

const transferSizeMessage = "A transferred file failed its size check. The task will retry automatically."

const maxDelete = "5000"

func personalDrive(a Account) bool {
	return a.Provider == "onedrive" && strings.HasPrefix(a.Identity, "personal:")
}

func bisyncLimit(a Account) string {
	// The bundled bisync accepts a percentage. Plain sync still takes a file count.
	if personalDrive(a) {
		return "50"
	}
	return maxDelete
}

func transferCommand(a Account, flags, args []string) *exec.Cmd {
	if personalDrive(a) {
		// Re-exec the running worker, even if an upgrade replaced its on-disk path.
		argv := append([]string{"onedrive-transfer", "--onedrive-upload-cutoff", "4M"}, flags...)
		if args[0] == "bisync" && !slices.Contains(args, "--resync") {
			// Keep the conflict names and plain diagnostics the resolver verifies.
			// Count a promoted version as a rename when applying the deletion limit.
			argv = append(argv, args[0], "--track-renames", "--max-delete-renames-aware",
				"--color", "NEVER", "--conflict-loser", "pathname", "--conflict-suffix", ".path1,.path2")
			args = args[1:]
		}
		return exec.Command("/proc/self/exe", append(argv, args...)...)
	}
	flags = append(flags, "--drive-skip-gdocs", "--drive-skip-shortcuts")
	return exec.Command("rclone", append(flags, args...)...)
}

type Runner func(context.Context, Account, []string, func() error) ([]byte, error)

func (e *Engine) run(ctx context.Context, a Account, args []string, check func() error) ([]byte, error) {
	setProgressPhase(ctx, commandPhase(args))
	if e.Runner != nil {
		return e.Runner(ctx, a, args, check)
	}
	return e.runProcess(ctx, a, args, check)
}

type limitedBuffer struct {
	sync.Mutex
	b        bytes.Buffer
	limit    int
	overflow bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.Lock()
	defer b.Unlock()
	n := len(p)
	left := b.limit - b.b.Len()
	if len(p) > left {
		p = p[:left]
		b.overflow = true
	}
	_, _ = b.b.Write(p)
	return n, nil
}
func (b *limitedBuffer) Exceeded() bool { b.Lock(); defer b.Unlock(); return b.overflow }
func (e *Engine) runProcess(ctx context.Context, a Account, args []string, check func() error) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 24*time.Hour)
	defer cancel()
	config, cleanup, err := e.refreshConfig(ctx, a)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	argv := []string{"--config", config, "--cache-dir", filepath.Join(e.Root, "cache"), "--contimeout", "15s", "--timeout", "60s", "--retries", "1", "--low-level-retries", "2"}
	progress := progressFrom(ctx)
	if progress != nil {
		argv = append(argv, "--use-json-log", "--stats", "1s", "--stats-log-level", "NOTICE")
	}
	cmd := transferCommand(a, argv, args)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	out := &limitedBuffer{limit: 32 << 20}
	logs := &limitedBuffer{limit: 4 << 20}
	cmd.Stdout = out
	cmd.Stderr = logs
	var stream *progressLog
	if progress != nil {
		stream = &progressLog{progress: progress, logs: logs}
		cmd.Stderr = stream
	}
	if err := cmd.Start(); err != nil {
		return nil, problem("Cannot start rclone. Check that the module dependencies are installed.")
	}
	done := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		if stream != nil {
			stream.flush()
		}
		done <- err
	}()
	stop := func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			<-done
		}
	}
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	nextCheck := time.Now()
	for {
		select {
		case err := <-done:
			if out.Exceeded() || logs.Exceeded() {
				return nil, problem("Cloud output exceeds the supported limit")
			}
			if err != nil {
				diagnostic := redactTransferLog(logs.b.String())
				if token, ok := e.cachedToken(a.ID); ok && token.Access.AccessToken != "" {
					diagnostic = strings.ReplaceAll(diagnostic, token.Access.AccessToken, "[redacted]")
				}
				_ = atomicFile(filepath.Join(e.Root, a.ID+".last-error.log"), []byte(diagnostic))
				if personalDrive(a) && strings.Contains(diagnostic, invalidVaultHandle) {
					if args[0] == "lsjson" && args[1] == "cloud:" && slices.Contains(args, "-R") {
						if name := vaultFromLog(diagnostic); name != "" {
							return nil, &vaultListingError{name}
						}
					}
					return nil, problem(inaccessibleOneDrive)
				}
				return nil, transferFailure(logs.b.String())
			}
			if args[0] == "bisync" && progress != nil && (a.Policy == "cloud" || a.Policy == "local") {
				return logs.b.Bytes(), nil
			}
			return out.b.Bytes(), nil
		case <-ctx.Done():
			stop()
			return nil, ctx.Err()
		case <-ticker.C:
			if out.Exceeded() || logs.Exceeded() {
				stop()
				return nil, problem("Cloud output exceeds the supported limit")
			}
			if time.Now().Before(nextCheck) {
				continue
			}
			nextCheck = time.Now().Add(time.Second)
			if check != nil {
				if err := check(); err != nil {
					stop()
					return nil, err
				}
			}
			_, err := e.ensure(ctx, a, false)
			if err != nil {
				stop()
				return nil, err
			}
		}
	}
}

var transferSecrets = regexp.MustCompile(`(?i)(bearer\s+|(?:access_token|refresh_token|client_secret)["']?\s*[:=]\s*["']?)[^\s"'&,}]+`)
var transferURLs = regexp.MustCompile(`https?://[^\s"'<>]+`)

func redactTransferText(text string) string {
	text = transferSecrets.ReplaceAllString(text, "${1}[redacted]")
	return transferURLs.ReplaceAllString(text, "[endpoint]")
}

func redactLogValue(value any) any {
	switch v := value.(type) {
	case string:
		return redactTransferText(v)
	case []any:
		for i := range v {
			v[i] = redactLogValue(v[i])
		}
	case map[string]any:
		for key, item := range v {
			switch strings.ToLower(key) {
			case "access_token", "refresh_token", "client_secret":
				v[key] = "[redacted]"
			default:
				v[key] = redactLogValue(item)
			}
		}
	}
	return value
}

func redactTransferLog(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		var value any
		if json.Unmarshal([]byte(line), &value) == nil {
			raw, _ := json.Marshal(redactLogValue(value))
			lines[i] = string(raw)
		} else {
			lines[i] = redactTransferText(line)
		}
	}
	return strings.Join(lines, "\n")
}

const genericTransferError = "Cloud operation failed. Check account access, folder availability and quota; reconnect if necessary."

var retryStatus = regexp.MustCompile(`(?m)(?:^\s*|\b(?:http(?:/[0-9.]+)?(?: error| status)?|status(?: code)?|error|code)[:= ]+)(?:429|502|503)\b|\b(?:429 too many requests|502 bad gateway|503 service unavailable)\b`)

func transferFailure(log string) error {
	lines := strings.Split(log, "\n")
	for i, line := range lines {
		var entry struct {
			Msg   string
			Error string
		}
		if strings.HasPrefix(strings.TrimSpace(line), "{") && json.Unmarshal([]byte(line), &entry) == nil {
			lines[i] = entry.Msg + "\n" + entry.Error
		}
	}
	text := strings.ToLower(strings.Join(lines, "\n"))
	switch {
	case strings.Contains(text, "prior lock file found"):
		return problem(activeLockMessage)
	case strings.Contains(text, "max-delete"), strings.Contains(text, "all files were changed"), strings.Contains(text, "too many deletes"):
		return problem("Safety check stopped the task: too many files changed or were deleted. Review both folders before retrying.")
	case strings.Contains(text, "must run --resync"), strings.Contains(text, "cannot find prior"), strings.Contains(text, "run --resync to recover"), strings.Contains(text, "differences found") && strings.Contains(text, "failed to check"):
		return problem(recoveryMessage)
	case strings.Contains(text, "corrupted on transfer: sizes differ"):
		return problem(transferSizeMessage)
	case strings.Contains(text, "invalid_grant"), strings.Contains(text, "unauthorized"), strings.Contains(text, "invalid_access_token"):
		return problem("Account authorization expired or access was denied. Reconnect the account.")
	case strings.Contains(text, "ratelimitexceeded"), strings.Contains(text, "connection reset"), strings.Contains(text, "temporary failure"), strings.Contains(text, "unexpected eof"), retryStatus.MatchString(text), strings.Contains(text, "timeout"), strings.Contains(text, "connection refused"), strings.Contains(text, "no such host"):
		return problem("Cloud is unreachable; retry later.")
	default:
		return problem(genericTransferError)
	}
}

const duplicateWarning = "Skipped duplicate cloud paths. Rename the duplicates in the cloud to include them in the next sync."
const unsafeDuplicates = "Cloud paths cannot be isolated safely. Rename the duplicate items in the cloud and retry."

// listing sorts paths. Exclude both the exact object and any children on both
// sides so a duplicate directory cannot redirect writes into an arbitrary copy.
func duplicatePaths(entries []Entry) []string {
	var paths []string
	for i := 1; i < len(entries); i++ {
		name := entries[i].Path
		if entries[i-1].Path == name && (len(paths) == 0 || paths[len(paths)-1] != name) {
			paths = append(paths, name)
		}
	}
	return paths
}

func exclusionArgs(paths []string) ([]string, error) {
	var args []string
	total := 0
	escape := strings.NewReplacer("\\", "\\\\", "*", "\\*", "?", "\\?", "[", "\\[", "]", "\\]", "{", "\\{", "}", "\\}")
	for _, name := range paths {
		if !fs.ValidPath(name) || name == "." || strings.HasPrefix(name, ".panasms-cloud-access-") || strings.ContainsAny(name, "\x00\r\n") || strings.TrimSpace(name) != name {
			return nil, problem(unsafeDuplicates)
		}
		pattern := "/" + escape.Replace(name)
		total += 2*len(pattern) + 64
		if total > 128<<10 {
			return nil, problem(unsafeDuplicates)
		}
		args = append(args, "--exclude", pattern, "--exclude", pattern+"/**")
	}
	return args, nil
}

// Forget only one-sided paths. Paired files need their common baseline or
// rclone 1.60 treats them as two conflicting additions.
func forgetExcluded(work, local string, paths []string, entries []Entry) error {
	root, err := os.OpenRoot(local)
	if err != nil {
		return err
	}
	defer root.Close()
	cloud := make(map[string]bool, len(entries))
	for _, entry := range entries {
		cloud[entry.Path] = true
	}

	ignored := make(map[string]bool, len(paths))
	for _, name := range paths {
		ignored[name] = true
	}
	files, err := os.ReadDir(work)
	if err != nil {
		return err
	}
	for _, file := range files {
		if !strings.HasSuffix(file.Name(), ".path1.lst") && !strings.HasSuffix(file.Name(), ".path2.lst") {
			continue
		}
		if !file.Type().IsRegular() {
			return problem(unsafeDuplicates)
		}
		filename := filepath.Join(work, file.Name())
		data, err := os.ReadFile(filename)
		if err != nil {
			return err
		}
		if !bytes.HasPrefix(data, []byte("# bisync listing v1 ")) {
			return problem(unsafeDuplicates)
		}
		var kept bytes.Buffer
		for line := range bytes.SplitAfterSeq(data, []byte("\n")) {
			if len(bytes.TrimSpace(line)) == 0 || line[0] == '#' {
				kept.Write(line)
				continue
			}
			start := bytes.IndexByte(line, '"')
			if start < 0 {
				return problem(unsafeDuplicates)
			}
			name, err := strconv.Unquote(string(bytes.TrimSpace(line[start:])))
			if err != nil || !fs.ValidPath(name) {
				return problem(unsafeDuplicates)
			}
			ancestor := name
			for ancestor != "." && !ignored[ancestor] {
				ancestor = path.Dir(ancestor)
			}
			if ancestor != "." {
				if !cloud[name] {
					continue
				}
				info, err := root.Lstat(name)
				if os.IsNotExist(err) {
					continue
				}
				if err != nil || !info.Mode().IsRegular() {
					return problem(unsafeDuplicates)
				}
			}
			kept.Write(line)
		}
		if kept.Len() != len(data) {
			if err := atomicFile(filename, kept.Bytes()); err != nil {
				return err
			}
		}
	}
	return nil
}

func (e *Engine) runTask(ctx context.Context, t Task) error {
	ctx, finish := e.startProgress(ctx, t.ID)
	defer finish()
	release, lockErr := maintenance.Acquire()
	if lockErr != nil {
		return lockErr
	}
	defer release()
	if t.Direction == "github" {
		setProgressPhase(ctx, "repository")
		return e.runRepositoryTask(ctx, t)
	}
	if !e.originalVolume(t) {
		return problem("Local volume changed or is unavailable; reconnect the original volume")
	}
	if _, err := e.Local(t.Local); err != nil {
		return err
	}
	work := filepath.Join(e.Root, "tasks", t.ID)
	if t.Direction == "both" {
		stale, err := bisyncLocks(work)
		if err != nil {
			return err
		}
		if stale && t.Recovery != "history" {
			return problem(recoveryMessage)
		}
	}
	a, err := e.account(t.Account)
	if err != nil {
		return err
	}
	if _, err = e.ensure(ctx, a, true); err != nil {
		return err
	}
	// A full recursive listing can exceed the account poll window on large trees.
	listingCtx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	snapshot, entries, err := e.scan(listingCtx, &a, t.Remote)
	cancel()
	if err != nil {
		return err
	}
	previous := t.Excluded
	t.Excluded = duplicatePaths(entries)
	filters, err := exclusionArgs(t.Excluded)
	if err != nil {
		return err
	}
	filters = append(filters, a.vaultFilters()...)
	filters = append(filters, driveFilters()...)

	// Keep the entire transfer, including recovery and conflict resolution,
	// isolated from Drive scans and commits. Remote polling needs no lock.
	folder, err := lockFolder(t.Local)
	if err != nil {
		return err
	}
	defer folder.Close()
	target := "cloud:" + t.Remote
	if err = os.MkdirAll(work, 0700); err != nil {
		return err
	}
	check := func() error {
		var paused int
		if err := e.DB.QueryRow("SELECT paused FROM tasks WHERE id=?", t.ID).Scan(&paused); err != nil {
			return err
		}
		if paused != 0 {
			return errPaused
		}
		if t.Direction == "both" && (t.Initialized < 0 || t.Recovery == "history") {
			if _, err := bisyncLocks(work); err != nil {
				return err
			}
		}
		if !e.originalVolume(t) {
			return problem("Local volume changed or is unavailable; reconnect the original volume")
		}
		return nil
	}
	if t.Direction == "both" && (t.Initialized < 0 || t.Recovery == "history") {
		return e.recoverHistory(ctx, a, t, work, check, filters)
	}
	if t.Direction == "both" && t.Initialized == 1 && len(previous) > 0 && !slices.Equal(previous, t.Excluded) {
		if err = check(); err != nil {
			return err
		}
		if err = forgetExcluded(work, t.Local, previous, entries); err != nil {
			return err
		}
		// Commit the transition before bisync can establish fresh history. A
		// failed finishSync must not replay it against a later user deletion.
		if _, err = e.DB.Exec("INSERT OR REPLACE INTO exclusions(task,paths) VALUES(?,?)", t.ID, marshal(t.Excluded)); err != nil {
			return err
		}
	}
	args := []string{}
	if t.Direction == "both" {
		if t.Initialized < 0 {
			return problem(recoveryMessage)
		}
		if t.Initialized == 0 {
			localFiles := false
			err = filepath.WalkDir(t.Local, func(p string, d fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if excluded(d.Name()) {
					if d.IsDir() {
						return filepath.SkipDir
					}
					return nil
				}
				if !d.IsDir() {
					localFiles = true
					return fs.SkipAll
				}
				return nil
			})
			if err != nil {
				return err
			}
			remoteFiles := false
			for _, entry := range entries {
				remoteFiles = remoteFiles || !entry.IsDir
			}
			if localFiles && remoteFiles {
				return problem("For the first two-way sync, one folder must be empty. Use a new folder to avoid initial conflicts.")
			}
		}
		args = []string{"bisync", t.Local, target, "--workdir", work, "--max-delete", bisyncLimit(a)}
		if t.Initialized == 0 {
			// A stable access marker also keeps empty and single-file histories valid
			// in rclone 1.60. Never recreate it after initialization: loss must stop sync.
			marker := ".panasms-cloud-access-" + t.ID
			if err = atomicFile(filepath.Join(t.Local, marker), []byte(t.ID+"\n")); err != nil {
				return err
			}
			if err = atomicFile(filepath.Join(work, "access-marker"), []byte(marker)); err != nil {
				return err
			}
			args = append(args, "--resync")
		} else if marker, readErr := os.ReadFile(filepath.Join(work, "access-marker")); readErr == nil {
			if string(marker) != ".panasms-cloud-access-"+t.ID {
				return problem(recoveryMessage)
			}
			args = append(args, "--check-access", "--check-filename", string(marker))
		} else if !os.IsNotExist(readErr) {
			return readErr
		}
	} else {
		source, dest := t.Local, target
		if t.Direction == "download" {
			source, dest = target, t.Local
		}
		backup := strings.TrimRight(dest, "/") + "/.panasms-cloud-versions/" + time.Now().UTC().Format("20060102T150405") + "-" + newID()[:8]
		args = []string{"copy", source, dest, "--create-empty-src-dirs", "--backup-dir", backup}
	}
	args = append(args, filters...)
	args = append(args, "--exclude", ".panasms-cloud-versions/**", "--exclude", ".panasms-cloud-conflicts/**", "--transfers", "2", "--checkers", "2")

	ctx, cancel = context.WithTimeout(ctx, 24*time.Hour)
	defer cancel()
	var report []byte
	for {
		if err = check(); err != nil {
			return err
		}
		if t.Direction == "both" && t.Initialized == 0 {
			if _, err = e.DB.Exec("UPDATE tasks SET initialized=-1 WHERE id=?", t.ID); err != nil {
				return err
			}
		}
		report, err = e.run(ctx, a, args, check)
		if !errors.Is(err, errRotated) {
			break
		}
		if t.Direction == "both" {
			return problem(recoveryMessage)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	if err != nil {
		return err
	}
	if t.Direction == "both" && t.Initialized == 1 && (a.Policy == "local" || a.Policy == "cloud") {
		if paths := confirmedConflicts(report, entries); len(paths) > 0 {
			if err = e.applyPreference(ctx, a, t, paths, check); err != nil {
				return err
			}
			if err = check(); err != nil {
				return err
			}
			if _, err = e.run(ctx, a, args, check); err != nil {
				return err
			}
			if err = e.event(t.ID, "success", conflictArchived); err != nil {
				return err
			}
		}
	}
	setProgressPhase(ctx, "finishing")
	return e.finishSync(t, snapshot, "Synchronization completed")
}

func (e *Engine) finishSync(t Task, snapshot, message string) error {
	tx, err := e.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if len(t.Excluded) > 0 {
		_, err = tx.Exec("INSERT OR REPLACE INTO exclusions(task,paths) VALUES(?,?)", t.ID, marshal(t.Excluded))
	} else {
		_, err = tx.Exec("DELETE FROM exclusions WHERE task=?", t.ID)
	}
	if err != nil {
		return err
	}
	if _, err = tx.Exec("UPDATE tasks SET status='idle',initialized=1,snapshot=?,last_sync=?,error='',recovery='',retry_at=0,retry_count=0 WHERE id=?", snapshot, time.Now().Unix(), t.ID); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if len(t.Excluded) > 0 {
		return e.event(t.ID, "warning", duplicateWarning)
	}
	return e.event(t.ID, "success", message)
}
