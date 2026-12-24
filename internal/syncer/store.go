package syncer

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

type Account struct {
	vault    string // Scoped to one scan and its subsequent transfers.
	Policy   string `json:"conflictPolicy"`
	ID       string `json:"id"`
	Provider string `json:"provider"`
	Label    string `json:"label"`
	Identity string `json:"identity"`
	Cursor   string `json:"-"`
	Error    string `json:"error"`
	Grant    string `json:"-"`
	Owner    string `json:"-"`
}
type Task struct {
	PushBranch  string    `json:"pushBranch,omitempty"`
	PushAfter   int64     `json:"-"`
	Excluded    []string  `json:"excluded,omitempty"`
	Progress    *Progress `json:"progress,omitempty"`
	Branch      string    `json:"branch,omitempty"`
	ID          string    `json:"id"`
	Account     string    `json:"account"`
	Name        string    `json:"name"`
	Local       string    `json:"local"`
	Remote      string    `json:"remote"`
	Direction   string    `json:"direction"`
	Mount       string    `json:"mount"`
	Recovery    string    `json:"recovery"`
	Paused      int       `json:"paused"`
	Status      string    `json:"status"`
	Dirty       int       `json:"dirty"`
	Initialized int       `json:"initialized"`
	Snapshot    string    `json:"snapshot"`
	Error       string    `json:"error"`
	LastSync    int64     `json:"last_sync"`
	RetryAt     int64     `json:"retry_at"`
	RetryCount  int       `json:"retry_count"`
}
type History struct {
	ID      int64  `json:"id"`
	Task    string `json:"task"`
	At      int64  `json:"at"`
	Kind    string `json:"kind"`
	Message string `json:"message"`
}
type State struct {
	Accounts []Account `json:"accounts"`
	Tasks    []Task    `json:"tasks"`
	History  []History `json:"history"`
}
type Failure struct {
	Message   string
	Reconnect bool
}

func (e *Failure) Error() string { return e.Message }
func problem(s string) error     { return &Failure{Message: s} }

const unknownFailure = "Cloud Sync operation failed. Check the connection and try again."

