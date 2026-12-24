package syncer

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const diagnosticRetry = "Cloud Sync could not identify the failure. It will check the folders and retry automatically."
const diagnosticStop = "Cloud Sync could not recover after repeated checks. Check folder access and free space, then retry."
const interrupted = "Transfer interrupted; retrying automatically."

func (e *Engine) initialize() error {
	// Older workers set retry_count on failure and cleared it on manual pause.
	if _, err := e.DB.Exec("UPDATE tasks SET recovery='retry',retry_at=1,error=? WHERE direction!='github' AND status='error' AND paused=1 AND retry_count>0 AND retry_at=0 AND recovery='' AND error=?", diagnosticRetry, unknownFailure); err != nil {
		return err
	}
	if _, err := e.DB.Exec("UPDATE tasks SET status='error',error=?,recovery=CASE WHEN direction='both' THEN 'history' ELSE 'retry' END,retry_at=1,paused=1 WHERE status='running' AND paused=0", interrupted); err != nil {
		return err
	}
	if _, err := e.DB.Exec("UPDATE tasks SET status='idle',dirty=1 WHERE status='running' AND paused=1 AND recovery=''"); err != nil {
		return err
	}
	_, err := e.DB.Exec("UPDATE tasks SET dirty=1 WHERE paused=0 AND status!='error' AND (direction!='github' OR initialized=0 OR id IN (SELECT task FROM git_push))")
	return err
}
func (e *Engine) pauseError(id string, err error) {
	message := safeError(err)
	recovery := ""
	if message == "Local volume changed or is unavailable" || message == "Local volume changed or is unavailable; reconnect the original volume" {
		recovery = "volume"
	} else {
		recovery = recoveryKind(err)
	}
	var attempts int
	_ = e.DB.QueryRow("SELECT retry_count FROM tasks WHERE id=?", id).Scan(&attempts)
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded), errors.Is(err, errRotated):
		recovery, message = "retry", interrupted
	case message == unknownFailure || message == genericTransferError:
		if attempts < 3 {
			recovery, message = "retry", diagnosticRetry
		} else {
			message = diagnosticStop
		}
	}
	var retryAt int64
	if recovery != "" && recovery != "volume" {
		retryAt = time.Now().Add(min(time.Minute*time.Duration(1<<min(attempts, 5)), 30*time.Minute)).Unix()
	}
	r, updateErr := e.DB.Exec("UPDATE tasks SET paused=1,status='error',error=?,recovery=?,retry_at=?,retry_count=retry_count+1 WHERE id=? AND (paused=0 OR recovery!='')", message, recovery, retryAt, id)
	if updateErr == nil {
		if n, _ := r.RowsAffected(); n > 0 {
			_ = e.event(id, "error", message)
		} else {
			_, _ = e.DB.Exec("UPDATE tasks SET status='idle',dirty=1 WHERE id=? AND paused=1 AND recovery='' AND status='running'", id)
		}
	}
}
func (e *Engine) monitor(ctx context.Context) {
	w, err := newWatcher()
	if err != nil {
		_, _ = e.DB.Exec("UPDATE tasks SET paused=1,status='error',error='Cannot monitor local files' WHERE direction!='github'")
		return
	}
	defer w.Close()
	watched := map[string]bool{}
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			tasks, err := e.tasks()
			if err != nil {
				continue
			}
			active := map[string]bool{}
			for _, t := range tasks {
				if t.Paused != 0 || t.Direction == "github" && t.PushBranch == "" {
					continue
				}
				active[t.ID] = true
				if !watched[t.ID] {
					if !e.originalVolume(t) {
						e.pauseError(t.ID, problem("Local volume changed or is unavailable"))
						continue
					}
					if _, err = e.Local(t.Local); err == nil {
						w.git[t.ID] = t.PushBranch != ""
						err = w.Add(t.Local, t.ID)
					}
					if err != nil {
						w.Remove(t.ID)
						e.pauseError(t.ID, err)
						continue
					}
					watched[t.ID] = true
				}
			}
			for id := range watched {
				if !active[id] {
					w.Remove(id)
					delete(watched, id)
				}
			}
			affected, err := w.Drain()
			if err != nil {
				for id := range watched {
					e.pauseError(id, err)
					w.Remove(id)
					delete(watched, id)
				}
				continue
			}
			for id := range w.Rebuild {
				w.Remove(id)
				delete(watched, id)
				delete(w.Rebuild, id)
			}
			for id := range affected {
				if w.git[id] {
					_, _ = e.DB.Exec("UPDATE git_push SET ready=? WHERE task=?", time.Now().Unix()+30, id)
				}
				_, _ = e.DB.Exec("UPDATE tasks SET dirty=1 WHERE id=?", id)
			}
		}
	}
}
func (e *Engine) recoverVolumes() {
	if time.Now().Before(e.recoveryCheck) {
		return
	}
	e.recoveryCheck = time.Now().Add(30 * time.Second)
	tasks, err := e.tasks()
	if err != nil {
		return
	}
	for _, t := range tasks {
		var recovery string
		if e.DB.QueryRow("SELECT recovery FROM tasks WHERE id=?", t.ID).Scan(&recovery) != nil || recovery != "volume" {
			continue
		}
		if !e.originalVolume(t) {
			continue
		}
		if _, err = e.Local(t.Local); err != nil {
			continue
		}
		// The conditional update preserves a manual pause applied during the checks.
		_, _ = e.DB.Exec("UPDATE tasks SET paused=0,dirty=1,status='queued',error='',recovery='' WHERE id=? AND recovery='volume' AND paused=1 AND status='error'", t.ID)
	}
}

