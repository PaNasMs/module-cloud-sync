package syncer

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const recoveryAccessMessage = "Recovery stopped: the cloud access marker is missing or invalid. Check the selected cloud folder."

func recoveryKind(err error) string {
	var f *Failure
	if errors.As(err, &f) && f.Reconnect {
		return "authorization"
	}
	switch safeError(err) {
	case recoveryMessage, legacyRecoveryMessage:
		return "history"
	case "Account authorization expired or access was denied. Reconnect the account.":
		return "authorization"
	case transferSizeMessage, activeLockMessage, "Git operation failed. Check connectivity, repository access, local changes and free space, then retry.", "GitHub denied access or rate-limited this request. Check repository access and try again later.", "Cloud is unreachable; retry later.", "Cloud access service is unavailable; retrying later.":
		return "retry"
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errRotated) {
		return "retry"
	}
	return ""
}

// Never run a real resync against divergent folders: older rclone versions can
// write local changes back into the cloud even when recovery must favor it.
func (e *Engine) recoverHistory(ctx context.Context, a Account, t Task, work string, check func() error, exclusions []string) error {
	if err := check(); err != nil {
		return err
	}
	marker := ".panasms-cloud-access-" + t.ID
	remote := "cloud:" + t.Remote
	markerRemote := strings.TrimRight(remote, "/") + "/" + marker
	filters := []string{"--exclude", ".panasms-cloud-versions/**", "--exclude", ".panasms-cloud-conflicts/**", "--transfers", "2", "--checkers", "2"}
	filters = append(filters, exclusions...)
	run := func(args ...string) error {
		if err := check(); err != nil {
			return err
		}
		_, err := e.run(ctx, a, append(args, filters...), check)
		return err
	}
	if t.Initialized < 0 && t.LastSync == 0 {
		// The first synchronization never completed, so the cloud may not hold the
		// access marker yet. Finish the initial upload without replacing anything
		// in the cloud; the cloud-authoritative pass below repairs partial downloads.
		if err := atomicFile(filepath.Join(t.Local, marker), []byte(t.ID+"\n")); err != nil {
			return err
		}
		if err := atomicFile(filepath.Join(work, "access-marker"), []byte(marker)); err != nil {
			return err
		}
		if err := run("copy", t.Local, remote, "--ignore-existing", "--create-empty-src-dirs"); err != nil {
			return err
		}
	} else if _, err := os.Stat(filepath.Join(work, "access-marker")); os.IsNotExist(err) && t.Initialized > 0 {
		// Pre-marker tasks already have an established cloud account and folder.
		// Add only the access sentinel; never upload their unsent local files.
		if err = atomicFile(filepath.Join(work, "access-marker-source"), []byte(t.ID+"\n")); err != nil {
			return err
		}
		if _, err = e.run(ctx, a, []string{"copyto", filepath.Join(work, "access-marker-source"), markerRemote, "--ignore-existing"}, check); err != nil {
			return err
		}
		if err = atomicFile(filepath.Join(work, "access-marker"), []byte(marker)); err != nil {
			return err
		}
	}
	raw, err := e.run(ctx, a, []string{"cat", markerRemote}, check)
	if err != nil {
		if recoveryKind(err) == "retry" || recoveryKind(err) == "authorization" {
			return err
		}
		return problem(recoveryAccessMessage)
	}
	if string(raw) != t.ID+"\n" {
		return problem(recoveryAccessMessage)
	}
	versions := filepath.Join(t.Local, ".panasms-cloud-versions")
	if err := os.Mkdir(versions, 0700); err != nil && !os.IsExist(err) {
		return err
	}
	info, err := os.Lstat(versions)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return problem("Recovery backup folder must be a local directory, not a symlink.")
	}
	backup := filepath.Join(versions, "recovery-"+time.Now().UTC().Format("20060102T150405")+"-"+newID()[:8])
	if _, err = e.DB.Exec("UPDATE tasks SET initialized=-1,recovery='history' WHERE id=? AND paused=0", t.ID); err != nil {
		return err
	}
	if err = run("sync", remote, t.Local, "--backup-dir", backup, "--checksum", "--max-delete", maxDelete, "--create-empty-src-dirs"); err != nil {
		return err
	}
	if err = e.verifyRecovery(ctx, a, t, filters, check); err != nil {
		return err
	}
	snapshot, entries, err := e.listing(ctx, a, t.Remote)
	if err != nil {
		return err
	}
	if !slices.Equal(t.Excluded, duplicatePaths(entries)) {
		return problem(recoveryMessage)
	}
	temp, err := os.MkdirTemp(filepath.Dir(work), ".recovery-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temp)
	if err = run("bisync", t.Local, remote, "--resync", "--dry-run", "--workdir", temp); err != nil {
		return err
	}
	if err = e.verifyRecovery(ctx, a, t, filters, check); err != nil {
		return err
	}
	after, _, err := e.listing(ctx, a, t.Remote)
	if err != nil {
		return err
	}
	if snapshot != after {
		return problem(recoveryMessage)
	}
	listings, err := filepath.Glob(filepath.Join(temp, "*.path1.lst-dry"))
	if err != nil || len(listings) != 1 {
		return problem("Recovery could not rebuild synchronization history. Local backups have been preserved.")
	}
	prefix := strings.TrimSuffix(listings[0], ".path1.lst-dry")
	for _, side := range []string{".path1", ".path2"} {
		if err = os.Rename(prefix+side+".lst-dry", prefix+side+".lst"); err != nil {
			return err
		}
	}
	if err = atomicFile(filepath.Join(temp, "access-marker"), []byte(marker)); err != nil {
		return err
	}
	if err = check(); err != nil {
		return err
	}
	if err = os.Rename(work, work+".before-recovery-"+newID()[:8]); err != nil {
		return err
	}
	if err = os.Rename(temp, work); err != nil {
		return err
	}
	return e.finishSync(t, snapshot, "Synchronization history restored from the cloud. Replaced and local-only files were saved in .panasms-cloud-versions.")
}

