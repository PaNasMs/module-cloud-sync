package syncer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/PaNasMs/module-sdk/external"
)

const accountID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
const mount = `["8:0","/","/srv/test","ext4","/dev/test"]`

func fixture(t *testing.T) *Engine {
	t.Helper()
	dir := t.TempDir()
	e, err := Open(filepath.Join(dir, "state"), filepath.Join(dir, "runtime"), "owner", func(context.Context, string) (external.Access, error) {
		return external.Access{AccessToken: "temporary-access", TokenType: "Bearer", ExpiresAt: time.Now().Add(time.Hour), Scope: "https://www.googleapis.com/auth/drive"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	e.Mount = func(string) (string, error) { return mount, nil }
	e.Local = func(s string) (string, error) {
		if _, err := os.Stat(s); err != nil {
			return "", err
		}
		return s, nil
	}
	t.Cleanup(func() { e.Close() })
	_, err = e.DB.Exec("INSERT INTO accounts(id,provider,label,identity,cursor) VALUES(?,?,?,?,?)", accountID, "local", "Test", "owner", "cursor")
	if err != nil {
		t.Fatal(err)
	}
	if err = atomicFile(filepath.Join(e.Root, accountID+".conf"), []byte("[cloud]\ntype = local\n")); err != nil {
		t.Fatal(err)
	}
	return e
}
func addTask(t *testing.T, e *Engine, direction string) Task {
	t.Helper()
	local := filepath.Join(t.TempDir(), "local")
	os.Mkdir(local, 0700)
	task := Task{ID: newID(), Account: accountID, Name: "test", Local: local, Remote: filepath.Join(t.TempDir(), "remote"), Mount: mount, Direction: direction}
	os.Mkdir(task.Remote, 0700)
	_, err := e.DB.Exec("INSERT INTO tasks(id,account,name,local,remote,mount,direction) VALUES(?,?,?,?,?,?,?)", task.ID, task.Account, task.Name, task.Local, task.Remote, task.Mount, task.Direction)
	if err != nil {
		t.Fatal(err)
	}
	return task
}
func TestLegacySchemaAndState(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite3", filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE accounts(id TEXT PRIMARY KEY,provider TEXT NOT NULL,label TEXT NOT NULL,identity TEXT NOT NULL,cursor TEXT NOT NULL DEFAULT '',error TEXT NOT NULL DEFAULT ''); INSERT INTO accounts(id,provider,label,identity) VALUES('legacy','drive','Preserve','identity');`)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	e, err := Open(dir, t.TempDir(), "owner", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	s, err := e.State()
	if err != nil || len(s.Accounts) != 1 || s.Accounts[0].Label != "Preserve" {
		t.Fatalf("%+v %v", s, err)
	}
	raw, _ := json.Marshal(s)
	if strings.Contains(string(raw), "grant_id") {
		t.Fatal("grant leaked")
	}
}
func TestMountIdentityPreservesPythonEncoding(t *testing.T) {
	raw := "1 0 8:0 / /srv/test rw - ext4 /dev/test rw\n"
	m, err := mountFrom(raw, "/srv/test/folder")
	if err != nil || !sameMount(m, `["8:0", "/", "/srv/test", "ext4", "/dev/test"]`) {
		t.Fatal(m, err)
	}
	if _, err = mountFrom("1 0 8:0 / /srv/test rw - nfs server:/data rw", "/srv/test"); err == nil {
		t.Fatal("network accepted")
	}
}
func TestVolumeLossStopsBeforeRclone(t *testing.T) {
	e := fixture(t)
	task := addTask(t, e, "upload")
	e.Mount = func(string) (string, error) { return "other", nil }
	e.Runner = func(context.Context, Account, []string, func() error) ([]byte, error) {
		t.Fatal("transfer started")
		return nil, nil
	}
	if err := e.runTask(context.Background(), task); err == nil {
		t.Fatal("missing rejection")
	}
}
func TestInitialBisyncAndInterruptedInitialization(t *testing.T) {
	e := fixture(t)
	task := addTask(t, e, "both")
	os.WriteFile(filepath.Join(task.Local, "keep"), []byte("keep"), 0600)
	e.Runner = func(_ context.Context, _ Account, args []string, _ func() error) ([]byte, error) {
		if args[0] != "lsjson" {
			t.Fatal("unsafe bisync started")
		}
		return []byte(`[{"Path":"existing","IsDir":false}]`), nil
	}
	if err := e.runTask(context.Background(), task); err == nil || !strings.Contains(err.Error(), "one folder") {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(task.Local, "keep"))
	e.Runner = func(_ context.Context, _ Account, args []string, _ func() error) ([]byte, error) {
		if args[0] == "lsjson" {
			return []byte(`[]`), nil
		}
		return nil, errRotated
	}
	if err := e.runTask(context.Background(), task); err == nil || err.Error() != recoveryMessage {
		t.Fatal(err)
	}
	tasks, _ := e.tasks()
	if tasks[0].Initialized != -1 {
		t.Fatal("initialization not persisted")
	}
	if err := e.runTask(context.Background(), tasks[0]); err == nil || !errors.Is(err, errRotated) {
		t.Fatal("unsafe retry", err)
	}
}
func TestCopyRotationAndSnapshot(t *testing.T) {
	e := fixture(t)
	task := addTask(t, e, "download")
	calls := 0
	listings := 0
	e.Runner = func(_ context.Context, _ Account, args []string, _ func() error) ([]byte, error) {
		if args[0] == "lsjson" {
			listings++
			return []byte(`[]`), nil
		}
		calls++
		if args[0] != "copy" || !strings.Contains(strings.Join(args, " "), "--backup-dir") {
			t.Fatal(args)
		}
		if calls == 1 {
			return nil, errRotated
		}
		return nil, nil
	}
	if err := e.runTask(context.Background(), task); err != nil {
		t.Fatal(err)
	}
	if calls != 2 || listings != 1 {
		t.Fatal(calls, listings)
	}
	s, _ := e.State()
	if s.Tasks[0].Status != "idle" || len(s.History) != 1 {
		t.Fatal(s)
	}
}
func TestTaskRemovalAndRestart(t *testing.T) {
	e := fixture(t)
	task := addTask(t, e, "both")
	e.DB.Exec("UPDATE tasks SET status='running',initialized=-1")
	if _, err := e.taskAction("task.remove", task.ID); err == nil {
		t.Fatal("removed running")
	}
	if _, err := e.taskAction("task.pause", task.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.initialize(); err != nil {
		t.Fatal(err)
	}
	tasks, _ := e.tasks()
	if tasks[0].Paused != 1 || tasks[0].Status != "idle" || tasks[0].Initialized != -1 {
		t.Fatal(tasks)
	}
}
func TestGrantRechecksAndRevocationErasesRuntime(t *testing.T) {
	e := fixture(t)
	a := Account{ID: accountID, Provider: "drive", Grant: strings.Repeat("f", 32), Owner: "owner"}
	calls := 0
	e.Broker = func(context.Context, string) (external.Access, error) {
		calls++
		if calls > 1 {
			return external.Access{}, &external.Error{Status: 403, Code: "denied"}
		}
		return external.Access{AccessToken: "secret-access", Scope: "https://www.googleapis.com/auth/drive", TokenType: "Bearer", ExpiresAt: time.Now().Add(time.Hour)}, nil
	}
	if _, err := e.ensure(context.Background(), a, false); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(e.config(a))
	if err != nil || strings.Contains(string(b), "refresh_token") || !strings.Contains(e.config(a), e.Runtime) {
		t.Fatal(string(b), err)
	}
	l := e.tokens[a.ID]
	l.Checked = time.Now().Add(-31 * time.Second)
	e.tokens[a.ID] = l
	if _, err = e.ensure(context.Background(), a, false); err == nil {
		t.Fatal("cached authorization bypassed")
	}
	if _, err = os.Stat(e.config(a)); !os.IsNotExist(err) {
		t.Fatal("runtime credentials retained")
	}
}

type doFunc func(*http.Request) (*http.Response, error)

func (f doFunc) Do(r *http.Request) (*http.Response, error) { return f(r) }
func TestCloudCursorFailureDoesNotAdvance(t *testing.T) {
	e := fixture(t)
	a := Account{ID: accountID, Provider: "drive", Grant: strings.Repeat("f", 32), Owner: "owner", Cursor: "original"}
	count := 0
	e.HTTP = doFunc(func(*http.Request) (*http.Response, error) {
		count++
		if count > 1 {
			return nil, errors.New("offline")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"changes":[{}],"nextPageToken":"next"}`))}, nil
	})
	if _, _, err := e.poll(context.Background(), a); err == nil {
		t.Fatal("failure hidden")
	}
	row, _ := e.account(accountID)
	if row.Cursor != "cursor" {
		t.Fatal(row)
	}
}
func TestFailedReconnectPreservesConfig(t *testing.T) {
	e := fixture(t)
	e.DB.Exec("UPDATE accounts SET provider='drive',grant_id=?,owner='owner'", strings.Repeat("a", 32))
	a, _ := e.account(accountID)
	e.ensure(context.Background(), a, true)
	old, _ := os.ReadFile(e.config(a))
	e.HTTP = doFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"user":{"permissionId":"different"}}`))}, nil
	})
	_, err := e.saveAccount(context.Background(), map[string]any{"id": accountID, "provider": "drive", "grantId": strings.Repeat("b", 32)})
	if err == nil {
		t.Fatal("identity replacement accepted")
	}
	current, _ := e.account(accountID)
	data, _ := os.ReadFile(e.config(a))
	if current.Grant != a.Grant || string(old) != string(data) {
		t.Fatal("previous consent corrupted")
	}
}
func TestWatcherIncludesNewSubdirectories(t *testing.T) {
	w, err := newWatcher()
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	root := t.TempDir()
	if err = w.Add(root, "task"); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(root, "sub")
	os.Mkdir(sub, 0700)
	if _, err = w.Drain(); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(sub, "file"), []byte("x"), 0600)
	affected, err := w.Drain()
	if err != nil || !affected["task"] {
		t.Fatal(affected, err)
	}
	affected, err = w.Drain()
	if err != nil || len(affected) != 0 {
		t.Fatal("idle watcher activity")
	}
}
func TestRevocationAlwaysReapsRclone(t *testing.T) {
	e := fixture(t)
	bin := t.TempDir()
	pidfile := filepath.Join(bin, "pid")
	script := "#!/bin/sh\necho $$ > '" + pidfile + "'\nexec sleep 120\n"
	os.WriteFile(filepath.Join(bin, "rclone"), []byte(script), 0700)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	a := Account{ID: accountID, Provider: "drive", Grant: strings.Repeat("f", 32), Owner: "owner"}
	e.Broker = func(context.Context, string) (external.Access, error) {
		return external.Access{}, &external.Error{Status: 403}
	}
	_, err := e.runProcess(context.Background(), a, []string{"copy"}, nil)
	if err == nil {
		t.Fatal("revocation ignored")
	}
	raw, _ := os.ReadFile(pidfile)
	var pid int
	fmt.Sscan(string(raw), &pid)
	if pid == 0 {
		t.Fatal("process never started")
	}
	if syscall.Kill(pid, 0) == nil {
		t.Fatal("rclone leaked")
	}
}
func TestWorkerRPCAndShutdown(t *testing.T) {
	e := fixture(t)
	task := addTask(t, e, "both")
	if _, err := e.DB.Exec("UPDATE tasks SET paused=1"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- e.Serve(ctx, func(bool) {}) }()
	path := filepath.Join(e.Root, "worker.sock")
	var conn net.Conn
	var err error
	for range 100 {
		conn, err = net.Dial("unix", path)
		if err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	json.NewEncoder(conn).Encode(map[string]string{"mode": "state"})
	var result State
	if err = json.NewDecoder(conn).Decode(&result); err != nil {
		t.Fatal(err)
	}
	conn.Close()
	conn, err = net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	if err = json.NewEncoder(conn).Encode(map[string]string{"mode": "sync-roots"}); err != nil {
		t.Fatal(err)
	}
	var roots map[string]string
	if err = json.NewDecoder(conn).Decode(&roots); err != nil || len(roots) != 1 || roots[task.Local] != "both" {
		t.Fatal(roots, err)
	}
	conn.Close()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("worker stuck")
	}
}
func TestRealRcloneLocalTransfers(t *testing.T) {
	if _, err := exec.LookPath("rclone"); err != nil {
		t.Skip("rclone unavailable")
	}
	for _, direction := range []string{"upload", "download", "both"} {
		t.Run(direction, func(t *testing.T) {
			e := fixture(t)
			task := addTask(t, e, direction)
			source, dest := task.Local, task.Remote
			if direction == "download" {
				source, dest = dest, source
			}
			os.WriteFile(filepath.Join(source, "file"), []byte("first"), 0600)
			if direction == "both" {
				for i := range 20 {
					os.WriteFile(filepath.Join(source, fmt.Sprint(i)), []byte("unchanged"), 0600)
				}
			}
			if err := e.runTask(context.Background(), task); err != nil {
				t.Fatal(err)
			}
			b, _ := os.ReadFile(filepath.Join(dest, "file"))
			if string(b) != "first" {
				t.Fatal(string(b))
			}
			task.Initialized = 1
			os.WriteFile(filepath.Join(source, "file"), []byte("second longer"), 0600)
			if err := e.runTask(context.Background(), task); err != nil {
				t.Fatal(err)
			}
			b, _ = os.ReadFile(filepath.Join(dest, "file"))
			if string(b) != "second longer" {
				t.Fatal(string(b))
			}
			if direction != "both" {
				os.Remove(filepath.Join(source, "file"))
				if err := e.runTask(context.Background(), task); err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(filepath.Join(dest, "file")); err != nil {
					t.Fatal("deletion propagated")
				}
			}
		})
	}
}