func (e *Engine) pollAccount(ctx context.Context, account Account, tasks []Task, next map[string]time.Time, failures map[string]int) (blocked bool) {
	lock := e.accountLock(account.ID)
	if !lock.TryLock() {
		return true
	}
	defer lock.Unlock()
	a, err := e.account(account.ID)
	if err != nil {
		return true
	}
	if a.Provider == "github" {
		return
	}
	needed := false
	for _, t := range tasks {
		needed = needed || (t.Account == a.ID && t.Paused == 0)
	}
	if time.Now().Before(next[a.ID]) {
		blocked = a.Error != ""
		return
	}
	pollCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	_, err = e.ensure(pollCtx, a, true)
	cursor := a.Cursor
	changed := false
	if err == nil && needed {
		cursor, changed, err = e.poll(pollCtx, a)
		if errors.Is(err, errCursorExpired) {
			cursor, err = e.initialCursor(pollCtx, a)
			changed = true
		}
	}
	dirty := []string{}
	if err == nil && changed {
		for _, t := range tasks {
			if t.Account != a.ID || t.Paused != 0 {
				continue
			}
			// Let the worker retry a failed listing in task scope before writing.
			snapshot, _, listErr := e.listing(pollCtx, a, t.Remote)
			if listErr != nil || snapshot != t.Snapshot {
				dirty = append(dirty, t.ID)
			}
		}
	}
	cancel()
	if err != nil {
		blocked = true
		failures[a.ID]++
		delay := 60 * time.Second * time.Duration(1<<min(failures[a.ID], 5))
		next[a.ID] = time.Now().Add(min(delay, 30*time.Minute))
		_, _ = e.DB.Exec("UPDATE accounts SET error=? WHERE id=?", safeError(err), a.ID)
		var f *Failure
		if errors.As(err, &f) && f.Reconnect {
			for _, t := range tasks {
				if t.Account == a.ID && t.Paused == 0 {
					e.pauseError(t.ID, err)
				}
			}
		}
		return
	}
	tx, err := e.DB.Begin()
	if err != nil {
		return
	}
	if _, err = tx.Exec("UPDATE accounts SET cursor=?,error='' WHERE id=?", cursor, a.ID); err == nil {
		for _, id := range dirty {
			if _, err = tx.Exec("UPDATE tasks SET dirty=1 WHERE id=?", id); err != nil {
				break
			}
		}
	}
	if err != nil {
		_ = tx.Rollback()
		blocked = true
		return
	}
	if err = tx.Commit(); err != nil {
		blocked = true
		return
	}
	failures[a.ID] = 0
	next[a.ID] = time.Now().Add(time.Minute)
	return
}

