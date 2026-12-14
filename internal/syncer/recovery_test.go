package syncer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRecoveryRetryAndManualPause(t *testing.T) {
	e := fixture(t)
	task := addTask(t, e, "both")
	e.pauseError(task.ID, problem(recoveryMessage))
	tasks, _ := e.tasks()
	if tasks[0].Recovery != "history" || tasks[0].RetryAt < time.Now().Unix()+50 || tasks[0].RetryCount != 1 {
		t.Fatal(tasks)
	}
	if _, err := e.taskAction("task.pause", task.ID); err != nil {
		t.Fatal(err)
	}
	e.DB.Exec("UPDATE tasks SET status='running' WHERE id=?", task.ID)
	e.pauseError(task.ID, problem(recoveryMessage))
	tasks, _ = e.tasks()
	if tasks[0].Status != "idle" {
		t.Fatal("completed transfer stuck running after concurrent manual pause", tasks)
	}
	if err := e.initialize(); err != nil {
		t.Fatal(err)
	}
	tasks, _ = e.tasks()
	if tasks[0].Recovery != "" || tasks[0].RetryAt != 0 || tasks[0].Paused != 1 {
		t.Fatal("manual pause overwritten", tasks)
	}
}

func TestTransferSizeRetryBackoffAndManualPause(t *testing.T) {
	e := fixture(t)
	task := addTask(t, e, "download")
	for attempt := 0; attempt < 8; attempt++ {
		before := time.Now().Unix()
		e.pauseError(task.ID, transferFailure("corrupted on transfer: sizes differ 278 vs 265"))
		tasks, err := e.tasks()
		if err != nil {
			t.Fatal(err)
		}
		got := tasks[0]
		delay := int64(min(60*(1<<min(attempt, 5)), 1800))
		if got.Recovery != "retry" || got.Paused != 1 || got.Status != "error" || got.RetryCount != attempt+1 || got.RetryAt < before+delay || got.RetryAt > time.Now().Unix()+delay {
			t.Fatalf("attempt %d: %+v", attempt, got)
		}
	}
	if _, err := e.taskAction("task.pause", task.ID); err != nil {
		t.Fatal(err)
	}
	e.pauseError(task.ID, transferFailure("corrupted on transfer: sizes differ 278 vs 265"))
	if err := e.initialize(); err != nil {
		t.Fatal(err)
	}
	tasks, err := e.tasks()
	if err != nil || tasks[0].Paused != 1 || tasks[0].Recovery != "" || tasks[0].RetryAt != 0 {
		t.Fatal("manual pause overwritten", tasks, err)
	}
}

func TestRealRcloneSizeFailureRetriesHistoryRecovery(t *testing.T) {
	if _, err := exec.LookPath("rclone"); err != nil {
		t.Skip("rclone unavailable")
	}
	e := fixture(t)
	task := addTask(t, e, "both")
	write := func(dir, value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "report.md"), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(task.Remote, "cloud report")
	if err := e.runTask(context.Background(), task); err != nil {
		t.Fatal(err)
	}
	write(task.Local, "unsent local report")
	if _, err := e.DB.Exec("UPDATE tasks SET recovery='history',dirty=1 WHERE id=?", task.ID); err != nil {
		t.Fatal(err)
	}
	syncs := 0
	e.Runner = func(ctx context.Context, a Account, args []string, check func() error) ([]byte, error) {
		if args[0] == "sync" {
			syncs++
			if syncs == 1 {
				return nil, transferFailure(`{"level":"error","msg":"corrupted on transfer: sizes differ 1479 vs 1874"}`)
			}
		}
		return e.runProcess(ctx, a, args, check)
	}
	next := map[string]time.Time{accountID: time.Now().Add(time.Hour)}
	cycle := func() { e.cycle(context.Background(), next, map[string]int{}, func(bool) {}) }
	cycle()
	tasks, err := e.tasks()
	if err != nil || tasks[0].Initialized != -1 || tasks[0].Recovery != "retry" || tasks[0].RetryAt == 0 || tasks[0].Error != transferSizeMessage {
		t.Fatal("size failure did not schedule recovery", tasks, err)
	}
	if err := e.initialize(); err != nil {
		t.Fatal(err)
	}
	cycle()
	if syncs != 1 {
		t.Fatal("retry ran before deadline", syncs)
	}
	if _, err := e.DB.Exec("UPDATE tasks SET retry_at=1 WHERE id=?", task.ID); err != nil {
		t.Fatal(err)
	}
	cycle()
	tasks, err = e.tasks()
	if err != nil || syncs != 2 || tasks[0].Status != "idle" || tasks[0].Initialized != 1 || tasks[0].Recovery != "" || tasks[0].Paused != 0 || tasks[0].RetryAt != 0 || tasks[0].RetryCount != 0 {
		t.Fatal("scheduled recovery failed", tasks, syncs, err)
	}
	for _, dir := range []string{task.Local, task.Remote} {
		raw, err := os.ReadFile(filepath.Join(dir, "report.md"))
		if err != nil || string(raw) != "cloud report" {
			t.Fatal("recovery did not preserve cloud contents", string(raw), err)
		}
	}
	backups, err := filepath.Glob(filepath.Join(task.Local, ".panasms-cloud-versions", "recovery-*", "report.md"))
	if err != nil || len(backups) != 1 {
		t.Fatal("local report backup missing", backups, err)
	}
	raw, err := os.ReadFile(backups[0])
	if err != nil || string(raw) != "unsent local report" {
		t.Fatal("local report was not preserved", string(raw), err)
	}
}