func TestRealRcloneEmptyTwoWayThenChanges(t *testing.T) {
	if _, err := exec.LookPath("rclone"); err != nil {
		t.Skip("rclone unavailable")
	}
	e := fixture(t)
	task := addTask(t, e, "both")
	run := func() {
		t.Helper()
		if err := e.runTask(context.Background(), task); err != nil {
			t.Fatal(err)
		}
		task.Initialized = 1
	}
	run()
	run()
	if err := os.WriteFile(filepath.Join(task.Local, "from-nas"), []byte("first"), 0600); err != nil {
		t.Fatal(err)
	}
	run()
	if raw, err := os.ReadFile(filepath.Join(task.Remote, "from-nas")); err != nil || string(raw) != "first" {
		t.Fatalf("upload: %q %v", raw, err)
	}
	if err := os.WriteFile(filepath.Join(task.Remote, "from-cloud"), []byte("second"), 0600); err != nil {
		t.Fatal(err)
	}
	run()
	if raw, err := os.ReadFile(filepath.Join(task.Local, "from-cloud")); err != nil || string(raw) != "second" {
		t.Fatalf("download: %q %v", raw, err)
	}
	if err := os.Remove(filepath.Join(task.Remote, ".panasms-cloud-access-"+task.ID)); err != nil {
		t.Fatal(err)
	}
	if err := e.runTask(context.Background(), task); err == nil {
		t.Fatal("missing cloud access marker accepted")
	}
	if _, err := os.Stat(filepath.Join(task.Remote, ".panasms-cloud-access-"+task.ID)); !os.IsNotExist(err) {
		t.Fatal("missing marker was recreated")
	}
	if raw, err := os.ReadFile(filepath.Join(task.Local, "from-cloud")); err != nil || string(raw) != "second" {
		t.Fatalf("local data changed after loss of marker: %q %v", raw, err)
	}
}