func safeError(err error) string {
	var e *Failure
	if errors.As(err, &e) {
		return e.Message
	}
	return unknownFailure
}
func newID() string {
	var b [16]byte
	if _, e := rand.Read(b[:]); e != nil {
		panic(e)
	}
	return hex.EncodeToString(b[:])
}
func validID(s string) bool {
	if len(s) != 32 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil && strings.ToLower(s) == s
}
func validGrant(s string) bool {
	if len(s) < 16 || len(s) > 128 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

type Engine struct {
	progressMu           sync.Mutex
	progress             *taskProgress
	DB                   *sql.DB
	Root, Runtime, Owner string
	Broker               Broker
	cloudMu              sync.Mutex
	accountsMu           sync.Mutex
	accountLocks         map[string]*sync.Mutex
	tokensMu             sync.Mutex
	actionMu             sync.Mutex
	tokens               map[string]lease
	HTTP                 HTTPClient
	Runner               Runner
	recoveryCheck        time.Time
	Mount                func(string) (string, error)
	Local                func(string) (string, error)
}

func Open(root, runtime, owner string, broker Broker) (*Engine, error) {
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(runtime, 0700); err != nil {
		return nil, err
	}
	statePath := filepath.Join(root, "state.db")
	state, err := os.OpenFile(statePath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = state.Close(); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite3", "file:"+statePath+"?_busy_timeout=15000&_journal_mode=WAL&_synchronous=FULL&_foreign_keys=on")
	if err != nil {
		return nil, err
	}
	// Transactions must use only tx methods until commit/rollback; DB calls here
	// would wait forever for this sole connection. Keep external I/O outside transactions.
	db.SetMaxOpenConns(1)
	schema := `CREATE TABLE IF NOT EXISTS accounts(id TEXT PRIMARY KEY,provider TEXT NOT NULL,label TEXT NOT NULL,identity TEXT NOT NULL,cursor TEXT NOT NULL DEFAULT '',error TEXT NOT NULL DEFAULT '',grant_id TEXT NOT NULL DEFAULT '',owner TEXT NOT NULL DEFAULT '');
 CREATE TABLE IF NOT EXISTS tasks(id TEXT PRIMARY KEY,account TEXT NOT NULL REFERENCES accounts(id),name TEXT NOT NULL,local TEXT NOT NULL,remote TEXT NOT NULL,direction TEXT NOT NULL,mount TEXT NOT NULL,paused INTEGER NOT NULL DEFAULT 0,status TEXT NOT NULL DEFAULT 'queued',dirty INTEGER NOT NULL DEFAULT 1,initialized INTEGER NOT NULL DEFAULT 0,snapshot TEXT NOT NULL DEFAULT '',error TEXT NOT NULL DEFAULT '',last_sync INTEGER NOT NULL DEFAULT 0);
 CREATE TABLE IF NOT EXISTS conflict_policies(account TEXT PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE,policy TEXT NOT NULL);
 CREATE TABLE IF NOT EXISTS exclusions(task TEXT PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE,paths TEXT NOT NULL);
 CREATE TABLE IF NOT EXISTS git_tasks(task TEXT PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE,repository_id INTEGER NOT NULL,interval_minutes INTEGER NOT NULL DEFAULT 15,next_check INTEGER NOT NULL DEFAULT 0,branch TEXT NOT NULL DEFAULT '');
 CREATE TABLE IF NOT EXISTS git_push(task TEXT PRIMARY KEY REFERENCES git_tasks(task) ON DELETE CASCADE,branch TEXT NOT NULL,pending TEXT NOT NULL DEFAULT '',ready INTEGER NOT NULL DEFAULT 0);
 CREATE TABLE IF NOT EXISTS history(id INTEGER PRIMARY KEY,task TEXT,at INTEGER NOT NULL,kind TEXT NOT NULL,message TEXT NOT NULL);`
	if _, err = db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	rows, err := db.Query("PRAGMA table_info(accounts)")
	if err != nil {
		db.Close()
		return nil, err
	}
	columns := map[string]bool{}
	for rows.Next() {
		var cid, nn, pk int
		var name, typ string
		var def any
		if err = rows.Scan(&cid, &name, &typ, &nn, &def, &pk); err != nil {
			break
		}
		columns[name] = true
	}
	rows.Close()
	for _, name := range []string{"grant_id", "owner"} {
		if !columns[name] {
			_, err = db.Exec("ALTER TABLE accounts ADD COLUMN " + name + " TEXT NOT NULL DEFAULT ''")
			if err != nil {
				db.Close()
				return nil, err
			}
		}
	}
	var recoveryColumn int
	if err = db.QueryRow("SELECT count(*) FROM pragma_table_info('tasks') WHERE name='recovery'").Scan(&recoveryColumn); err != nil {
		db.Close()
		return nil, err
	}
	if recoveryColumn == 0 {
		_, err = db.Exec(`ALTER TABLE tasks ADD COLUMN recovery TEXT NOT NULL DEFAULT '';
UPDATE tasks SET recovery='volume' WHERE paused=1 AND status='error' AND error='Local volume changed or is unavailable';`)
		if err != nil {
			db.Close()
			return nil, err
		}
	}
	var retryColumn int
	if err = db.QueryRow("SELECT count(*) FROM pragma_table_info('tasks') WHERE name='retry_at'").Scan(&retryColumn); err != nil {
		db.Close()
		return nil, err
	}
	if retryColumn == 0 {
		var tx *sql.Tx
		tx, err = db.Begin()
		if err == nil {
			_, err = tx.Exec(`ALTER TABLE tasks ADD COLUMN retry_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE tasks ADD COLUMN retry_count INTEGER NOT NULL DEFAULT 0;`)
			if err == nil {
				err = tx.Commit()
			} else {
				_ = tx.Rollback()
			}
		}
		if err != nil {
			db.Close()
			return nil, err
		}
	}
	e := &Engine{DB: db, Root: root, Runtime: runtime, Owner: owner, Broker: broker, tokens: map[string]lease{}, HTTP: defaultHTTP(), Mount: mountIdentity, Local: localFolder}
	return e, nil
}
func (e *Engine) Close() error { return e.DB.Close() }
func (e *Engine) accounts() ([]Account, error) {
	rows, err := e.DB.Query("SELECT id,provider,label,identity,cursor,error,grant_id,owner,COALESCE((SELECT policy FROM conflict_policies WHERE account=accounts.id),'both') FROM accounts")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Account{}
	for rows.Next() {
		var a Account
		if err = rows.Scan(&a.ID, &a.Provider, &a.Label, &a.Identity, &a.Cursor, &a.Error, &a.Grant, &a.Owner, &a.Policy); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
func (e *Engine) account(id string) (Account, error) {
	all, err := e.accounts()
	if err != nil {
		return Account{}, err
	}
	for _, a := range all {
		if a.ID == id {
			return a, nil
		}
	}
	return Account{}, problem("Account not found")
}
func (e *Engine) tasks() ([]Task, error) {
	rows, err := e.DB.Query("SELECT id,account,name,local,remote,direction,mount,paused,status,dirty,initialized,snapshot,error,last_sync,recovery,retry_at,retry_count,COALESCE((SELECT branch FROM git_push WHERE task=tasks.id),''),COALESCE((SELECT ready FROM git_push WHERE task=tasks.id),0),COALESCE((SELECT branch FROM git_tasks WHERE task=tasks.id),''),COALESCE((SELECT paths FROM exclusions WHERE task=tasks.id),'[]') FROM tasks ORDER BY last_sync")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Task{}
	for rows.Next() {
		var t Task
		var paths string
		if err = rows.Scan(&t.ID, &t.Account, &t.Name, &t.Local, &t.Remote, &t.Direction, &t.Mount, &t.Paused, &t.Status, &t.Dirty, &t.Initialized, &t.Snapshot, &t.Error, &t.LastSync, &t.Recovery, &t.RetryAt, &t.RetryCount, &t.PushBranch, &t.PushAfter, &t.Branch, &paths); err != nil {
			return nil, err
		}
		if err = json.Unmarshal([]byte(paths), &t.Excluded); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}
func (e *Engine) State() (State, error) {
	s := State{History: []History{}}
	var err error
	s.Accounts, err = e.accounts()
	if err != nil {
		return s, err
	}
	s.Tasks, err = e.tasks()
	if err != nil {
		return s, err
	}
	e.attachProgress(s.Tasks)
	rows, err := e.DB.Query("SELECT id,COALESCE(task,''),at,kind,message FROM history ORDER BY id DESC LIMIT 100")
	if err != nil {
		return s, err
	}
	defer rows.Close()
	for rows.Next() {
		var h History
		if err = rows.Scan(&h.ID, &h.Task, &h.At, &h.Kind, &h.Message); err != nil {
			return s, err
		}
		s.History = append(s.History, h)
	}
	return s, rows.Err()
}
func (e *Engine) event(task, kind, message string) error {
	tx, err := e.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec("INSERT INTO history(task,at,kind,message) VALUES(?,?,?,?)", task, time.Now().Unix(), kind, message); err != nil {
		return err
	}
	if _, err = tx.Exec("DELETE FROM history WHERE id NOT IN (SELECT id FROM history ORDER BY id DESC LIMIT 500)"); err != nil {
		return err
	}
	return tx.Commit()
}
func atomicFile(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".config-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}
func marshal(v any) string { b, _ := json.Marshal(v); return string(b) }