func TestRealRcloneCloudAuthoritativeRecovery(t *testing.T) {
	if _, err := exec.LookPath("rclone"); err != nil {
		t.Skip("rclone unavailable")
	}
	e := fixture(t)
	task := addTask(t, e, "both")
	write := func(dir, name, value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	read := func(dir, name, want string) {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || string(raw) != want {
			t.Fatalf("%s/%s: %q %v; want %q", dir, name, raw, err, want)
		}
	}
	write(task.Remote, "changed", "cloud version")
	if err := e.runTask(context.Background(), task); err != nil {
		t.Fatal(err)
	}
	write(task.Local, "changed", "unsent local version")
	write(task.Local, "local-only", "unsent new file")
	work := filepath.Join(e.Root, "tasks", task.ID)
	files, _ := filepath.Glob(filepath.Join(work, "*.lst"))
	for _, file := range files {
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
	}
	write(work, "interrupted.lck", deadPID(t))

	next := map[string]time.Time{accountID: time.Now().Add(time.Hour)}
	e.cycle(context.Background(), next, map[string]int{}, func(bool) {})
	tasks, err := e.tasks()
	if err != nil || tasks[0].Recovery != "history" || tasks[0].RetryAt == 0 || tasks[0].Paused != 1 {
		t.Fatal("missing automatic recovery after stale lock", tasks, err)
	}
	// Advance the persisted retry deadline instead of waiting for the backoff.
	if _, err := e.DB.Exec("UPDATE tasks SET retry_at=1 WHERE id=?", task.ID); err != nil {
		t.Fatal(err)
	}
	e.cycle(context.Background(), next, map[string]int{}, func(bool) {})
	tasks, err = e.tasks()
	if err != nil || tasks[0].Status != "idle" || tasks[0].Recovery != "" || tasks[0].Paused != 0 {
		log, _ := os.ReadFile(filepath.Join(e.Root, accountID+".last-error.log"))
		t.Fatalf("automatic recovery failed: %+v %v %s", tasks, err, log)
	}
	task.Initialized = 1
	archived, _ := filepath.Glob(work + ".before-recovery-*/interrupted.lck")
	if len(archived) != 1 {
		t.Fatal("old lock/history were not retained", archived)
	}
	if _, err := os.Stat(filepath.Join(work, "interrupted.lck")); !os.IsNotExist(err) {
		t.Fatal("recovered task still locked", err)
	}
	read(task.Local, "changed", "cloud version")
	read(task.Remote, "changed", "cloud version")
	for _, dir := range []string{task.Local, task.Remote} {
		if _, err := os.Stat(filepath.Join(dir, "local-only")); !os.IsNotExist(err) {
			t.Fatal("local-only file was uploaded or retained in live folder", err)
		}
	}
	backups, _ := filepath.Glob(filepath.Join(task.Local, ".panasms-cloud-versions", "recovery-*"))
	if len(backups) != 1 {
		t.Fatal(backups)
	}
	read(backups[0], "changed", "unsent local version")
	read(backups[0], "local-only", "unsent new file")
	task.Recovery = ""
	if err := e.runTask(context.Background(), task); err != nil {
		t.Fatal("normal sync after recovery", err)
	}
	write(task.Remote, "after-recovery", "new cloud file")
	if err := e.runTask(context.Background(), task); err != nil {
		t.Fatal(err)
	}
	read(task.Local, "after-recovery", "new cloud file")
	for _, scenario := range []string{"missing-marker", "symlink-backup"} {
		t.Run(scenario, func(t *testing.T) {
			task.Recovery = "history"
			write(task.Local, "changed", "protect this version")
			if scenario == "missing-marker" {
				os.Remove(filepath.Join(task.Remote, ".panasms-cloud-access-"+task.ID))
			} else {
				write(task.Remote, ".panasms-cloud-access-"+task.ID, task.ID+"\n")
				os.Rename(filepath.Join(task.Local, ".panasms-cloud-versions"), filepath.Join(task.Local, ".panasms-cloud-versions-saved"))
				os.Symlink(t.TempDir(), filepath.Join(task.Local, ".panasms-cloud-versions"))
			}
			if err := e.runTask(context.Background(), task); err == nil || (!strings.Contains(err.Error(), "marker") && !strings.Contains(err.Error(), "symlink")) {
				t.Fatal(err)
			}
			read(task.Local, "changed", "protect this version")
		})
	}
}

func TestRealRcloneLegacyRecoveryAndPause(t *testing.T) {
	if _, err := exec.LookPath("rclone"); err != nil {
		t.Skip("rclone unavailable")
	}
	e := fixture(t)
	task := addTask(t, e, "both")
	task.Initialized = 1
	task.Recovery = "history"
	os.WriteFile(filepath.Join(task.Remote, "cloud-file"), []byte("cloud"), 0600)
	os.WriteFile(filepath.Join(task.Local, "local-file"), []byte("local"), 0600)
	if err := e.runTask(context.Background(), task); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(filepath.Join(task.Local, "cloud-file")); err != nil || string(raw) != "cloud" {
		t.Fatal(string(raw), err)
	}
	if _, err := os.Stat(filepath.Join(task.Remote, "local-file")); !os.IsNotExist(err) {
		t.Fatal("legacy local-only file uploaded", err)
	}
	runner := e.runProcess
	e.Runner = func(ctx context.Context, a Account, args []string, check func() error) ([]byte, error) {
		if args[0] == "sync" {
			if _, err := e.taskAction("task.pause", task.ID); err != nil {
				t.Fatal(err)
			}
			return nil, check()
		}
		return runner(ctx, a, args, check)
	}
	if err := e.runTask(context.Background(), task); err != errPaused {
		t.Fatal("manual pause did not stop recovery", err)
	}
	tasks, _ := e.tasks()
	if tasks[0].Paused != 1 || tasks[0].Recovery != "" {
		t.Fatal(tasks)
	}
}

func TestRecoveryOnRestartAndUnknownFailureLimit(t *testing.T) {
	e := fixture(t)
	task := addTask(t, e, "both")
	get := func() Task {
		t.Helper()
		tasks, err := e.tasks()
		if err != nil {
			t.Fatal(err)
		}
		return tasks[0]
	}
	if _, err := e.DB.Exec("UPDATE tasks SET status='error',paused=1,error=?,retry_count=1", unknownFailure); err != nil {
		t.Fatal(err)
	}
	if err := e.initialize(); err != nil {
		t.Fatal(err)
	}
	if got := get(); got.RetryAt != 1 || got.Recovery != "retry" {
		t.Fatal(got)
	}
	for i := 1; i <= 3; i++ {
		e.pauseError(task.ID, transferFailure("unclassified"))
		if got := get(); (got.RetryAt == 0) != (i == 3) {
			t.Fatal(i, got)
		}
	}
	if err := e.initialize(); err != nil {
		t.Fatal(err)
	}
	if got := get(); got.RetryAt != 0 || got.Error != diagnosticStop {
		t.Fatal(got)
	}
	if _, err := e.taskAction("task.resume", task.ID); err != nil {
		t.Fatal(err)
	}
	e.pauseError(task.ID, context.Canceled)
	if got := get(); got.RetryAt == 0 || got.Error != interrupted {
		t.Fatal(got)
	}
	if _, err := e.taskAction("task.pause", task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.DB.Exec("UPDATE tasks SET error=?", unknownFailure); err != nil {
		t.Fatal(err)
	}
	if err := e.initialize(); err != nil {
		t.Fatal(err)
	}
	if got := get(); got.RetryAt != 0 || got.Paused != 1 {
		t.Fatal(got)
	}
}

func TestRealRcloneDuplicateIsolation(t *testing.T) {
	if _, err := exec.LookPath("rclone"); err != nil {
		t.Skip("rclone unavailable")
	}
	for _, history := range []bool{false, true} {
		e := fixture(t)
		task := addTask(t, e, "both")
		const name = "file[1]*?.txt"
		write := func(dir, path, value string) {
			t.Helper()
			if err := os.WriteFile(filepath.Join(dir, path), []byte(value), 0600); err != nil {
				t.Fatal(err)
			}
		}
		run := func() {
			t.Helper()
			tasks, err := e.tasks()
			if err != nil {
				t.Fatal(err)
			}
			if err = e.runTask(context.Background(), tasks[0]); err != nil {
				t.Fatal(history, err)
			}
		}
		write(task.Remote, name, "original")
		write(task.Remote, "stable", "unchanged")
		run()
		write(task.Local, name, "unsent")
		write(task.Remote, name, "remote")
		write(task.Remote, "file1xy.txt", "other")
		if history {
			if _, err := e.DB.Exec("UPDATE tasks SET initialized=-1"); err != nil {
				t.Fatal(err)
			}
		}
		e.Runner = func(ctx context.Context, a Account, args []string, check func() error) ([]byte, error) {
			data, err := e.runProcess(ctx, a, args, check)
			if args[0] == "lsjson" && err == nil && !slices.Contains(args, "--files-only") {
				var entries []Entry
				if err := json.Unmarshal(data, &entries); err != nil {
					t.Fatal(err)
				}
				entries = append(entries, Entry{Path: name, Size: 23})
				return json.Marshal(entries)
			}
			return data, err
		}
		run()
		tasks, err := e.tasks()
		if err != nil || len(tasks[0].Excluded) != 1 || tasks[0].Excluded[0] != name || tasks[0].Status != "idle" {
			t.Fatal(tasks, err)
		}
		for path, want := range map[string]string{filepath.Join(task.Local, name): "unsent", filepath.Join(task.Remote, name): "remote", filepath.Join(task.Local, "file1xy.txt"): "other"} {
			data, err := os.ReadFile(path)
			if err != nil || string(data) != want {
				t.Fatal(history, path, string(data), err)
			}
		}
		e.Runner = nil
		run()
		tasks, err = e.tasks()
		if err != nil || len(tasks[0].Excluded) != 0 {
			t.Fatal(tasks, err)
		}
	}
}

func TestUnsafeDuplicatePaths(t *testing.T) {
	for _, path := range []string{"", "../unsafe", ".panasms-cloud-access-id", "name\n", "/", "."} {
		if _, err := exclusionArgs([]string{path}); err == nil {
			t.Fatal(path)
		}
	}
}

func TestDuplicateSnapshotOrderAndResolution(t *testing.T) {
	e := fixture(t)
	a := Entry{Path: "folder", IsDir: true}
	b := Entry{Path: "folder", Size: 3}
	snapshot := func(entries ...Entry) string {
		t.Helper()
		e.Runner = func(context.Context, Account, []string, func() error) ([]byte, error) { return json.Marshal(entries) }
		hash, _, err := e.listing(context.Background(), Account{}, "")
		if err != nil {
			t.Fatal(err)
		}
		return hash
	}
	if snapshot(a, b) != snapshot(b, a) || snapshot(a, b) == snapshot(a) {
		t.Fatal("duplicate snapshot depends on order or misses resolution")
	}
}

func TestRealRcloneAccountConflictPreference(t *testing.T) {
	if _, err := exec.LookPath("rclone"); err != nil {
		t.Skip("rclone unavailable")
	}
	exerciseConflictPreference(t, "")
}

func TestBundledConflictPreference(t *testing.T) {
	server := os.Getenv("CLOUD_SYNC_TEST_SERVER")
	if server == "" {
		t.Skip("requires built server")
	}
	exerciseConflictPreference(t, server)
}

func exerciseConflictPreference(t *testing.T, server string) {
	for _, policy := range []string{"local", "cloud", "both"} {
		t.Run(policy, func(t *testing.T) {
			e := fixture(t)
			if server != "" {
				e.Runner = func(ctx context.Context, a Account, args []string, check func() error) ([]byte, error) {
					// Use the fixture's local remote with the packaged personal-drive client.
					config := e.config(a)
					a.Provider, a.Identity = "onedrive", "personal:fixture"
					if i := slices.Index(args, "--max-delete"); args[0] == "bisync" && i >= 0 && i+1 < len(args) {
						args = slices.Clone(args)
						args[i+1] = bisyncLimit(a)
					}
					cmd := transferCommand(a, []string{"--config", config, "--use-json-log", "--retries", "1"}, args)
					cmd.Path = server
					var logs bytes.Buffer
					cmd.Stderr = &logs
					out, err := cmd.Output()
					if err != nil {
						t.Fatalf("%s: %v: %s", args[0], err, logs.String())
					}
					if args[0] == "bisync" {
						return logs.Bytes(), nil
					}
					return out, nil
				}
			}
			task := addTask(t, e, "both")
			if _, err := e.DB.Exec("INSERT INTO conflict_policies(account,policy) VALUES(?,?)", accountID, policy); err != nil {
				t.Fatal(err)
			}
			write := func(dir, value string, seconds int) {
				t.Helper()
				p := filepath.Join(dir, "note.txt")
				if err := os.WriteFile(p, []byte(value), 0600); err != nil {
					t.Fatal(err)
				}
				stamp := time.Unix(1700000000+int64(seconds), 0)
				if err := os.Chtimes(p, stamp, stamp); err != nil {
					t.Fatal(err)
				}
			}
			run := func() {
				t.Helper()
				tasks, err := e.tasks()
				if err != nil {
					t.Fatal(err)
				}
				if err = e.runTask(context.Background(), tasks[0]); err != nil {
					t.Fatal(err)
				}
			}
			write(task.Remote, "original", 0)
			run()
			write(task.Local, "local", 10)
			write(task.Remote, "cloud", 20)
			run()
			read := func(p, want string) {
				t.Helper()
				data, err := os.ReadFile(p)
				if err != nil || string(data) != want {
					t.Fatal(p, string(data), err)
				}
			}
			for _, dir := range []string{task.Local, task.Remote} {
				if policy == "both" {
					read(filepath.Join(dir, "note.txt..path1"), "local")
					read(filepath.Join(dir, "note.txt..path2"), "cloud")
					continue
				}
				read(filepath.Join(dir, "note.txt"), policy)
			}
			if policy != "both" {
				archives, err := filepath.Glob(filepath.Join(task.Local, ".panasms-cloud-conflicts", "*", "note.txt..path*"))
				if err != nil || len(archives) != 1 {
					t.Fatal(archives, err)
				}
				read(archives[0], map[string]string{"cloud": "local", "local": "cloud"}[policy])
			}
		})
	}
}

func TestConflictPreferenceOnlyForFileAccounts(t *testing.T) {
	e := fixture(t)
	change := func(policy string) error {
		_, err := e.Action(context.Background(), map[string]any{"action": "account.conflicts", "id": accountID, "policy": policy})
		return err
	}
	if err := change("cloud"); err == nil {
		t.Fatal("accepted unsupported provider")
	}
	if _, err := e.DB.Exec("UPDATE accounts SET provider='drive'"); err != nil {
		t.Fatal(err)
	}
	if err := change("invalid"); err == nil {
		t.Fatal("accepted invalid preference")
	}
	for _, policy := range []string{"cloud", "local", "both"} {
		if err := change(policy); err != nil {
			t.Fatal(err)
		}
		a, err := e.account(accountID)
		if err != nil || a.Policy != policy {
			t.Fatal(a.Policy, err)
		}
	}
}

func TestConflictDoesNotOverwriteNewFilesOrFollowLinks(t *testing.T) {
	for _, name := range []string{"new file", "linked archive", "linked parent", "linked copy"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			write := func(name string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0600); err != nil {
					t.Fatal(err)
				}
			}
			link := func(name, target string) {
				t.Helper()
				if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
					t.Fatal(err)
				}
			}
			path := "note"
			write("note..path1")
			if name == "linked copy" {
				link("note..path2", "note..path1")
			} else {
				write("note..path2")
			}
			switch name {
			case "new file":
				write("note")
			case "linked archive":
				link(".panasms-cloud-conflicts", t.TempDir())
			case "linked parent":
				link("parent", ".")
				path = "parent/note"
			}
			if err := resolvePair(dir, path, "local", &conflictPair{local: [2]string{"note..path1", "note..path2"}, hashes: [2]string{fmt.Sprintf("%x", sha256.Sum256([]byte("note..path1"))), fmt.Sprintf("%x", sha256.Sum256([]byte("note..path2")))}}); err == nil {
				t.Fatal("unsafe resolution")
			}
			if data, err := os.ReadFile(filepath.Join(dir, "note..path1")); err != nil || string(data) != "note..path1" {
				t.Fatal(string(data), err)
			}
			if name == "new file" {
				if data, err := os.ReadFile(filepath.Join(dir, "note")); err != nil || string(data) != "note" {
					t.Fatal(string(data), err)
				}
			}
		})
	}
}

