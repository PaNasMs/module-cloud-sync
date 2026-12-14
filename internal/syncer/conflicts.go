package syncer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const conflictArchived = "Cloud Sync applied the account preference and saved the other version in .panasms-cloud-conflicts on the NAS."
const conflictStopped = "Cloud Sync could not safely resolve a conflict. Check both versions and the .panasms-cloud-conflicts folder on the NAS."

// Only act on a fresh bisync warning. Existing suffixes alone are user files.
func confirmedConflicts(report []byte, entries []Entry) []string {
	const bundledPrefix = "- WARNING           New or changed in both paths                - "
	const prefix = "- WARNING  New or changed in both paths        - "
	var paths []string
	var existing map[string]bool
	for line := range bytes.Lines(report) {
		var item struct{ Level, Msg, Source string }
		if json.Unmarshal(line, &item) != nil || !strings.HasPrefix(item.Source, "bisync/deltas.go:") {
			continue
		}
		var name string
		var ok bool
		switch item.Level {
		case "warning":
			name, ok = strings.CutPrefix(item.Msg, prefix)
		case "notice":
			name, ok = strings.CutPrefix(item.Msg, bundledPrefix)
		}
		if !ok {
			continue
		}
		if !fs.ValidPath(name) || name == "." || excluded(strings.SplitN(name, "/", 2)[0]) {
			continue
		}
		if existing == nil {
			existing = make(map[string]bool, len(entries))
			for _, entry := range entries {
				existing[entry.Path] = true
			}
		}
		if existing[name] && !existing[name+"..path1"] && !existing[name+"..path2"] {
			paths = append(paths, name)
			delete(existing, name)
		}
	}
	return paths
}

type conflictPair struct {
	remote [2]string
	local  [2]string
	hashes [2]string
}

func (e *Engine) verifyPair(ctx context.Context, a Account, t Task, pair *conflictPair, check func() error) error {
	for i, name := range pair.remote {
		if err := check(); err != nil {
			return err
		}
		raw, err := e.run(ctx, a, []string{"hashsum", "SHA256", "--download", "cloud:" + strings.TrimRight(t.Remote, "/") + "/" + name}, check)
		if err != nil {
			return problem(conflictStopped)
		}
		hash, _, ok := strings.Cut(string(raw), "  ")
		if !ok || len(hash) != 64 || strings.Count(string(raw), "\n") != 1 || (pair.hashes[i] != "" && pair.hashes[i] != hash) {
			return problem(conflictStopped)
		}
		pair.hashes[i] = hash
	}
	return pair.verifyLocal(t.Local)
}

func (pair *conflictPair) verifyLocal(local string) error {
	root, err := os.OpenFile(local, unix.O_DIRECTORY|unix.O_NOFOLLOW|os.O_RDONLY, 0)
	if err != nil {
		return problem(conflictStopped)
	}
	defer root.Close()
	for i, name := range pair.local {
		fd, err := unix.Openat2(int(root.Fd()), name, &unix.OpenHow{Flags: unix.O_RDONLY | unix.O_NONBLOCK | unix.O_CLOEXEC, Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV})
		if err != nil {
			return problem(conflictStopped)
		}
		f := os.NewFile(uintptr(fd), name)
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() {
			f.Close()
			return problem(conflictStopped)
		}
		digest := sha256.New()
		_, err = io.Copy(digest, f)
		f.Close()
		if err != nil || hex.EncodeToString(digest.Sum(nil)) != pair.hashes[i] {
			return problem(conflictStopped)
		}
	}
	return nil
}

func resolvePair(local, name, policy string, pair *conflictPair) error {
	if !fs.ValidPath(name) || name == "." || (policy != "local" && policy != "cloud") {
		return fs.ErrInvalid
	}
	root, err := os.OpenFile(local, unix.O_DIRECTORY|unix.O_NOFOLLOW|os.O_RDONLY, 0)
	if err != nil {
		return err
	}
	defer root.Close()
	openDir := func(parent int, name string) (int, error) {
		return unix.Openat2(parent, name, &unix.OpenHow{Flags: unix.O_DIRECTORY | unix.O_RDONLY | unix.O_CLOEXEC, Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV})
	}
	base := int(root.Fd())
	dir, err := openDir(base, filepath.Dir(name))
	if err != nil {
		return err
	}
	defer unix.Close(dir)
	file := filepath.Base(name)
	winner, other := file+"..path1", file+"..path2"
	selected := 0
	if policy == "cloud" {
		winner, other = other, winner
		selected = 1
	}
	for _, entry := range []string{winner, other} {
		var st unix.Stat_t
		if err = unix.Fstatat(dir, entry, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return err
		}
		if st.Mode&unix.S_IFMT != unix.S_IFREG {
			return fs.ErrInvalid
		}
	}
	const folder = ".panasms-cloud-conflicts"
	if err = unix.Mkdirat(base, folder, 0700); err != nil && err != unix.EEXIST {
		return err
	}
	archive, err := openDir(base, folder)
	if err != nil {
		return err
	}
	defer unix.Close(archive)
	// Keep the other version in a fresh directory. No rename may overwrite a
	// concurrent edit, even when a client recreates the original during sync.
	target := time.Now().UTC().Format("20060102T150405") + "-" + newID()
	if err = unix.Mkdirat(archive, target, 0700); err != nil {
		return err
	}
	dest, err := openDir(archive, target)
	if err != nil {
		return err
	}
	defer unix.Close(dest)
	if err = pair.verifyLocal(local); err != nil {
		return err
	}
	pair.local[selected] = name
	pair.local[1-selected] = filepath.Join(folder, target, other)
	if err = unix.Renameat2(dir, winner, dir, file, unix.RENAME_NOREPLACE); err != nil {
		return err
	}
	return unix.Renameat2(dir, other, dest, other, unix.RENAME_NOREPLACE)
}

func (e *Engine) applyPreference(ctx context.Context, a Account, t Task, paths []string, check func() error) error {
	_, current, err := e.listing(ctx, a, t.Remote)
	if err != nil {
		return err
	}
	if !slices.Equal(t.Excluded, duplicatePaths(current)) {
		return problem(conflictStopped)
	}
	names := make(map[string]bool, len(current))
	for _, entry := range current {
		names[entry.Path] = !entry.IsDir
	}
	for _, name := range paths {
		if _, exists := names[name]; exists || !names[name+"..path1"] || !names[name+"..path2"] {
			return problem(conflictStopped)
		}
	}
	pairs := make([]conflictPair, len(paths))
	for i, name := range paths {
		pair := &pairs[i]
		pair.remote = [2]string{name + "..path1", name + "..path2"}
		pair.local = pair.remote
		if err = e.verifyPair(ctx, a, t, pair, check); err != nil {
			return err
		}
	}
	for i, name := range paths {
		if err = check(); err != nil {
			return err
		}
		if err = resolvePair(t.Local, name, a.Policy, &pairs[i]); err != nil {
			return problem(conflictStopped)
		}
	}
	// A follow-up bisync propagates deletions of the two suffixed files.
	// Recheck the promoted and archived copies against the original digests.
	for i := range pairs {
		if err = e.verifyPair(ctx, a, t, &pairs[i], check); err != nil {
			return problem(conflictStopped)
		}
	}
	return nil
}