func TestRetryStatusContext(t *testing.T) {
	for _, code := range []string{"429", "502", "503"} {
		for _, line := range []string{
			`{"msg":"directory not found","time":"2026-12-13T21:23:23.111` + code + `Z","object":"timeout/file","source":"walk.go:503"}`,
			"directory not found: /archive/" + code + ".txt",
			"directory not found: size 111" + code,
		} {
			if err := transferFailure(line); err.Error() != genericTransferError {
				t.Errorf("%s: %v", line, err)
			}
		}
		for _, line := range []string{"HTTP/2 " + code, "googleapi: Error " + code + ": failure", `{"msg":"operation failed","error":"` + code + `"}`} {
			if err := transferFailure(line); recoveryKind(err) != "retry" {
				t.Errorf("%s: %v", line, err)
			}
		}
	}
}

func TestTransferFailureClassificationAndRedaction(t *testing.T) {
	for _, tc := range []struct{ log, want string }{
		{"dial tcp: connection refused", "Cloud is unreachable; retry later."},
		{"401 Unauthorized", "Account authorization expired or access was denied. Reconnect the account."},
		{`{"level":"error","msg":"corrupted on transfer: sizes differ 1479 vs 1874"}`, transferSizeMessage},
		{`{"level":"error","msg":"corrupted on transfer: sizes differ 1479 vs 1874","object":"unauthorized.txt"}`, transferSizeMessage},
		{"corrupted on transfer: sizes differ 429 vs 503", transferSizeMessage},
		{"corrupted on transfer: sizes differ 278 vs 265\nBisync aborted. Must run --resync to recover.", recoveryMessage},
		{"corrupted on transfer: sizes differ 278 vs 265\ntoo many deletes", "Safety check stopped the task: too many files changed or were deleted. Review both folders before retrying."},
		{"Failed to bisync: unknown failure", "Cloud operation failed. Check account access, folder availability and quota; reconnect if necessary."},
		{"cannot find prior Path1 or Path2 listings", recoveryMessage},
		{"Bisync aborted. Must run --resync to recover.", recoveryMessage},
		{"4 differences found\nFailed to check with 4 errors", recoveryMessage},
		{"too many deletes", "Safety check stopped the task: too many files changed or were deleted. Review both folders before retrying."},
	} {
		if got := transferFailure(tc.log).Error(); got != tc.want {
			t.Fatalf("%q: %q", tc.log, got)
		}
	}
	log := redactTransferLog(`Authorization: Bearer secret1 {"access_token":"secret2","refresh_token":"secret3"} client_secret=secret4 https://provider.test/?code=secret5`)
	for _, secret := range []string{"secret1", "secret2", "secret3", "secret4", "secret5"} {
		if strings.Contains(log, secret) {
			t.Fatal("credential retained in log")
		}
	}
}
func TestNoDiskScanOnIdleMonitor(t *testing.T) {
	e := fixture(t)
	task := addTask(t, e, "upload")
	var calls atomic.Int32
	e.Local = func(s string) (string, error) { calls.Add(1); return s, nil }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.monitor(ctx); close(done) }()
	time.Sleep(2300 * time.Millisecond)
	cancel()
	<-done
	if calls.Load() != 1 {
		t.Fatal("rescanned idle tree", calls.Load())
	}
	_ = task
}

