package memory

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ouroboros/internal/storage"

	"modernc.org/sqlite"
)

// faults are what the connections of a faultConnector do besides SQLite:
// errors a healthy database never gives, and a look at what a store does
// between the statements of a transaction.
type faults struct {
	exec     func(query string, err error) error // told of each statement and its error, returns the error to give
	query    func(query string) error            // an error for a query instead of running it, or nil
	rows     func(query string, r driver.Rows) driver.Rows
	affected error // of every RowsAffected
	commit   error // of every commit, which rolls back instead
}

// faultConnector opens real SQLite connections to dsn that fail as its
// faults say.
type faultConnector struct {
	dsn string
	*faults
}

func (c faultConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := (&sqlite.Driver{}).Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &faultConn{conn, c.faults}, nil
}

func (c faultConnector) Driver() driver.Driver { return &sqlite.Driver{} }

type faultConn struct {
	driver.Conn
	*faults
}

func (c *faultConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return faultTx{tx, c.faults}, nil
}

func (c *faultConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	r, err := c.Conn.(driver.ExecerContext).ExecContext(ctx, query, args)
	if c.exec != nil {
		err = c.exec(query, err)
	}
	if err != nil {
		return nil, err
	}
	return faultResult{r, c.affected}, nil
}

func (c *faultConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if c.query != nil {
		if err := c.query(query); err != nil {
			return nil, err
		}
	}
	rows, err := c.Conn.(driver.QueryerContext).QueryContext(ctx, query, args)
	if err == nil && c.rows != nil {
		rows = c.rows(query, rows)
	}
	return rows, err
}

type faultTx struct {
	driver.Tx
	*faults
}

func (tx faultTx) Commit() error {
	if tx.commit != nil {
		tx.Tx.Rollback()
		return tx.commit
	}
	return tx.Tx.Commit()
}

type faultResult struct {
	driver.Result
	affected error
}

func (r faultResult) RowsAffected() (int64, error) {
	if r.affected != nil {
		return 0, r.affected
	}
	return r.Result.RowsAffected()
}

// faultDB opens the database of the stores in dir through f, with one
// connection like storage.Open, but without waiting for the lock of a
// writer: a statement that would wait fails at once with SQLITE_BUSY.
func faultDB(t *testing.T, dir string, f *faults) *sql.DB {
	t.Helper()
	u := url.URL{Scheme: "file", Path: filepath.Join(dir, storage.FileName), RawQuery: "_pragma=busy_timeout(0)"}
	db := sql.OpenDB(faultConnector{u.String(), f})
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	return db
}

// busy tells whether err is SQLite's for a database another connection
// writes to.
func busy(err error) bool {
	var e *sqlite.Error
	return errors.As(err, &e) && e.Code()&0xff == 5
}

// A store cannot be opened where no database can be, nor over a database
// whose tables cannot be those of memories.
func TestOpenFails(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if s, err := Open(file); err == nil {
		s.Close()
		t.Fatal("opened a store in a file")
	}
	dir := t.TempDir()
	db, err := storage.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec("CREATE VIEW topic_memories AS SELECT 1 AS id")
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	if s, err := Open(dir); err == nil || !strings.Contains(err.Error(), "memory schema") {
		if s != nil {
			s.Close()
		}
		t.Fatalf("opened over a view: %v", err)
	}
}

// New installs its tables in one transaction or not at all, and a store of
// a pool the caller owns leaves the pool open when it closes.
func TestNewOnTheCallersPool(t *testing.T) {
	closed, err := storage.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	closed.Close()
	if _, err := New(closed); err == nil {
		t.Fatal("installed the tables over a closed pool")
	}

	broken := errors.New("disk gone")
	f := &faults{commit: broken}
	db := faultDB(t, t.TempDir(), f)
	if _, err := New(db); !errors.Is(err, broken) {
		t.Fatalf("a commit that failed: %v", err)
	}
	var tables int
	if err := db.QueryRow("SELECT count(*) FROM sqlite_master WHERE name LIKE 'memor%'").Scan(&tables); err != nil || tables != 0 {
		t.Fatalf("%d tables left of a commit that failed, %v", tables, err)
	}
	f.commit = nil
	s, err := New(db)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.Ping(); err != nil {
		t.Fatalf("closing the store closed the caller's pool: %v", err)
	}
}