func (e *Engine) cycle(ctx context.Context, next map[string]time.Time, failures map[string]int, busy func(bool)) {
	if !e.cloudMu.TryLock() {
		return
	}
	defer e.cloudMu.Unlock()
	e.recoverVolumes()
	_, _ = e.DB.Exec("UPDATE tasks SET paused=0,dirty=1,status='queued',retry_at=0 WHERE paused=1 AND status='error' AND recovery IN ('retry','authorization','history') AND retry_at>0 AND retry_at<=?", time.Now().Unix())
	accounts, err := e.accounts()
	if err != nil {
		return
	}
	tasks, err := e.tasks()
	if err != nil {
		return
	}
	blocked := map[string]bool{}
	for _, a := range accounts {
		blocked[a.ID] = e.pollAccount(ctx, a, tasks, next, failures)
	}
	_ = e.scheduleRepositories(time.Now())
	tasks, err = e.tasks()
	if err != nil {
		return
	}
	for _, t := range tasks {
		if t.Paused != 0 || t.Dirty == 0 || t.PushAfter > time.Now().Unix() || t.Status == "error" || blocked[t.Account] {
			continue
		}
		lock := e.accountLock(t.Account)
		if !lock.TryLock() {
			continue
		}
		defer lock.Unlock()
		r, err := e.DB.Exec("UPDATE tasks SET status='running',dirty=0,error='' WHERE id=? AND paused=0 AND dirty=1 AND status!='error' AND COALESCE((SELECT branch FROM git_push WHERE task=tasks.id),'')=? AND COALESCE((SELECT ready FROM git_push WHERE task=tasks.id),0)<=?", t.ID, t.PushBranch, time.Now().Unix())
		if err != nil {
			return
		}
		n, _ := r.RowsAffected()
		if n == 0 {
			return
		}
		busy(true)
		err = e.runTask(ctx, t)
		busy(false)
		if err != nil {
			if errors.Is(err, errFolderBusy) {
				_, _ = e.DB.Exec("UPDATE tasks SET status='queued',dirty=1,error='' WHERE id=?", t.ID)
			} else if errors.Is(err, errPaused) {
				_, _ = e.DB.Exec("UPDATE tasks SET status='idle',dirty=1,error='' WHERE id=?", t.ID)
			} else {
				e.pauseError(t.ID, err)
			}
		}
		break
	}
}
func (e *Engine) Serve(ctx context.Context, busy func(bool)) error {
	lock, err := os.OpenFile(filepath.Join(e.Root, ".worker.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err = unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return err
	}
	if err = e.initialize(); err != nil {
		return err
	}
	path := filepath.Join(e.Root, "worker.sock")
	if err = os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		return err
	}
	defer listener.Close()
	defer os.Remove(path)
	if err = os.Chmod(path, 0600); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); e.monitor(ctx) }()
	go func() {
		defer wg.Done()
		next := map[string]time.Time{}
		failures := map[string]int{}
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				e.cycle(ctx, next, failures, busy)
			}
		}
	}()
	go func() { <-ctx.Done(); listener.Close() }()
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			cancel()
			break
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(150 * time.Second))
			raw, err := bufio.NewReader(io.LimitReader(conn, 128<<10+1)).ReadBytes('\n')
			if err != nil || len(raw) > 128<<10 {
				return
			}
			var req struct {
				Mode   string         `json:"mode"`
				Params map[string]any `json:"params"`
			}
			if json.Unmarshal(raw, &req) != nil {
				return
			}
			var result any
			requestCtx, requestCancel := context.WithTimeout(ctx, 140*time.Second)
			defer requestCancel()
			switch req.Mode {
			case "sync-roots":
				// Share local folder policy with the same Linux user's Drive worker.
				// Never include account data, remote paths or transfer history.
				var tasks []Task
				tasks, err = e.tasks()
				roots := make(map[string]string, len(tasks))
				for _, task := range tasks {
					roots[task.Local] = task.Direction
					if task.PushBranch != "" {
						roots[task.Local] = "both"
					}
				}
				result = roots
			case "state":
				result, err = e.State()
			case "action":
				result, err = e.Action(requestCtx, req.Params)
			default:
				err = problem("Invalid request")
			}
			if err != nil {
				result = map[string]string{"error": safeError(err)}
			}
			_ = json.NewEncoder(conn).Encode(result)
		}()
	}
	cancel()
	wg.Wait()
	return nil
}

// Catch up only during the day; new and manual tasks bypass this scheduler.
func (e *Engine) scheduleRepositories(now time.Time) error {
	if now.Hour() < 10 || now.Hour() >= 20 {
		return nil
	}
	hour := 10
	if now.Hour() >= 18 {
		hour = 18
	}
	slot := time.Date(now.Year(), now.Month(), now.Day(), hour, 0, 0, 0, now.Location())
	_, err := e.DB.Exec("UPDATE tasks SET dirty=1 WHERE direction='github' AND paused=0 AND status='idle' AND initialized=1 AND last_sync<?", slot.Unix())
	return err
}