func TestPausedTaskNeverStarts(t *testing.T) {
	e := fixture(t)
	task := addTask(t, e, "upload")
	e.DB.Exec("UPDATE tasks SET paused=1")
	e.Runner = func(context.Context, Account, []string, func() error) ([]byte, error) {
		t.Fatal("paused task started")
		return nil, nil
	}
	e.cycle(context.Background(), map[string]time.Time{}, map[string]int{}, func(bool) {})
	tasks, _ := e.tasks()
	if tasks[0].ID != task.ID || tasks[0].Paused != 1 {
		t.Fatal(tasks)
	}
}
func TestOverlapPreventsCloudAccess(t *testing.T) {
	e := fixture(t)
	task := addTask(t, e, "upload")
	nested := filepath.Join(task.Local, "nested")
	os.Mkdir(nested, 0700)
	e.Runner = func(context.Context, Account, []string, func() error) ([]byte, error) {
		t.Fatal("cloud called for overlapping task")
		return nil, nil
	}
	_, err := e.Action(context.Background(), map[string]any{"action": "task.create", "account": accountID, "local": nested, "remote": "other", "direction": "upload"})
	if err == nil || !strings.Contains(err.Error(), "overlap") {
		t.Fatal(err)
	}
}
func TestGoDriveConfigNeverFallsBackToLegacyCredentials(t *testing.T) {
	e := fixture(t)
	a := Account{ID: accountID, Provider: "drive", Owner: "owner"}
	e.Runner = func(context.Context, Account, []string, func() error) ([]byte, error) {
		t.Fatal("legacy Drive credentials used")
		return nil, nil
	}
	if _, err := e.token(context.Background(), a); err == nil {
		t.Fatal("ungranted account accepted")
	}
}

