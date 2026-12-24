package syncer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/PaNasMs/module-sdk/external"
	"io"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func fixtureGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.test", "GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.test")
	b, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %s: %v", args, b, err)
	}
	return strings.TrimSpace(string(b))
}

func TestRepositoryAllRefsAndLocalProtection(t *testing.T) {
	e := fixture(t)
	tgt := t.TempDir()
	private := filepath.Join(tgt, ".panasms-drive-1000")
	if err := os.Mkdir(private, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(private, "index"), []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	src := t.TempDir()
	fixtureGit(t, src, "init", "-b", "main")
	os.WriteFile(filepath.Join(src, "data"), []byte("first"), 0664)
	fixtureGit(t, src, "add", ".")
	fixtureGit(t, src, "commit", "-m", "first")
	first := fixtureGit(t, src, "rev-parse", "HEAD")
	fixtureGit(t, src, "branch", "other")
	fixtureGit(t, src, "tag", "v1")
	execPath := fixtureGit(t, src, "--exec-path")
	server := httptest.NewServer(&cgi.Handler{Path: filepath.Join(execPath, "git-http-backend"), Env: []string{"GIT_PROJECT_ROOT=" + src, "GIT_HTTP_EXPORT_ALL=1"}})
	defer server.Close()
	task := Task{ID: newID(), Local: tgt}
	remote := server.URL + "/.git"
	update := func() error { return e.updateRepository(context.Background(), task, remote, "main", "test-secret") }
	if err := update(); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{"HEAD", "refs/remotes/origin/other", "refs/tags/v1"} {
		if got := fixtureGit(t, tgt, "rev-parse", ref); got != first {
			t.Fatal(ref, got)
		}
	}
	config, _ := os.ReadFile(filepath.Join(tgt, ".git", "config"))
	if strings.Contains(string(config), "test-secret") {
		t.Fatal("credential persisted")
	}
	expired := "refs/panasms/history/20000101T000000-01234567/remotes/origin/old"
	fixtureGit(t, tgt, "update-ref", expired, first)
	fixtureGit(t, tgt, "config", "--local", "panasms.retentionDays", "invalid")
	if err := update(); err == nil {
		t.Fatal("invalid retention accepted")
	}
	if fixtureGit(t, tgt, "rev-parse", expired) != first {
		t.Fatal("invalid policy removed history")
	}
	fixtureGit(t, tgt, "config", "--local", "panasms.retentionDays", "90")
	os.WriteFile(filepath.Join(src, "data"), []byte("second"), 0664)
	fixtureGit(t, src, "commit", "-am", "second")
	if err := update(); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(filepath.Join(tgt, "data"))
	if string(data) != "second" {
		t.Fatal(string(data))
	}
	history := fixtureGit(t, tgt, "for-each-ref", "--format=%(objectname)", "refs/panasms/history/")
	if fixtureGit(t, tgt, "for-each-ref", "--format=%(refname)", expired) != "" {
		t.Fatal("expired ref retained")
	}
	if !strings.Contains(history, first) {
		t.Fatal("old refs not retained")
	}
	os.WriteFile(filepath.Join(tgt, "data"), []byte("local edit"), 0664)
	if err := update(); err == nil {
		t.Fatal("local edits accepted")
	}
	data, _ = os.ReadFile(filepath.Join(tgt, "data"))
	if string(data) != "local edit" {
		t.Fatal("local edit lost")
	}
	fixtureGit(t, tgt, "checkout", "--", "data")
	second := fixtureGit(t, src, "rev-parse", "HEAD")
	fixtureGit(t, src, "reset", "--hard", first)
	if err := update(); err == nil {
		t.Fatal("remote rewind must not discard local history")
	}
	if got := fixtureGit(t, tgt, "rev-parse", "HEAD"); got == first {
		t.Fatal("remote rewind discarded tip")
	}

	fixtureGit(t, tgt, "checkout", "other")
	if err := update(); err != nil {
		t.Fatal(err)
	}
	if branch := fixtureGit(t, tgt, "branch", "--show-current"); branch != "other" {
		t.Fatal("changed branch", branch)
	}
	fixtureGit(t, src, "branch", "-D", "other")
	if err := update(); err == nil {
		t.Fatal("deleted branch must request attention")
	}
	if got := fixtureGit(t, tgt, "rev-parse", "HEAD"); got != first {
		t.Fatal("deleted branch lost", got)
	}
	for branch, want := range map[string]string{"main": second, "other": first} {
		refs := fixtureGit(t, tgt, "for-each-ref", "--format=%(refname)", "refs/panasms/history/")
		restored := false
		for _, ref := range strings.Split(refs, "\n") {
			if strings.HasSuffix(ref, "/remotes/origin/"+branch) && fixtureGit(t, tgt, "rev-parse", ref) == want {
				fixtureGit(t, tgt, "branch", "restore-"+branch, ref)
				if fixtureGit(t, tgt, "show", "restore-"+branch+":data") != fixtureGit(t, src, "show", want+":data") {
					t.Fatal("restore failed", ref)
				}
				restored = true
				break
			}
		}
		if !restored {
			t.Fatal("missing history", branch)
		}
	}

}

func TestRepositoryRefusesExistingFiles(t *testing.T) {
	e := fixture(t)
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "keep"), []byte("safe"), 0664)
	if err := e.updateRepository(context.Background(), Task{ID: newID(), Local: dir}, "https://github.com/test/test.git", "main", ""); err == nil {
		t.Fatal("nonempty folder accepted")
	}
	if _, err := os.Stat(filepath.Join(dir, "keep")); err != nil {
		t.Fatal(err)
	}
}