func TestRealRcloneChangedConflictCopiesStopBeforePropagation(t *testing.T) {
	if _, err := exec.LookPath("rclone"); err != nil {
		t.Skip("rclone unavailable")
	}
	for _, phase := range []string{"before", "after"} {
		t.Run(phase, func(t *testing.T) {
			e := fixture(t)
			task := addTask(t, e, "both")
			if _, err := e.DB.Exec("INSERT INTO conflict_policies(account,policy) VALUES(?,'cloud')", accountID); err != nil {
				t.Fatal(err)
			}
			write := func(dir, name, value string, seconds int) {
				t.Helper()
				p := filepath.Join(dir, name)
				if err := os.WriteFile(p, []byte(value), 0600); err != nil {
					t.Fatal(err)
				}
				stamp := time.Unix(1700000000+int64(seconds), 0)
				if err := os.Chtimes(p, stamp, stamp); err != nil {
					t.Fatal(err)
				}
			}
			write(task.Remote, "note", "old", 0)
			if err := e.runTask(context.Background(), task); err != nil {
				t.Fatal(err)
			}
			write(task.Remote, "note", "B", 20)
			write(task.Local, "note", "A", 10)
			calls, hashes := 0, 0
			e.Runner = func(ctx context.Context, a Account, args []string, check func() error) ([]byte, error) {
				if args[0] == "bisync" {
					calls++
				}
				if args[0] == "hashsum" {
					hashes++
					if phase == "before" && hashes == 1 {
						write(task.Local, "note..path2", "C", 20)
					}
					if phase == "after" && hashes == 3 {
						write(task.Local, "note", "C", 20)
					}
				}
				return e.runProcess(ctx, a, args, check)
			}
			tasks, err := e.tasks()
			if err != nil {
				t.Fatal(err)
			}
			err = e.runTask(context.Background(), tasks[0])
			if safeError(err) != conflictStopped || calls != 1 {
				t.Fatal(err, calls, hashes)
			}
			data, err := os.ReadFile(filepath.Join(task.Remote, "note..path2"))
			if err != nil || string(data) != "B" {
				t.Fatal(string(data), err)
			}
		})
	}
}