func TestFolderCreationRejectsTraversalAndLinks(t *testing.T) {
	e := fixture(t)
	parent := t.TempDir()
	for _, name := range []string{"..", "../outside", "nested/child", "", " bad", "bad\x00name"} {
		if _, err := e.createLocalFolder(parent, name); err == nil {
			t.Fatalf("accepted invalid name %q", name)
		}
	}
	if _, err := e.createLocalFolder(parent, "Documents"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.createLocalFolder(parent, "Documents"); err == nil {
		t.Fatal("accepted existing folder")
	}
	link := filepath.Join(parent, "link")
	if err := os.Symlink(filepath.Join(parent, "Documents"), link); err != nil {
		t.Fatal(err)
	}
	if _, err := e.createLocalFolder(link, "Escape"); err == nil {
		t.Fatal("followed symlink parent")
	}
	if _, err := os.Stat(filepath.Join(parent, "Documents", "Escape")); !os.IsNotExist(err) {
		t.Fatal("created through symlink")
	}
}
func TestLocalBrowserRejectsSystemAndTraversal(t *testing.T) {
	for _, path := range []string{"/etc", "/", "/srv/../etc", "relative"} {
		if _, err := browseLocal(path); err == nil {
			t.Fatalf("accepted %s", path)
		}
	}
}

func TestVolumeRootsUseMountsAndDeduplicateAliases(t *testing.T) {
	raw := "1 0 8:1 / / rw - ext4 /dev/mmcblk0p2 rw\n" +
		"2 1 9:0 / /home rw - ext4 /dev/md127 rw\n" +
		"3 1 9:0 / /srv rw - ext4 /dev/md127 rw\n" +
		"4 1 0:1 / /proc rw - proc proc rw\n"
	roots := volumeRoots(raw)
	if len(roots) != 2 {
		t.Fatalf("expected system and one data volume, got %+v", roots)
	}
	if roots[0].Path != "/" || roots[0].Reason == "" {
		t.Fatalf("system root must not be a sync destination: %+v", roots[0])
	}
	if roots[1].Path != "/srv" || roots[1].Kind != "volume" || roots[1].Reason != "" {
		t.Fatalf("wrong data mount: %+v", roots[1])
	}
}

func TestBlockMountNamesMatchFileManager(t *testing.T) {
	blocks := []namedBlock{{Name: "md127", Path: "/dev/md127", Type: "raid5", Children: []namedBlock{{Name: "md127p1", Type: "part", Label: "data", Mountpoints: []string{"/srv/data"}}}}, {Name: "sda", Model: "USB Disk", Children: []namedBlock{{Name: "sda1", Label: "Photos", Mountpoints: []string{"/media/photos"}}, {Name: "sda2", Label: "Backup", Mountpoints: []string{"/media/backup"}}}}}
	names := blockMountNames(blocks, map[string]string{"/dev/md127": "Storage"})
	if names["/srv/data"] != "Storage" || names["/media/photos"] != "USB Disk · Photos" {
		t.Fatalf("wrong mount labels: %+v", names)
	}
}

func TestVolumeRecoveryPreservesManualPauseAndWrongMount(t *testing.T) {
	e := fixture(t)
	task := addTask(t, e, "download")
	e.pauseError(task.ID, problem("Local volume changed or is unavailable"))
	e.Mount = func(string) (string, error) { return "wrong-volume", nil }
	e.recoverVolumes()
	tasks, _ := e.tasks()
	if tasks[0].Paused != 1 {
		t.Fatal("resumed on different volume")
	}
	e.Mount = func(string) (string, error) { return mount, nil }
	e.recoveryCheck = time.Time{}
	e.recoverVolumes()
	tasks, _ = e.tasks()
	if tasks[0].Paused != 0 || tasks[0].Status != "queued" || tasks[0].Dirty != 1 {
		t.Fatal("did not recover", tasks)
	}
	e.pauseError(task.ID, problem("Local volume changed or is unavailable"))
	if _, err := e.taskAction("task.pause", task.ID); err != nil {
		t.Fatal(err)
	}
	e.recoveryCheck = time.Time{}
	e.recoverVolumes()
	tasks, _ = e.tasks()
	if tasks[0].Paused != 1 {
		t.Fatal("overrode manual pause")
	}
}

func TestPausedAccountHealthDoesNotPollOrAdvanceCursor(t *testing.T) {
	e := fixture(t)
	task := addTask(t, e, "download")
	_, err := e.DB.Exec("UPDATE accounts SET provider='drive',grant_id=?,owner='owner',error='stale'", strings.Repeat("a", 32))
	if err != nil {
		t.Fatal(err)
	}
	e.taskAction("task.pause", task.ID)
	calls := 0
	e.Broker = func(context.Context, string) (external.Access, error) {
		calls++
		return external.Access{}, errors.New("offline")
	}
	next := map[string]time.Time{}
	failures := map[string]int{}
	e.cycle(context.Background(), next, failures, func(bool) { t.Fatal("transfer while paused") })
	e.cycle(context.Background(), next, failures, func(bool) {})
	if calls != 1 {
		t.Fatal("retry backoff ignored", calls)
	}
	e.Broker = func(context.Context, string) (external.Access, error) {
		return external.Access{AccessToken: "test", Scope: "https://www.googleapis.com/auth/drive", TokenType: "Bearer", ExpiresAt: time.Now().Add(time.Hour)}, nil
	}
	e.Runner = func(context.Context, Account, []string, func() error) ([]byte, error) {
		t.Fatal("paused account polled")
		return nil, nil
	}
	delete(next, accountID)
	e.cycle(context.Background(), next, failures, func(bool) {})
	accounts, _ := e.accounts()
	if accounts[0].Error != "" || accounts[0].Cursor != "cursor" {
		t.Fatal(accounts)
	}
	tasks, _ := e.tasks()
	if tasks[0].Paused != 1 {
		t.Fatal("manual pause changed")
	}
}

func TestPrivateStatePermissions(t *testing.T) {
	e := fixture(t)
	for _, name := range []string{"state.db", "state.db-wal", "state.db-shm", accountID + ".conf"} {
		info, err := os.Stat(filepath.Join(e.Root, name))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm()&0077 != 0 {
			t.Fatalf("private %s has mode %o", name, info.Mode().Perm())
		}
	}
}

func TestDropboxGrantRotationAndProviderIsolation(t *testing.T) {
	e := fixture(t)
	a := Account{ID: accountID, Provider: "dropbox", Grant: strings.Repeat("f", 32), Owner: "owner"}
	scope := "account_info.read files.metadata.read files.content.read files.content.write"
	token := "first"
	e.Broker = func(context.Context, string) (external.Access, error) {
		return external.Access{AccessToken: token, TokenType: "Bearer", ExpiresAt: time.Now().Add(time.Hour), Scope: scope}, nil
	}
	if _, err := e.ensure(context.Background(), a, true); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(e.config(a))
	if !strings.Contains(string(raw), "type = dropbox") || strings.Contains(string(raw), "refresh_token") {
		t.Fatal("wrong runtime credential")
	}
	token = "second"
	if rotated, err := e.ensure(context.Background(), a, true); err != nil || !rotated {
		t.Fatal(rotated, err)
	}
	scope = "https://www.googleapis.com/auth/drive"
	if _, err := e.ensure(context.Background(), a, true); err == nil {
		t.Fatal("Google grant accepted for Dropbox")
	}
}

func TestDropboxCursorPaginationAndIdle(t *testing.T) {
	e := fixture(t)
	a := Account{ID: accountID, Provider: "dropbox", Grant: strings.Repeat("f", 32), Owner: "owner", Cursor: "first"}
	e.Broker = func(context.Context, string) (external.Access, error) {
		return external.Access{AccessToken: "temporary", TokenType: "Bearer", ExpiresAt: time.Now().Add(time.Hour), Scope: "account_info.read files.metadata.read files.content.read files.content.write"}, nil
	}
	calls := 0
	e.HTTP = doFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Method != "POST" || r.URL.String() != "https://api.dropboxapi.com/2/files/list_folder/continue" {
			t.Fatal(r.URL)
		}
		var body map[string]string
		json.NewDecoder(r.Body).Decode(&body)
		response := `{"entries":[],"cursor":"third","has_more":false}`
		if calls == 1 {
			if body["cursor"] != "first" {
				t.Fatal(body)
			}
			response = `{"entries":[{".tag":"file"}],"cursor":"second","has_more":true}`
		} else if calls == 2 && body["cursor"] != "second" {
			t.Fatal(body)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(response))}, nil
	})
	cursor, changed, err := e.poll(context.Background(), a)
	if err != nil || !changed || cursor != "third" || calls != 2 {
		t.Fatal(cursor, changed, err, calls)
	}
	a.Cursor = cursor
	if _, changed, err = e.poll(context.Background(), a); err != nil || changed {
		t.Fatal(changed, err)
	}
}