func TestRepositoryUnchangedDoesNotReadArchive(t *testing.T) {
	e := fixture(t)
	e.Broker = func(context.Context, string) (external.Access, error) {
		return external.Access{AccessToken: "test-token", TokenType: "Bearer", Scope: "repo", ExpiresAt: time.Now().Add(time.Hour)}, nil
	}
	_, err := e.DB.Exec("UPDATE accounts SET provider='github',grant_id=?,owner=? WHERE id=?", newID(), e.Owner, accountID)
	if err != nil {
		t.Fatal(err)
	}
	e.HTTP = doFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"id":123,"full_name":"owner/repo","default_branch":"main"}`))}, nil
	})
	dir := t.TempDir()
	fake := filepath.Join(dir, "git")
	if err = os.WriteFile(fake, []byte("#!/bin/sh\nprintf 'abc refs/heads/main\\n'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	hash := sha256.Sum256([]byte("abc refs/heads/main\n"))
	task := addTask(t, e, "github")
	task.Remote = "owner/repo"
	task.Initialized = 1
	task.Snapshot = hex.EncodeToString(hash[:])
	if _, err = e.DB.Exec("INSERT INTO git_tasks(task,repository_id) VALUES(?,123)", task.ID); err != nil {
		t.Fatal(err)
	}
	e.Mount = func(string) (string, error) { t.Fatal("unchanged backup probed archive mount"); return "", nil }
	e.Local = func(string) (string, error) { t.Fatal("unchanged backup read local folder"); return "", nil }
	if err = e.runRepositoryTask(context.Background(), task); err != nil {
		t.Fatal(err)
	}
}

func TestRepositoryPauseInterruptsRemoteProbe(t *testing.T) {
	e := fixture(t)
	e.Broker = func(context.Context, string) (external.Access, error) {
		return external.Access{AccessToken: "test-token", TokenType: "Bearer", Scope: "repo", ExpiresAt: time.Now().Add(time.Hour)}, nil
	}
	_, err := e.DB.Exec("UPDATE accounts SET provider='github',grant_id=?,owner=? WHERE id=?", newID(), e.Owner, accountID)
	if err != nil {
		t.Fatal(err)
	}
	e.HTTP = doFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"id":123,"full_name":"owner/repo","default_branch":"main"}`))}, nil
	})
	dir := t.TempDir()
	if err = os.WriteFile(filepath.Join(dir, "git"), []byte("#!/bin/sh\nsleep 60\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	task := addTask(t, e, "github")
	task.Remote = "owner/repo"
	if _, err = e.DB.Exec("INSERT INTO git_tasks(task,repository_id) VALUES(?,123)", task.ID); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- e.runRepositoryTask(context.Background(), task) }()
	time.Sleep(100 * time.Millisecond)
	if _, err = e.taskAction("task.pause", task.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != errPaused {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("pause did not cancel remote probe")
	}
}

func TestRepositoryListAndRemoteSearch(t *testing.T) {
	e := fixture(t)
	e.Broker = func(context.Context, string) (external.Access, error) {
		return external.Access{AccessToken: "test", TokenType: "Bearer", Scope: "repo", ExpiresAt: time.Now().Add(time.Hour)}, nil
	}
	if _, err := e.DB.Exec("UPDATE accounts SET provider='github',grant_id=?,owner=? WHERE id=?", newID(), e.Owner, accountID); err != nil {
		t.Fatal(err)
	}
	for _, search := range []string{"", "not-in-first-fifty", "PaNasMs/module", "PaNasMs/", "name&per_page=100"} {
		t.Run(search, func(t *testing.T) {
			calls := 0
			e.HTTP = doFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.Header.Get("Authorization") != "Bearer test" || r.URL.Query().Get("per_page") != "50" {
					t.Fatalf("bad request %s", r.URL)
				}
				if search == "" {
					if r.URL.Path != "/user/repos" {
						t.Fatal(r.URL)
					}
					batch := make([]repository, 50)
					for i := range batch {
						batch[i] = repository{ID: int64(i + 1), Name: fmt.Sprintf("org/repo-%d", i)}
					}
					data, _ := json.Marshal(batch)
					return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(data))}, nil
				}
				expected := search + " in:name fork:true"
				if strings.HasPrefix(search, "PaNasMs/") {
					expected = "user:PaNasMs " + strings.TrimPrefix(search, "PaNasMs/") + " in:name fork:true"
				}
				if r.URL.Path != "/search/repositories" || r.URL.Query().Get("q") != expected {
					t.Fatal(r.URL)
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"total_count":80,"items":[{"id":501,"full_name":"org/not-in-first-fifty","private":true}]}`))}, nil
			})
			result, err := e.repositories(context.Background(), map[string]any{"account": accountID, "query": search})
			if err != nil {
				t.Fatal(err)
			}
			data := result.(map[string]any)
			repos := data["repositories"].([]repository)
			if calls != 1 {
				t.Fatal(calls)
			}
			if search == "" && len(repos) != 50 {
				t.Fatal(len(repos))
			}
			if search != "" && (len(repos) != 1 || repos[0].ID != 501 || data["more"] != true) {
				t.Fatal(data)
			}
		})
	}
	e.HTTP = doFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 403, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
	})
	if _, err := e.repositories(context.Background(), map[string]any{"account": accountID, "query": "repo"}); err == nil {
		t.Fatal("rate limit must be reported")
	}
}

func TestRepositorySharedScheduleAndRestart(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Warsaw")
	if err != nil {
		t.Fatal(err)
	}
	for _, day := range []string{"2026-10-11", "2026-10-25", "2026-03-29"} {
		t.Run(day, func(t *testing.T) {
			e := fixture(t)
			morning, err := time.ParseInLocation("2006-01-02 15:04", day+" 10:00", loc)
			if err != nil {
				t.Fatal(err)
			}
			a := addTask(t, e, "github")
			b := addTask(t, e, "github")
			paused := addTask(t, e, "github")
			cloud := addTask(t, e, "download")
			for _, id := range []string{a.ID, b.ID, paused.ID, cloud.ID} {
				if _, err = e.DB.Exec("UPDATE tasks SET initialized=1,status='idle',dirty=0,last_sync=? WHERE id=?", morning.Add(-time.Hour).Unix(), id); err != nil {
					t.Fatal(err)
				}
			}
			e.DB.Exec("UPDATE tasks SET paused=1 WHERE id=?", paused.ID)
			check := func(id string, want int) {
				t.Helper()
				var got int
				if err := e.DB.QueryRow("SELECT dirty FROM tasks WHERE id=?", id).Scan(&got); err != nil {
					t.Fatal(err)
				}
				if got != want {
					t.Fatalf("dirty=%d want=%d", got, want)
				}
			}
			if err = e.scheduleRepositories(morning.Add(-time.Second)); err != nil {
				t.Fatal(err)
			}
			check(a.ID, 0)
			if err = e.scheduleRepositories(morning); err != nil {
				t.Fatal(err)
			}
			check(a.ID, 1)
			check(b.ID, 1)
			check(paused.ID, 0)
			check(cloud.ID, 0)
			e.DB.Exec("UPDATE tasks SET dirty=0,last_sync=? WHERE id IN (?,?)", morning.Unix(), a.ID, b.ID)
			if err = e.initialize(); err != nil {
				t.Fatal(err)
			}
			check(a.ID, 0)
			check(b.ID, 0)
			fresh := addTask(t, e, "github")
			check(fresh.ID, 1)
			afternoon := time.Date(morning.Year(), morning.Month(), morning.Day(), 18, 0, 0, 0, loc)
			if err = e.scheduleRepositories(afternoon.Add(-time.Second)); err != nil {
				t.Fatal(err)
			}
			check(a.ID, 0)
			if err = e.scheduleRepositories(afternoon.Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			check(a.ID, 1)
			check(b.ID, 1)
			check(paused.ID, 0)
			e.DB.Exec("UPDATE tasks SET dirty=0,last_sync=? WHERE id IN (?,?)", afternoon.Add(time.Hour).Unix(), a.ID, b.ID)
			if err = e.scheduleRepositories(afternoon.Add(3 * time.Hour)); err != nil {
				t.Fatal(err)
			}
			check(a.ID, 0)
			e.DB.Exec("UPDATE tasks SET dirty=0,last_sync=? WHERE id IN (?,?)", morning.Unix(), a.ID, b.ID)
			for _, at := range []time.Time{afternoon.Add(2 * time.Hour), afternoon.Add(5 * time.Hour), morning.AddDate(0, 0, 1).Add(-time.Second)} {
				if err = e.scheduleRepositories(at); err != nil {
					t.Fatal(err)
				}
				check(a.ID, 0)
				check(b.ID, 0)
			}
			if err = e.scheduleRepositories(morning.AddDate(0, 0, 1)); err != nil {
				t.Fatal(err)
			}
			check(a.ID, 1)
			check(b.ID, 1)
			check(paused.ID, 0)
		})
	}
}

func TestRepositoryFileManagerLock(t *testing.T) {
	dir := t.TempDir()
	f, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	e := fixture(t)
	if err = e.updateRepository(context.Background(), Task{Local: dir}, "https://github.com/example/test.git", "main", ""); err == nil {
		t.Fatal("sync ignored file manager lock")
	}
}

func TestRepositoryRetention(t *testing.T) {
	dir := t.TempDir()
	fixtureGit(t, dir, "init", "-b", "main")
	fixtureGit(t, dir, "commit", "--allow-empty", "-m", "test")
	const root = "refs/panasms/history/"
	const old = root + "20260101T115959-1234abcd/"
	keep := []string{root + "20260101T120000-1234abcd/tags/boundary", root + "20250230T120000-1234abcd/tags/bad", old + "notes/test", root + "manual/tags/foo", "refs/tags/live", "refs/heads/main"}
	expire := []string{old + "tags/old", old + "remotes/origin/topic/nested"}
	for _, ref := range append(keep, expire...) {
		fixtureGit(t, dir, "update-ref", ref, "HEAD")
	}
	fixtureGit(t, dir, "symbolic-ref", old+"tags/alias", "refs/heads/main")
	now := time.Date(2026, 1, 31, 12, 0, 0, 0, time.UTC)
	for _, days := range []int{0, 30, 30} {
		if err := expireHistory(context.Background(), dir, days, now); err != nil {
			t.Fatal(err)
		}
		refs := "\n" + fixtureGit(t, dir, "for-each-ref", "--format=%(refname)") + "\n"
		for _, ref := range append(keep, old+"tags/alias") {
			if !strings.Contains(refs, "\n"+ref+"\n") {
				t.Fatal("lost", ref)
			}
		}
		for _, ref := range expire {
			if strings.Contains(refs, "\n"+ref+"\n") != (days == 0) {
				t.Fatal("unexpected expiry", ref, days)
			}
		}
	}
}

func TestTrackedAutoPush(t *testing.T) {
	e := fixture(t)
	ctx := context.Background()
	task := addTask(t, e, "github")
	if _, err := e.DB.Exec("INSERT INTO git_tasks(task,repository_id,branch) VALUES(?,123,'main')", task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.DB.Exec("UPDATE tasks SET initialized=1,status='idle' WHERE id=?", task.ID); err != nil {
		t.Fatal(err)
	}
	src := task.Remote
	fixtureGit(t, src, "init", "-b", "main")
	write := func(dir, name, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(src, "document", "initial")
	write(src, "deleted", "file")
	fixtureGit(t, src, "add", ".")
	fixtureGit(t, src, "commit", "-m", "original")
	fixtureGit(t, src, "config", "receive.denyCurrentBranch", "updateInstead")
	fixtureGit(t, src, "config", "http.receivepack", "true")
	execPath := fixtureGit(t, src, "--exec-path")
	server := httptest.NewServer(&cgi.Handler{Path: filepath.Join(execPath, "git-http-backend"), Env: []string{"GIT_PROJECT_ROOT=" + src, "GIT_HTTP_EXPORT_ALL=1"}})
	defer server.Close()
	remote := server.URL + "/.git"
	syncRepo := func() error { return e.updateRepository(ctx, task, remote, "main", "") }
	if err := syncRepo(); err != nil {
		t.Fatal(err)
	}
	toggle := func(enabled bool, branch string) error {
		_, err := e.Action(ctx, map[string]any{"action": "task.push", "id": task.ID, "enabled": enabled, "branch": branch})
		return err
	}
	if err := toggle(true, "other"); err == nil {
		t.Fatal("enabled stale branch")
	}
	if err := toggle(true, "main"); err != nil {
		t.Fatal(err)
	}
	tasks, err := e.tasks()
	if err != nil || len(tasks) != 1 || tasks[0].PushBranch != "main" || tasks[0].PushAfter <= time.Now().Unix() {
		t.Fatal(tasks, err)
	}
	task = tasks[0]
	write(task.Local, "document", "from Drive")
	write(task.Local, "new-secret", "local only")
	if err := os.Remove(filepath.Join(task.Local, "deleted")); err != nil {
		t.Fatal(err)
	}
	if err := syncRepo(); err != nil {
		t.Fatalf("first push: %v (local %s, tracking %s, remote %s)", err, fixtureGit(t, task.Local, "rev-parse", "HEAD"), fixtureGit(t, task.Local, "rev-parse", "refs/remotes/origin/main"), fixtureGit(t, src, "rev-parse", "HEAD"))
	}
	if names := fixtureGit(t, src, "ls-tree", "-r", "--name-only", "HEAD"); names != "document" {
		t.Fatal(names)
	}
	if got := fixtureGit(t, src, "show", "HEAD:document"); got != "from Drive" {
		t.Fatal(got)
	}
	tip := fixtureGit(t, src, "rev-parse", "HEAD")
	if err := syncRepo(); err != nil {
		t.Fatal(err)
	}
	if fixtureGit(t, src, "rev-parse", "HEAD") != tip {
		t.Fatal("empty commit")
	}
	fixtureGit(t, task.Local, "add", "new-secret")
	if err := syncRepo(); safeError(err) != pushConflict {
		t.Fatal("staged addition accepted", err)
	}
	fixtureGit(t, task.Local, "restore", "--staged", "new-secret")
	fixtureGit(t, task.Local, "switch", "-c", "other")
	if err := syncRepo(); safeError(err) != pushConflict {
		t.Fatal("wrong branch", err)
	}
	fixtureGit(t, task.Local, "switch", "main")
	fixtureGit(t, src, "config", "http.receivepack", "false")
	write(task.Local, "document", "retry this")
	if err := syncRepo(); safeError(err) != pushRejected {
		t.Fatal("expected push failure", err)
	}
	saved := fixtureGit(t, task.Local, "rev-parse", "HEAD")
	if saved == tip {
		t.Fatal("lost commit")
	}
	fixtureGit(t, src, "config", "http.receivepack", "true")
	if err := syncRepo(); err != nil {
		t.Fatal(err)
	}
	if fixtureGit(t, src, "rev-parse", "HEAD") != saved {
		t.Fatal("retry changed commit")
	}
	write(src, "document", "upstream")
	fixtureGit(t, src, "commit", "-am", "remote update")
	write(task.Local, "document", "local collision")
	if err := syncRepo(); safeError(err) != pushConflict {
		t.Fatal("divergent edits", err)
	}
	if got, _ := os.ReadFile(filepath.Join(task.Local, "document")); string(got) != "local collision" {
		t.Fatal("lost local edit")
	}
	if got := fixtureGit(t, src, "show", "HEAD:document"); got != "upstream" {
		t.Fatal("overwrote remote")
	}
	if err := os.MkdirAll(filepath.Join(src, "nested/.panasms-drive-1000"), 0700); err != nil {
		t.Fatal(err)
	}
	write(src, "nested/.panasms-drive-1000/index", "remote index")
	fixtureGit(t, src, "add", ".")
	fixtureGit(t, src, "commit", "-m", "reserved path")
	if err := syncRepo(); safeError(err) != privateTreeMessage {
		t.Fatal("reserved path in merge", err)
	}
	if _, err := os.Stat(filepath.Join(task.Local, "nested")); !os.IsNotExist(err) {
		t.Fatal("published reserved tree")
	}
	fresh := Task{ID: newID(), Local: t.TempDir()}
	if err := e.updateRepository(ctx, fresh, remote, "main", ""); safeError(err) != privateTreeMessage {
		t.Fatal("reserved path in checkout", err)
	}
	if err := toggle(false, "main"); err != nil {
		t.Fatal(err)
	}
	tasks, err = e.tasks()
	if err != nil || tasks[0].PushBranch != "" {
		t.Fatal("disable", err)
	}
}