// An update needs the version a memory has and valid text.
func TestUpdateRefusesWhatCannotBe(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	e, _, err := s.Add(ctx, General, "drink", "oolong", "owner", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range []struct{ key, content, source string }{{"", "tea", "owner"}, {"drink", "", "owner"}, {"drink", "tea", ""}} {
		if _, err := s.Update(ctx, e.ID, 1, a.key, a.content, a.source); err == nil {
			t.Errorf("updated with %+v", a)
		}
	}
	if _, err := s.Update(ctx, e.ID, 2, "drink", "tea", "owner"); !errors.Is(err, ErrConflict) {
		t.Errorf("update of a stale version: %v", err)
	}
	if _, err := s.Update(ctx, "missing", 1, "drink", "tea", "owner"); !errors.Is(err, ErrNotFound) {
		t.Errorf("update of a missing memory: %v", err)
	}
	if _, err := s.Forget(ctx, General, "missing"); !errors.Is(err, ErrNotFound) {
		t.Errorf("forget of a missing memory: %v", err)
	}
	if got, err := s.Read(ctx, e.ID); err != nil || got != e {
		t.Fatalf("refused changes changed the memory: %+v, %v", got, err)
	}
}

// A deletion the database refuses leaves the memory, its index and the
// history as they were.
func TestForgetThatFailsKeepsTheMemory(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	e, _, err := s.Add(ctx, General, "drink", "oolong", "owner", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`CREATE TRIGGER keep BEFORE DELETE ON topic_memories BEGIN SELECT RAISE(ABORT,'kept'); END;`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Forget(ctx, General, "drink"); err == nil || !strings.Contains(err.Error(), "kept") {
		t.Fatalf("forget: %v", err)
	}
	if hits, err := s.Load(ctx, General, "oolong", 10); err != nil || len(hits) != 1 || hits[0].ID != e.ID {
		t.Fatalf("after a failed forget: %+v, %v", hits, err)
	}
	if prev, err := s.Previous(ctx, 10); err != nil || len(prev) != 0 {
		t.Fatalf("history after a failed forget: %+v, %v", prev, err)
	}
}

// A search is at most 1024 bytes. Without a count, a load gives MaxHits
// memories, and never more.
func TestLoadLimits(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	for i := range MaxHits + 1 {
		if _, _, err := s.Add(ctx, General, strings.Repeat("k", i+1), "token", "owner", time.Time{}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Load(ctx, General, strings.Repeat("a", 1025), 10); err == nil {
		t.Error("searched for 1025 bytes")
	}
	if hits, err := s.Load(ctx, General, strings.Repeat("a", 1024), 10); err != nil || len(hits) != 0 {
		t.Errorf("a search of 1024 bytes: %+v, %v", hits, err)
	}
	for count, want := range map[int]int{-1: MaxHits, 0: MaxHits, 1: 1, MaxHits + 1: MaxHits} {
		if hits, err := s.Load(ctx, General, "token", count); err != nil || len(hits) != want {
			t.Errorf("count %d: %d hits, %v; want %d", count, len(hits), err, want)
		}
	}
}

// A load that is stopped, or that comes upon a row that is no memory, fails
// instead of giving part of an answer.
func TestLoadFails(t *testing.T) {
	s := testStore(t)
	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Load(stopped, General, "", 10); !errors.Is(err, context.Canceled) {
		t.Fatalf("stopped: %v", err)
	}
	// SQLite keeps what it is given, also a version that is no number.
	if _, err := s.db.Exec("INSERT INTO topic_memories (id,topic,topic_key,key,content,version,created,updated,source) VALUES('bad','general','general','key','content','x','t','t','owner')"); err != nil {
		t.Fatal(err)
	}
	if hits, err := s.Load(context.Background(), General, "", 10); err == nil {
		t.Fatalf("loaded a row that is no memory: %+v", hits)
	}
	if _, err := s.Read(context.Background(), "bad"); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("read a row that is no memory: %v", err)
	}
}

// heldStores returns a store in a directory of its own, and one over the
// same database that calls busySeen each time a writer kept it from writing.
// The first has begun to write in the transaction it returns, which the
// caller ends.
func heldStores(t *testing.T, busySeen func()) (*Store, *Store, *sql.Tx) {
	t.Helper()
	dir := t.TempDir()
	holder, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { holder.Close() })
	waiter, err := New(faultDB(t, dir, &faults{exec: func(_ string, err error) error {
		if busy(err) {
			busySeen()
		}
		return err
	}}))
	if err != nil {
		t.Fatal(err)
	}
	held, err := holder.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { held.Rollback() })
	if _, err := held.Exec("INSERT INTO topic_memories (id,topic,topic_key,key,content,version,created,updated,source) VALUES('held','general','general','held','held',1,'t','t','owner')"); err != nil {
		t.Fatal(err)
	}
	return holder, waiter, held
}

// A writer that finds the database busy tries the whole transaction again,
// every 10 ms, until the other writer is done.
func TestWriteWaitsForAnotherWriter(t *testing.T) {
	const tries = 11
	var seen []time.Time // when the writer found the database busy
	blocked := make(chan struct{})
	holder, waiter, held := heldStores(t, func() {
		if seen = append(seen, time.Now()); len(seen) == tries {
			close(blocked)
		}
	})
	done := make(chan error, 1)
	go func() {
		_, _, err := waiter.Add(context.Background(), General, "drink", "oolong", "owner", time.Time{})
		done <- err
	}()
	select {
	case <-blocked:
	case err := <-done:
		t.Fatalf("written past another writer: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the writer was never kept waiting")
	}
	if err := held.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("the waiting writer gave up: %v", err)
	}
	if took := seen[tries-1].Sub(seen[0]); took < (tries-1)*10*time.Millisecond {
		t.Errorf("tried %d times in %s: it does not wait between the tries", tries, took)
	}
	hits, err := holder.Load(context.Background(), General, "", 10)
	if err != nil || len(hits) != 2 {
		t.Fatalf("both writes: %+v, %v", hits, err)
	}
}

