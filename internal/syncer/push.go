package syncer

import (
	"context"
	"strings"
	"time"
)

const (
	pushConflict = "Check the repository branch, staged changes and remote history before resuming auto-push."
	pushRejected = "GitHub did not confirm the push. Check branch rules and write access, then resume. The NAS kept the commit."
	pushSent     = "Cloud Sync pushed tracked changes to GitHub."
	pushStale    = "The repository task changed. Refresh its details and try again."
)

func (e *Engine) setPush(p map[string]any) (any, error) {
	id, branch := str(p, "id"), str(p, "branch")
	enabled, ok := p["enabled"].(bool)
	if !ok || !validID(id) || branch == "" {
		return nil, problem(pushStale)
	}
	tx, err := e.DB.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if enabled {
		result, err := tx.Exec(`INSERT OR IGNORE INTO git_push(task,branch,ready)
 SELECT t.id,g.branch,? FROM tasks t JOIN git_tasks g ON g.task=t.id
 WHERE t.id=? AND t.direction='github' AND t.initialized=1 AND t.status!='running' AND g.branch=?`, time.Now().Unix()+30, id, branch)
		if err != nil {
			return nil, err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return nil, problem(pushStale)
		}
		if _, err = tx.Exec("UPDATE tasks SET dirty=1 WHERE id=?", id); err != nil {
			return nil, err
		}
	} else {
		result, err := tx.Exec("DELETE FROM git_push WHERE task=? AND branch=? AND EXISTS (SELECT 1 FROM tasks WHERE id=? AND status!='running')", id, branch, id)
		if err != nil {
			return nil, err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return nil, problem(pushStale)
		}
	}
	return map[string]any{}, tx.Commit()
}

// A retry may publish only the exact commit we recorded for this branch.
// Never include a manually staged path or push a user's existing commits.
func (e *Engine) pushTracked(ctx context.Context, t Task, remote, token, ref string) error {
	run := func(args ...string) (string, error) {
		out, err := gitCommand(ctx, t.Local, "", args...)
		return strings.TrimSpace(string(out)), err
	}
	var pending string
	if err := e.DB.QueryRow("SELECT pending FROM git_push WHERE task=? AND branch=?", t.ID, t.PushBranch).Scan(&pending); err != nil {
		return err
	}
	head, err := run("rev-parse", "--verify", "HEAD")
	if err != nil {
		return err
	}
	base, err := run("rev-parse", "--verify", ref)
	if err != nil {
		return err
	}
	if current, err := run("symbolic-ref", "--quiet", "HEAD"); err != nil || current != "refs/heads/"+t.PushBranch {
		return problem(pushConflict)
	}
	if staged, err := run("diff", "--cached", "--ita-visible-in-index", "--name-only", "--no-ext-diff", "--no-renames", "-z", "HEAD"); err != nil || staged != "" {
		return problem(pushConflict)
	}
	if pending != "" && base == pending {
		if _, err = e.DB.Exec("UPDATE git_push SET pending='' WHERE task=?", t.ID); err != nil {
			return err
		}
		pending = ""
	}
	if pending == "" {
		changed, err := run("diff", "--name-only", "--no-ext-diff", "--no-renames", "-z")
		if err != nil {
			return err
		}
		if changed == "" {
			return nil
		}
		if head != base {
			return problem(pushConflict)
		}
		if _, err = run("-c", "user.name=PaNasMs Cloud Sync", "-c", "user.email=cloud-sync@localhost", "-c", "commit.gpgSign=false", "commit", "-a", "-m", "Sync tracked changes from NAS"); err != nil {
			return problem(pushConflict)
		}
		head, err = run("rev-parse", "--verify", "HEAD")
		if err != nil {
			return err
		}
		pending = head
		if _, err = e.DB.Exec("UPDATE git_push SET pending=? WHERE task=? AND branch=?", pending, t.ID, t.PushBranch); err != nil {
			return err
		}
	}
	if head != pending {
		return problem(pushConflict)
	}
	if parent, err := run("show", "-s", "--format=%P", pending); err != nil || parent != base {
		return problem(pushConflict)
	}
	if added, err := run("diff-tree", "--no-renames", "--diff-filter=A", "--name-only", "-r", "-z", base, pending); err != nil || added != "" {
		return problem(pushConflict)
	}
	var allowed bool
	if err = e.DB.QueryRow(`SELECT EXISTS(SELECT 1 FROM git_push g JOIN tasks t ON t.id=g.task
 WHERE g.task=? AND g.pending=? AND g.branch=? AND t.paused=0)`, t.ID, pending, t.PushBranch).Scan(&allowed); err != nil {
		return err
	}
	if !allowed {
		return errPaused
	}
	a, err := e.account(t.Account)
	if err != nil {
		return err
	}
	if _, err = e.ensure(ctx, a, true); err != nil {
		return err
	}
	if a.Provider == "github" {
		token, err = e.token(ctx, a)
		if err != nil {
			return err
		}
	}
	if _, err = gitCommand(ctx, t.Local, token, "push", "--no-follow-tags", "--recurse-submodules=no", remote, pending+":refs/heads/"+t.PushBranch); err != nil {
		return problem(pushRejected)
	}
	if _, err = e.DB.Exec("UPDATE git_push SET pending='' WHERE task=?", t.ID); err != nil {
		return err
	}
	// Git may already have advanced the tracking ref on a successful push.
	// Keep the compare-and-swap for versions that leave it at the fetched tip.
	current, err := run("rev-parse", "--verify", ref)
	if err != nil {
		return err
	}
	if current != pending {
		if _, err = run("update-ref", ref, pending, base); err != nil {
			return problem(pushConflict)
		}
	}
	return e.event(t.ID, "success", pushSent)
}