func TestDropboxFoldersOverlapIgnoringCase(t *testing.T) {
	e := fixture(t)
	task := addTask(t, e, "download")
	e.DB.Exec("UPDATE accounts SET provider='dropbox'")
	e.DB.Exec("UPDATE tasks SET remote='Invoices' WHERE id=?", task.ID)
	_, err := e.Action(context.Background(), map[string]any{"action": "task.create", "account": accountID, "local": t.TempDir(), "remote": "invoices/2026", "direction": "download"})
	if err == nil || !strings.Contains(err.Error(), "must not overlap") {
		t.Fatal(err)
	}
}

func TestReconnectResumesAuthorizationRecoveryOnly(t *testing.T) {
	for _, recovery := range []string{"authorization", "", "volume", "history"} {
		t.Run("recovery_"+recovery, func(t *testing.T) {
			e := fixture(t)
			task := addTask(t, e, "both")
			e.DB.Exec("UPDATE accounts SET provider='drive',grant_id=?,owner='owner'", strings.Repeat("a", 32))
			e.DB.Exec("UPDATE tasks SET paused=1,status='error',error='existing error',recovery=?,retry_at=123,retry_count=4 WHERE id=?", recovery, task.ID)
			e.HTTP = doFunc(func(r *http.Request) (*http.Response, error) {
				body := `{"user":{"permissionId":"owner"}}`
				if strings.Contains(r.URL.Path, "startPageToken") {
					body = `{"startPageToken":"new-cursor"}`
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			if _, err := e.saveAccount(context.Background(), map[string]any{"id": accountID, "provider": "drive", "grantId": strings.Repeat("b", 32)}); err != nil {
				t.Fatal(err)
			}
			var paused, attempts int
			var retry int64
			var status, remaining, message string
			if err := e.DB.QueryRow("SELECT paused,status,recovery,error,retry_at,retry_count FROM tasks WHERE id=?", task.ID).Scan(&paused, &status, &remaining, &message, &retry, &attempts); err != nil {
				t.Fatal(err)
			}
			if recovery == "authorization" {
				if paused != 0 || status != "queued" || remaining != "" || message != "" || retry != 0 || attempts != 0 {
					t.Fatal("authorization recovery was not resumed", paused, status, remaining, message, retry, attempts)
				}
			} else {
				if paused != 1 || remaining != recovery {
					t.Fatal("manual pause or unrelated recovery changed", paused, remaining)
				}
				if recovery != "" && (status != "error" || message != "existing error" || retry != 123 || attempts != 4) {
					t.Fatal("unrelated recovery was reset", status, message, retry, attempts)
				}
			}
		})
	}
}

func TestOneDriveAccountAndChanges(t *testing.T) {
	e := fixture(t)
	ctx := context.Background()
	scope := oneDriveScope
	e.Broker = func(context.Context, string) (external.Access, error) {
		return external.Access{AccessToken: "fixture", TokenType: "Bearer", ExpiresAt: time.Now().Add(time.Hour), Scope: scope}, nil
	}
	const delta = graphRoot + "/root/delta?token="
	id := "b!test"
	status := 200
	calls := 0
	e.HTTP = doFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Method != "GET" || r.Header.Get("Authorization") != "Bearer fixture" {
			t.Fatal("request binding")
		}
		var data any
		switch r.URL.String() {
		case graphRoot + "?$select=id,driveType":
			data = map[string]string{"id": id, "driveType": "business"}
		case delta + "latest":
			data = map[string]any{"value": []any{}, "@odata.deltaLink": delta + "a"}
		case delta + "a":
			data = map[string]any{"value": []any{map[string]any{"deleted": map[string]any{}}}, "@odata.nextLink": delta + "b"}
		case delta + "b", delta + "c":
			data = map[string]any{"value": []any{}, "@odata.deltaLink": delta + "c"}
		default:
			t.Fatal("unexpected graph request", r.URL)
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(marshal(data)))}, nil
	})
	input := map[string]any{"provider": "onedrive", "grantId": strings.Repeat("a", 32)}
	result, err := e.saveAccount(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	input["id"] = result.(map[string]string)["id"]
	a, err := e.account(input["id"].(string))
	if err != nil || a.Identity != "business:b!test" || a.Cursor != delta+"a" {
		t.Fatal(a, err)
	}
	path, cleanup, err := e.refreshConfig(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	raw, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(raw), "drive_type = business\ndrive_id = b!test\n") {
		t.Fatal("missing drive settings", err)
	}
	cursor, changed, err := e.poll(ctx, a)
	if err != nil || !changed || cursor != delta+"c" {
		t.Fatal(cursor, changed, err)
	}
	a.Cursor = cursor
	if _, changed, err = e.poll(ctx, a); err != nil || changed {
		t.Fatal(changed, err)
	}
	for _, code := range []int{410, 429, 401} {
		status = code
		if _, _, err = e.poll(ctx, a); err == nil || (code == 410 && !errors.Is(err, errCursorExpired)) {
			t.Fatal(code, err)
		}
	}
	status = 200
	before := calls
	a.Cursor = "https://other.invalid/v1.0/me/drive/root/delta"
	if _, _, err = e.poll(ctx, a); err == nil || calls != before {
		t.Fatal("untrusted cursor")
	}
	id = "replacement"
	if _, err = e.saveAccount(ctx, input); err == nil {
		t.Fatal("drive changed")
	}
	scope = "repo"
	if _, err = e.ensure(ctx, a, true); err == nil {
		t.Fatal("wrong grant")
	}
	if _, err = oneDriveConfig("business:foo\nclient_id = bad"); err == nil {
		t.Fatal("invalid drive id")
	}
}

func TestOneDriveVaultLogs(t *testing.T) {
	const name = "Личное хранилище"
	const detail = "error listing: couldn't list files: invalidRequest: " + invalidVaultHandle
	for _, line := range []string{"2026/12/14 12:44:53 ERROR : " + name + ": " + detail, marshal(map[string]string{"level": "error", "object": name, "msg": detail}), marshal(map[string]string{"level": "error", "msg": name + ": " + detail})} {
		if got := vaultFromLog(redactTransferLog(line)); got != name {
			t.Fatal(got)
		}
	}
	for _, line := range []string{"ERROR : ordinary: " + detail, "ERROR : nested/Personal Vault: " + detail, "ERROR : Personal Vault: error listing: timeout\n" + detail} {
		if vaultFromLog(line) != "" {
			t.Fatal(line)
		}
	}
}

func TestRealRcloneVaultFilter(t *testing.T) {
	if _, err := exec.LookPath("rclone"); err != nil {
		t.Skip("rclone unavailable")
	}
	e := fixture(t)
	task := addTask(t, e, "both")
	const vault = "Личное хранилище"
	for _, dir := range []string{vault, "nested/" + vault} {
		if err := os.MkdirAll(filepath.Join(task.Remote, dir), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(task.Remote, dir, "document"), []byte("original"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	taskRoot := task.Remote
	task.Remote = ""
	attempts := 0
	e.Runner = func(ctx context.Context, a Account, args []string, check func() error) ([]byte, error) {
		args = append([]string(nil), args...)
		for i, s := range args {
			if s == "cloud:" {
				if a.vault == "" {
					if args[0] != "lsjson" {
						t.Fatal("unfiltered transfer")
					}
					attempts++
					return nil, &vaultListingError{vault}
				}
				args[i] = "cloud:" + taskRoot
			}
		}
		return e.runProcess(ctx, a, args, check)
	}
	if err := e.runTask(context.Background(), task); err != nil {
		t.Fatal(err)
	}
	if attempts != 1 {
		t.Fatal(attempts)
	}
	if _, err := os.Stat(filepath.Join(task.Local, vault, "document")); !os.IsNotExist(err) {
		t.Fatal("vault copied", err)
	}
	if data, err := os.ReadFile(filepath.Join(task.Local, "nested", vault, "document")); err != nil || string(data) != "original" {
		t.Fatal("nested folder skipped", err)
	}
}

func TestOneDriveTransferRoute(t *testing.T) {
	for _, tc := range []struct {
		provider, identity string
		bundled            bool
	}{
		{"onedrive", "personal:abc", true},
		{"onedrive", "business:abc", false},
		{"drive", "personal:abc", false},
		{"dropbox", "abc", false},
	} {
		a := Account{Provider: tc.provider, Identity: tc.identity}
		args := []string{"bisync", "/local", "cloud:", "--max-delete", bisyncLimit(a)}
		c := transferCommand(a, []string{"--config", "private.conf"}, args)
		want := "rclone --config private.conf --drive-skip-gdocs --drive-skip-shortcuts bisync /local cloud: --max-delete 5000"
		if tc.bundled {
			want = "/proc/self/exe onedrive-transfer --onedrive-upload-cutoff 4M --config private.conf bisync --track-renames --max-delete-renames-aware --color NEVER --conflict-loser pathname --conflict-suffix .path1,.path2 /local cloud: --max-delete 50"
		}
		if strings.Join(c.Args, " ") != want {
			t.Errorf("%s %s: %q", tc.provider, tc.identity, c.Args)
		}
	}
}

func TestTaskScanDeadline(t *testing.T) {
	e := fixture(t)
	task := addTask(t, e, "both")
	for _, limit := range []time.Duration{time.Hour, time.Minute} {
		start := time.Now()
		parent, cancel := context.WithTimeout(context.Background(), limit)
		window := min(limit, 15*time.Minute)
		e.Runner = func(ctx context.Context, _ Account, args []string, _ func() error) ([]byte, error) {
			deadline, ok := ctx.Deadline()
			if args[0] != "lsjson" || !ok || deadline.Before(start.Add(window)) || deadline.After(time.Now().Add(window)) {
				t.Fatalf("unexpected command or deadline: %s %v, want lsjson with %v timeout", args[0], deadline, window)
			}
			return nil, context.DeadlineExceeded
		}
		err := e.runTask(parent, task)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	}
}

func TestDriveLockAndWatch(t *testing.T) {
	e := fixture(t)
	task := addTask(t, e, "both")
	folder, err := os.Open(task.Local)
	if err != nil {
		t.Fatal(err)
	}
	defer folder.Close()
	if err = syscall.Flock(int(folder.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	e.Runner = func(_ context.Context, _ Account, args []string, _ func() error) ([]byte, error) {
		if args[0] == "lsjson" {
			return []byte("[]"), nil
		}
		if err := syscall.Flock(int(folder.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != syscall.EWOULDBLOCK {
			t.Fatalf("transfer unlocked: %v", err)
		}
		return nil, nil
	}
	if err = e.runTask(context.Background(), task); !errors.Is(err, errFolderBusy) {
		t.Fatal(err)
	}
	if err = syscall.Flock(int(folder.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if err = e.runTask(context.Background(), task); err != nil {
		t.Fatal(err)
	}
	if err = syscall.Flock(int(folder.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	w, err := newWatcher()
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err = w.Add(task.Local, task.ID); err != nil {
		t.Fatal(err)
	}
	private := filepath.Join(task.Local, ".panasms-drive-1000")
	if err = os.Mkdir(private, 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(private, "index"), []byte("index"), 0600); err != nil {
		t.Fatal(err)
	}
	if changes, err := w.Drain(); err != nil || len(changes) != 0 {
		t.Fatal(changes, err)
	}
	if err = os.Rename(filepath.Join(private, "index"), filepath.Join(task.Local, "published")); err != nil {
		t.Fatal(err)
	}
	if changes, err := w.Drain(); err != nil || !changes[task.ID] {
		t.Fatal(changes, err)
	}
}

func TestDrivePrivateStateStaysLocal(t *testing.T) {
	if _, err := exec.LookPath("rclone"); err != nil {
		t.Skip("rclone unavailable")
	}
	e := fixture(t)
	task := addTask(t, e, "both")
	for _, root := range []string{task.Local, task.Remote} {
		for _, dir := range []string{"", "nested"} {
			private := filepath.Join(root, dir, ".panasms-drive-1000")
			if err := os.MkdirAll(private, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(private, filepath.Base(root)), []byte("private"), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := os.WriteFile(filepath.Join(task.Remote, "nested", "document"), []byte("cloud"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := e.runTask(context.Background(), task); err != nil {
		t.Fatal(err)
	}
	task.Initialized = 1
	if err := os.WriteFile(filepath.Join(task.Local, "from-drive"), []byte("published"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := e.runTask(context.Background(), task); err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{task.Local, task.Remote} {
		for _, dir := range []string{"", "nested"} {
			files, err := os.ReadDir(filepath.Join(root, dir, ".panasms-drive-1000"))
			if err != nil || len(files) != 1 || files[0].Name() != filepath.Base(root) {
				t.Fatal(root, files, err)
			}
		}
		for name, want := range map[string]string{"nested/document": "cloud", "from-drive": "published"} {
			raw, err := os.ReadFile(filepath.Join(root, name))
			if err != nil || string(raw) != want {
				t.Fatal(name, err)
			}
		}
	}
}