// A writer that is stopped while it waits for another stops waiting.
func TestWriteStopsWaitingWhenStopped(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	holder, waiter, held := heldStores(t, cancel)
	if _, _, err := waiter.Add(ctx, General, "drink", "oolong", "owner", time.Time{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("stopped while waiting: %v", err)
	}
	if err := held.Rollback(); err != nil {
		t.Fatal(err)
	}
	if hits, err := holder.Load(context.Background(), General, "", 10); err != nil || len(hits) != 0 {
		t.Fatalf("a stopped write was written: %+v, %v", hits, err)
	}
}

// A listing whose count, count of the hidden or rows cannot be read fails
// with why instead of giving part of an answer.
func TestListFails(t *testing.T) {
	f := &faults{}
	s, err := New(faultDB(t, t.TempDir(), f))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, _, err := s.Add(ctx, General, "drink", "oolong", "owner", time.Time{}); err != nil {
		t.Fatal(err)
	}
	unread := errors.New("not read")
	for step, fails := range map[string]func(query string) bool{
		"count": func(q string) bool { return strings.HasPrefix(q, "SELECT count(*)") },
		"rows":  func(q string) bool { return !strings.HasPrefix(q, "SELECT count(*)") },
	} {
		f.query = func(query string) error {
			if fails(query) {
				return unread
			}
			return nil
		}
		if l, err := s.List(ctx, false, 0); !errors.Is(err, unread) || len(l.Memories) != 0 || l.Total != 0 {
			t.Errorf("%s: %+v, %v", step, l, err)
		}
	}
}

type errRows struct {
	driver.Rows
	err     error
	badScan bool
	sent    bool
}

func (r *errRows) Next(dest []driver.Value) error {
	if r.badScan && !r.sent {
		r.sent = true
		dest[0], dest[1] = "general", "not-a-number"
		return nil
	}
	if r.err != nil {
		return r.err
	}
	return r.Rows.Next(dest)
}

func TestMigrationAndOperationFailures(t *testing.T) {
	boom := errors.New("fault injected")

	// Migration failures at sqlite_master, pragma_table_info, SELECT, Scan, rows.Err, INSERT, plus topicOf("/").
	if got := topicOf("/"); got != General {
		t.Fatalf("topicOf(/) = %q", got)
	}
	{
		f := &faults{query: func(q string) error {
			if strings.Contains(q, "sqlite_master") {
				return boom
			}
			return nil
		}}
		if _, err := New(faultDB(t, t.TempDir(), f)); !errors.Is(err, boom) {
			t.Fatalf("migrate sqlite_master fault = %v", err)
		}
	}

	setupLegacy := func(t *testing.T, badVersion bool) string {
		t.Helper()
		dir := t.TempDir()
		db, err := storage.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		ver := "1"
		if badVersion {
			ver = "'not-an-int'"
		}
		if _, err := db.Exec(`CREATE TABLE memories (id TEXT PRIMARY KEY, project TEXT NOT NULL, key TEXT NOT NULL,
			content TEXT NOT NULL, version INTEGER NOT NULL, created TEXT NOT NULL, updated TEXT NOT NULL, source TEXT NOT NULL);
			INSERT INTO memories VALUES ('a','/','k','v',` + ver + `,'t','t','s');`); err != nil {
			t.Fatal(err)
		}
		db.Close()
		return dir
	}

	for name, cfg := range map[string]func() *faults{
		"pragma": func() *faults {
			return &faults{query: func(q string) error {
				if strings.Contains(q, "pragma_table_info") {
					return boom
				}
				return nil
			}}
		},
		"select": func() *faults {
			return &faults{query: func(q string) error {
				if strings.Contains(q, "FROM memories") {
					return boom
				}
				return nil
			}}
		},
		"rows-err": func() *faults {
			return &faults{rows: func(q string, r driver.Rows) driver.Rows {
				if strings.Contains(q, "FROM memories") {
					return &errRows{Rows: r, err: boom}
				}
				return r
			}}
		},
		"insert": func() *faults {
			return &faults{exec: func(q string, err error) error {
				if strings.HasPrefix(q, "INSERT INTO topic_memories") {
					return boom
				}
				return err
			}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := setupLegacy(t, false)
			if _, err := New(faultDB(t, dir, cfg())); !errors.Is(err, boom) {
				t.Fatalf("%s = %v", name, err)
			}
		})
	}
	if _, err := New(faultDB(t, setupLegacy(t, true), &faults{})); err == nil {
		t.Fatal("expected migrate scan error for non-integer version")
	}

	// Operational branches and injected faults on a live store.
	f := &faults{}
	s, err := New(faultDB(t, t.TempDir(), f))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// Validation & topic cleaning errors in Add, Forget, Load, Undo.
	if _, _, err := s.Add(ctx, General, "", "v", "owner", time.Time{}); err == nil {
		t.Fatal("Add accepted empty key")
	}
	if _, err := s.Forget(ctx, "\xff", "k"); err == nil {
		t.Fatal("Forget accepted invalid UTF-8 topic")
	}
	if _, err := s.Load(ctx, "\xff", "", 0); err == nil {
		t.Fatal("Load accepted invalid UTF-8 topic")
	}
	if err := s.Undo(ctx, Entry{ID: "missing", Version: 1}, Entry{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Undo missing = %v", err)
	}

	// Seed entries for history, core, update, load, list, previous.
	first, _, err := s.Add(ctx, General, "tea", "oolong", "owner", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	second, was, err := s.Add(ctx, General, "tea", "sencha", "owner", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Add(ctx, General, "other", "matcha", "owner", time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	coreEntry, _, err := s.Add(ctx, Core, "name", "Lu", "owner", time.Time{})
	if err != nil {
		t.Fatal(err)
	}

	// Update on Core topic runs full(), and duplicate key fails UPDATE statement.
	if updatedCore, err := s.Update(ctx, coreEntry.ID, coreEntry.Version, "name", "Luna", "owner"); err != nil || updatedCore.Content != "Luna" {
		t.Fatalf("Update Core = %+v, %v", updatedCore, err)
	}
	if _, err := s.Update(ctx, second.ID, second.Version, "other", "clash", "owner"); err == nil {
		t.Fatal("Update allowed duplicate key in same topic")
	}

	// Previous with limit <= 0 and List with all == true.
	if prev, err := s.Previous(ctx, 0); err != nil || len(prev) == 0 {
		t.Fatalf("Previous(0) = %+v, %v", prev, err)
	}
	if all, err := s.List(ctx, true, 0); err != nil || all.Hidden != 0 || len(all.Memories) != all.Total {
		t.Fatalf("List(all=true) = %+v, %v", all, err)
	}

	// full() query fault during Add to Core.
	f.query = func(q string) error {
		if strings.Contains(q, "sum(length(content))") {
			return boom
		}
		return nil
	}
	if _, _, err := s.Add(ctx, Core, "extra", "val", "owner", time.Time{}); !errors.Is(err, boom) {
		t.Fatalf("full() query fault = %v", err)
	}
	f.query = nil

	// keep() fault in Forget, Undo (with prior version), and Update.
	f.exec = func(q string, err error) error {
		if strings.HasPrefix(q, "INSERT INTO memory_history") {
			return boom
		}
		return err
	}
	if _, err := s.Forget(ctx, General, "tea"); !errors.Is(err, boom) {
		t.Fatalf("Forget keep fault = %v", err)
	}
	if err := s.Undo(ctx, second, was); !errors.Is(err, boom) {
		t.Fatalf("Undo keep fault = %v", err)
	}
	if _, err := s.Update(ctx, first.ID, second.Version, "tea", "hojicha", "owner"); !errors.Is(err, boom) {
		t.Fatalf("Update keep fault = %v", err)
	}

	// used() fault during FTS Load does not fail Load.
	f.exec = func(q string, err error) error {
		if strings.Contains(q, "SET used=used+1") {
			return boom
		}
		return err
	}
	if hits, err := s.Load(ctx, General, "sencha", 5); err != nil || len(hits) != 1 {
		t.Fatalf("Load with used() fault = %+v, %v", hits, err)
	}
	f.exec = nil

	// Topics scan fault.
	f.rows = func(q string, r driver.Rows) driver.Rows {
		if strings.Contains(q, "GROUP BY topic_key") {
			return &errRows{Rows: r, badScan: true}
		}
		return r
	}
	if _, err := s.Topics(ctx); err == nil {
		t.Fatal("Topics ignored scan error")
	}
	f.rows = nil

	// Canceled context faults for Fingerprint, CoreMemories, Topics, Previous.
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.Fingerprint(stopped); !errors.Is(err, context.Canceled) {
		t.Fatalf("Fingerprint(stopped) = %v", err)
	}
	if _, err := s.CoreMemories(stopped); !errors.Is(err, context.Canceled) {
		t.Fatalf("CoreMemories(stopped) = %v", err)
	}
	if _, err := s.Topics(stopped); !errors.Is(err, context.Canceled) {
		t.Fatalf("Topics(stopped) = %v", err)
	}
	if _, err := s.Previous(stopped, 5); !errors.Is(err, context.Canceled) {
		t.Fatalf("Previous(stopped) = %v", err)
	}
}