func (e *Engine) verifyRecovery(ctx context.Context, a Account, t Task, filters []string, check func() error) error {
	algorithm, size := "md5", 16
	if a.Provider == "dropbox" {
		algorithm, size = "dropbox", 32
	}
	remote := "cloud:" + t.Remote
	list := func(root string) (map[string]Entry, error) {
		if err := check(); err != nil {
			return nil, err
		}
		args := []string{"lsjson", root, "-R", "--files-only", "--hash-type", algorithm, "--no-mimetype", "--no-modtime"}
		raw, err := e.run(ctx, a, append(args, filters...), check)
		if err != nil {
			return nil, err
		}
		var entries []Entry
		if json.Unmarshal(raw, &entries) != nil || entries == nil {
			return nil, problem("Cloud returned an invalid folder listing.")
		}
		files := make(map[string]Entry, len(entries))
		for _, entry := range entries {
			if _, exists := files[entry.Path]; exists || entry.IsDir || !fs.ValidPath(entry.Path) || entry.Path == "." {
				return nil, problem(recoveryMessage)
			}
			files[entry.Path] = entry
		}
		return files, nil
	}
	local, err := list(t.Local)
	if err != nil {
		return err
	}
	cloud, err := list(remote)
	if err != nil {
		return err
	}
	marker := ".panasms-cloud-access-" + t.ID
	if _, ok := cloud[marker]; !ok {
		return problem(recoveryAccessMessage)
	}
	if _, ok := local[marker]; !ok {
		return problem(recoveryAccessMessage)
	}
	if len(cloud) != len(local) {
		return problem(recoveryMessage)
	}
	var fallback []string
	for name, file := range cloud {
		localFile, ok := local[name]
		if !ok || file.Size != localFile.Size {
			return problem(recoveryMessage)
		}
		hash := file.Hashes[algorithm]
		if digest, err := hex.DecodeString(hash); err == nil && len(digest) == size && strings.EqualFold(hash, localFile.Hashes[algorithm]) {
			continue
		}
		if strings.ContainsAny(name, "\r\n\x00") {
			return problem("Cloud returned an invalid folder listing.")
		}
		fallback = append(fallback, name)
	}
	if len(fallback) == 0 {
		return check()
	}

	// rclone cannot combine --files-from-raw with exclusion rules. Use only
	// exact paths present in both filtered listings and require a match per path.
	manifest, err := os.CreateTemp(e.Runtime, "verify-*")
	if err != nil {
		return err
	}
	defer os.Remove(manifest.Name())
	_, err = manifest.WriteString(strings.Join(fallback, "\n") + "\n")
	closeErr := manifest.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = check(); err != nil {
		return err
	}
	raw, err := e.run(ctx, a, []string{"check", t.Local, remote, "--download", "--files-from-raw", manifest.Name(), "--match", "-", "--checkers", "2"}, check)
	if err != nil {
		return err
	}
	matches := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	slices.Sort(matches)
	slices.Sort(fallback)
	if !slices.Equal(matches, fallback) {
		return problem(recoveryMessage)
	}
	return check()
}