func TestRealRcloneSelectiveRecoveryVerification(t *testing.T) {
	if _, err := exec.LookPath("rclone"); err != nil {
		t.Skip("rclone unavailable")
	}
	for _, provider := range []string{"drive", "dropbox"} {
		t.Run(provider, func(t *testing.T) {
			e := fixture(t)
			task := addTask(t, e, "both")
			a, err := e.account(accountID)
			if err != nil {
				t.Fatal(err)
			}
			const selected = "#same size [1].txt"
			for _, root := range []string{task.Local, task.Remote} {
				for _, name := range []string{selected, "skip.txt", ".panasms-cloud-access-" + task.ID} {
					if err := os.WriteFile(filepath.Join(root, name), []byte("original"), 0600); err != nil {
						t.Fatal(err)
					}
				}
			}
			check := func() error { return nil }
			verify := func() error {
				return e.verifyRecovery(context.Background(), Account{Provider: provider}, task, nil, check)
			}
			mode := "match"
			downloads := 0
			e.Runner = func(ctx context.Context, _ Account, args []string, guard func() error) ([]byte, error) {
				if args[0] == "check" {
					downloads++
					idx := slices.Index(args, "--files-from-raw")
					if idx < 0 || !slices.Contains(args, "--download") {
						t.Fatal(args)
					}
					raw, err := os.ReadFile(args[idx+1])
					if err != nil || string(raw) != selected+"\n" {
						t.Fatal(string(raw), err)
					}
					if mode == "partial" {
						return nil, nil
					}
				}
				raw, err := e.runProcess(ctx, a, args, guard)
				if err != nil || args[0] != "lsjson" || args[1] == task.Local {
					return raw, err
				}
				var entries []Entry
				if err := json.Unmarshal(raw, &entries); err != nil {
					t.Fatal(err)
				}
				for i, item := range entries {
					if item.Path != selected {
						continue
					}
					switch mode {
					case "missing", "partial":
						entries[i].Hashes = nil
					case "invalid":
						entries[i].Hashes = map[string]string{"md5": "x", "dropbox": "x"}
					case "duplicate":
						entries = append(entries, item)
					case "different":
						entries[i].Size++
					case "absent":
						entries = slices.Delete(entries, i, i+1)
					}
					break
				}
				return json.Marshal(entries)
			}
			if err := verify(); err != nil || downloads != 0 {
				t.Fatal(err, downloads)
			}
			for _, mode = range []string{"missing", "invalid", "partial", "duplicate", "different", "absent"} {
				downloads = 0
				err := verify()
				shouldPass := mode == "missing" || mode == "invalid"
				if (err == nil) != shouldPass || (downloads == 1) != (shouldPass || mode == "partial") {
					t.Fatal(mode, err, downloads)
				}
			}
			mode = "changed"
			downloads = 0
			if err := os.WriteFile(filepath.Join(task.Local, selected), []byte("modified"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := verify(); err == nil || downloads != 1 {
				t.Fatal("same-size corruption accepted", err, downloads)
			}
			if files, _ := filepath.Glob(filepath.Join(e.Runtime, "verify-*")); len(files) != 0 {
				t.Fatal(files)
			}
		})
	}
}

func TestRealRcloneRejoinCloudOnly(t *testing.T) {
	if _, err := exec.LookPath("rclone"); err != nil {
		t.Skip("rclone unavailable")
	}
	for _, mode := range []string{"initial", "normal", "history", "stale", "identical", "retry"} {
		t.Run(mode, func(t *testing.T) {
			e := fixture(t)
			task := addTask(t, e, "both")
			const name = "page-06.pdf"
			for _, file := range []string{name, "stable"} {
				if err := os.WriteFile(filepath.Join(task.Remote, file), []byte("original"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			run := func() {
				t.Helper()
				tasks, err := e.tasks()
				if err != nil {
					t.Fatal(err)
				}
				if err = e.runTask(context.Background(), tasks[0]); err != nil {
					t.Fatal(err)
				}
			}
			saved := map[string][]byte{}
			if mode != "initial" {
				run()
				if mode == "stale" || mode == "identical" || mode == "retry" {
					files, _ := filepath.Glob(filepath.Join(e.Root, "tasks", task.ID, "*.lst"))
					if len(files) != 2 {
						t.Fatal(files)
					}
					for _, file := range files {
						data, err := os.ReadFile(file)
						if err != nil {
							t.Fatal(err)
						}
						saved[file] = data
					}
				}
				if mode != "identical" {
					if err := os.Remove(filepath.Join(task.Local, name)); err != nil {
						t.Fatal(err)
					}
				}
				if mode == "history" {
					if _, err := e.DB.Exec("UPDATE tasks SET initialized=-1"); err != nil {
						t.Fatal(err)
					}
				}
			}
			e.Runner = func(ctx context.Context, a Account, args []string, check func() error) ([]byte, error) {
				data, err := e.runProcess(ctx, a, args, check)
				if args[0] == "lsjson" && err == nil && !slices.Contains(args, "--files-only") {
					var entries []Entry
					if err := json.Unmarshal(data, &entries); err != nil {
						t.Fatal(err)
					}
					return json.Marshal(append(entries, Entry{Path: name, Size: 8}))
				}
				return data, err
			}
			run()
			for file, data := range saved {
				if err := os.WriteFile(file, data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			e.Runner = nil
			if mode == "retry" {
				if _, err := e.DB.Exec("CREATE TRIGGER fail_completion BEFORE UPDATE OF last_sync ON tasks BEGIN SELECT RAISE(FAIL,'completion failed'); END"); err != nil {
					t.Fatal(err)
				}
				tasks, err := e.tasks()
				if err != nil {
					t.Fatal(err)
				}
				if err = e.runTask(context.Background(), tasks[0]); err == nil || !strings.Contains(err.Error(), "completion failed") {
					t.Fatal(err)
				}
				if _, err = e.DB.Exec("DROP TRIGGER fail_completion"); err != nil {
					t.Fatal(err)
				}
				if err = os.Remove(filepath.Join(task.Local, name)); err != nil {
					t.Fatal(err)
				}
				run()
				for _, dir := range []string{task.Local, task.Remote} {
					if _, err = os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
						t.Fatal("later deletion lost", dir, err)
					}
				}
				return
			}
			run()
			for _, dir := range []string{task.Remote, task.Local} {
				data, err := os.ReadFile(filepath.Join(dir, name))
				if err != nil || string(data) != "original" {
					t.Errorf("%s: %q %v", dir, data, err)
				}
			}
		})
	}
}

func TestProviderLimits(t *testing.T) {
	for _, tc := range []struct {
		failure string
		retry   bool
	}{
		{"HTTP 429 Too Many Requests", true},
		{"googleapi: Error 403: userRateLimitExceeded", true},
		{"googleapi: Error 403: storageQuotaExceeded", false},
		{"Dropbox: insufficient_space", false},
	} {
		t.Run(tc.failure, func(t *testing.T) {
			e := fixture(t)
			task := addTask(t, e, "download")
			e.pauseError(task.ID, transferFailure(tc.failure))
			next := map[string]time.Time{accountID: time.Now().Add(time.Hour)}
			cycle := func() { e.cycle(context.Background(), next, map[string]int{}, func(bool) {}) }
			attempts := 0
			e.Runner = func(_ context.Context, _ Account, args []string, _ func() error) ([]byte, error) {
				if args[0] == "lsjson" {
					return []byte("[]"), nil
				}
				if args[0] != "copy" {
					t.Fatal(args)
				}
				attempts++
				return nil, nil
			}
			if !tc.retry {
				for range 3 {
					if _, err := e.DB.Exec("UPDATE tasks SET paused=0 WHERE id=?", task.ID); err != nil {
						t.Fatal(err)
					}
					e.pauseError(task.ID, transferFailure(tc.failure))
				}
			}
			for range 20 {
				cycle()
			}
			tasks, err := e.tasks()
			if err != nil || attempts != 0 || tasks[0].Paused != 1 || (tasks[0].RetryAt > 0) != tc.retry {
				t.Fatal(tasks, attempts, err)
			}
			if tc.retry {
				if _, err = e.DB.Exec("UPDATE tasks SET retry_at=1"); err != nil {
					t.Fatal(err)
				}
			} else if _, err = e.taskAction("task.resume", task.ID); err != nil {
				t.Fatal(err)
			}
			cycle()
			tasks, err = e.tasks()
			if err != nil || attempts != 1 || tasks[0].Paused != 0 || tasks[0].Status != "idle" || tasks[0].RetryCount != 0 {
				t.Fatal(tasks, attempts, err)
			}
		})
	}
}
