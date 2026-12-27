package engine

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// besideDB is a database whose next commits are compacted beside, with its open
// session.
func besideDB(t *testing.T) (string, *Session) {
	t.Helper()
	if !mergeAheadWanted {
		t.Skip("compactions do not run beside commits here")
	}
	was := mergeAheadMin
	mergeAheadMin = 1
	t.Cleanup(func() { mergeAheadMin, mergeSwapHookForTest = was, nil })
	path := filepath.Join(t.TempDir(), "a.musq")
	buildDB(t, path,
		`CREATE TABLE t(id INTEGER PRIMARY KEY, k INT, v TEXT)`,
		`CREATE INDEX tk ON t(k)`,
		`CREATE TABLE w(a INT, b INT, v TEXT, PRIMARY KEY(a, b)) WITHOUT ROWID`,
		`WITH RECURSIVE s(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM s WHERE i < 20000)
			INSERT INTO t SELECT i, i%97, printf('%060d', i) FROM s`,
		`INSERT INTO w SELECT k, id, v FROM t`)
	s, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	return path, s
}

// besideWrite is the i-th commit of a run: rows put, patched and removed.
func besideWrite(t *testing.T, s *Session, i int) {
	t.Helper()
	for _, q := range []string{
		fmt.Sprintf(`INSERT INTO t VALUES(%d, %d, hex(zeroblob(3000)))`, 100000+i, i%97),
		fmt.Sprintf(`UPDATE t SET k = k + 1 WHERE id = %d`, 1+i*7%20000),
		fmt.Sprintf(`DELETE FROM t WHERE id = %d`, 1+i*13%20000),
		fmt.Sprintf(`INSERT OR REPLACE INTO w VALUES(%d, %d, 'n%d')`, i%97, i, i),
		fmt.Sprintf(`DELETE FROM w WHERE a = %d AND b = %d`, i%97, i-50),
	} {
		if err := s.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if _, err := s.Commit(); err != nil {
		t.Fatal(err)
	}
}

func besideState(t *testing.T, q func(string) (string, error)) string {
	t.Helper()
	var out string
	for _, f := range []string{`SELECT count(*), sum(id), sum(k), sum(length(v)) FROM t`,
		`SELECT k, count(*) FROM t GROUP BY k ORDER BY k`, `SELECT count(*), sum(a*b), min(v), max(v) FROM w`,
		`SELECT b, v FROM w WHERE a = 5 ORDER BY b DESC LIMIT 9`} {
		got, err := q(f)
		if err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		out += got + "\n"
	}
	return out
}

func sessionState(t *testing.T, s *Session) string {
	return besideState(t, func(q string) (string, error) {
		_, rows, err := s.Query(q, nil)
		return fmt.Sprint(typedRows(rows)), err
	})
}

func fileState(t *testing.T, path string) string {
	t.Helper()
	p, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	return besideState(t, func(q string) (string, error) {
		_, rows, err := p.Query(q)
		return fmt.Sprint(typedRows(rows)), err
	})
}

// runningMerge is the compaction this process is at beside path's commits.
func runningMerge(path string) *mergeAhead {
	mergesAhead.Lock()
	defer mergesAhead.Unlock()
	if f := mergesAhead.files[mergeKey(path)]; f != nil {
		return f.running
	}
	return nil
}

func waitMerge(path string) {
	if b := runningMerge(path); b != nil {
		<-b.done
	}
}

// countSwaps counts the swaps that reach their last rename.
func countSwaps() *atomic.Int64 {
	var swaps atomic.Int64
	mergeSwapHookForTest = func(step int) error {
		if step == 3 {
			swaps.Add(1)
		}
		return nil
	}
	return &swaps
}

// buildBeside commits until a compaction beside has built its file, which then
// waits for goOn before its swap, whose steps run hook. It returns the next
// commit's number.
func buildBeside(t *testing.T, path string, s *Session, hook func(step int) error) int {
	t.Helper()
	built := make(chan struct{})
	besideGo = make(chan struct{})
	held := besideGo
	mergeSwapHookForTest = func(step int) error {
		if step == 1 {
			close(built)
			<-held
		}
		return hook(step)
	}
	for i := 0; ; i++ {
		if i == 20000 {
			t.Fatal("no compaction")
		}
		besideWrite(t, s, i)
		if runningMerge(path) != nil {
			<-built
			return i + 1
		}
	}
}

var besideGo chan struct{}

// goOn lets the swap buildBeside held run, and waits for it.
func goOn(t *testing.T, path string) {
	t.Helper()
	close(besideGo)
	waitMerge(path)
}

// TestCompactionBesideCommitsKeepsThem: batches committed while the file is
// built are in the pair the swap leaves, for the session that commits, one
// already open, and a new reader.
func TestCompactionBesideCommitsKeepsThem(t *testing.T) {
	path, s := besideDB(t)
	defer s.Discard()
	other, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Discard()
	swaps := countSwaps()
	seen := int64(0)
	for i := 0; seen < 4; i++ {
		if i == 20000 {
			t.Fatalf("%d swaps", seen)
		}
		if _, err := s.RefreshIfStale(); err != nil {
			t.Fatal(err)
		}
		besideWrite(t, s, i)
		if i%40 == 0 {
			waitMerge(path)
		}
		if now := swaps.Load(); now > seen {
			seen = now
			want := sessionState(t, s)
			if got := fileState(t, path); got != want {
				t.Fatalf("swap %d: a new reader has\n%.600s\nwant\n%.600s", seen, got, want)
			}
			if _, err := other.RefreshIfStale(); err != nil {
				t.Fatal(err)
			}
			if got := sessionState(t, other); got != want {
				t.Fatalf("swap %d: an open session has\n%.600s\nwant\n%.600s", seen, got, want)
			}
		}
	}
}

// TestCompactionBesideCommitsSurvivesACrash: a swap cut before any of its renames
// leaves every commit readable, and no file behind once another has run.
func TestCompactionBesideCommitsSurvivesACrash(t *testing.T) {
	for cut := 1; cut <= 3; cut++ {
		t.Run(fmt.Sprint("before step ", cut), func(t *testing.T) {
			path, s := besideDB(t)
			// What a crash leaves is the files as they are at the cut: they are
			// copied then, since the session goes on.
			dir := filepath.Join(t.TempDir(), "at")
			copied := filepath.Join(dir, filepath.Base(path))
			next := buildBeside(t, path, s, func(step int) error {
				if step != cut {
					return nil
				}
				if err := os.CopyFS(dir, os.DirFS(filepath.Dir(path))); err != nil {
					return err
				}
				return errors.New("crash")
			})
			for i := range 7 { // committed since the build began
				besideWrite(t, s, next+i)
			}
			want := sessionState(t, s)
			goOn(t, path)
			// The process that lived on reads and writes on, whatever the cut left.
			if got := fileState(t, path); got != want {
				t.Fatalf("beside the live session: got\n%.600s\nwant\n%.600s", got, want)
			}
			besideWrite(t, s, 30000)
			if live := sessionState(t, s); fileState(t, path) != live {
				t.Fatal("a commit after the cut is not in the file")
			}
			s.Discard()
			if got := fileState(t, copied); got != want {
				t.Fatalf("after the crash: got\n%.600s\nwant\n%.600s", got, want)
			}
			// A leftover of each kind, and files that are not ours to remove.
			for _, x := range []string{".segments-1.tmp", ".compact-22.tmp", ".compact-next", ".compact-old", "2.compact-1.tmp"} {
				if err := os.WriteFile(copied+x, []byte("x"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := CompactSegmentFile(copied); err != nil {
				t.Fatal(err)
			}
			if got := fileState(t, copied); got != want {
				t.Fatal("the compaction after the crash changed the rows")
			}
			es, _ := os.ReadDir(dir)
			var names []string
			for _, e := range es {
				names = append(names, e.Name())
			}
			if got, want := fmt.Sprint(names), "[a.musq a.musq.compact-old a.musq.lock a.musq2.compact-1.tmp]"; got != want {
				t.Fatalf("left %s, want %s", got, want)
			}
		})
	}
}

// TestCompactionBesideManySessions: sessions commit and read at once
// while files are built and swapped under them; no commit is lost, no reader
// sees a total that was never committed, and the last to close leaves no file.
func TestCompactionBesideManySessions(t *testing.T) {
	path, s := besideDB(t)
	for _, q := range []string{`CREATE TABLE a(id INTEGER PRIMARY KEY, n INT)`, `INSERT INTO a VALUES(1, 500), (2, 500)`} {
		if err := s.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Commit(); err != nil {
		t.Fatal(err)
	}
	swaps := countSwaps()
	var commits atomic.Int64
	const writers = 4
	stop := make(chan struct{})
	var ws, rs sync.WaitGroup
	for w := range writers {
		ws.Go(func() {
			n, err := OpenWrite(path)
			if err != nil {
				t.Error(err)
				return
			}
			defer func() { n.Discard() }()
			for i := 0; swaps.Load() < 4 && i < 20000; i++ {
				// BeginWriteTxn first, so what is read is the newest state.
				err := n.BeginWriteTxn(false)
				for errors.Is(err, ErrBusy) {
					err = n.BeginWriteTxn(false)
				}
				if err == nil {
					_, err = n.RefreshIfStale()
				}
				for _, q := range []string{
					fmt.Sprintf(`INSERT INTO t VALUES(%d, %d, hex(zeroblob(2000)))`, 1000000*(w+1)+i, w),
					fmt.Sprintf(`UPDATE a SET n = n + (CASE id WHEN 1 THEN %d ELSE -%d END)`, i%7, i%7),
				} {
					if err == nil {
						err = n.Exec(q)
					}
				}
				if err == nil {
					_, err = n.Commit()
				}
				if err != nil {
					t.Errorf("writer %d, commit %d: %v", w, i, err)
					return
				}
				commits.Add(1)
			}
		})
	}
	for range 3 {
		rs.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				p, err := Open(path)
				if err != nil {
					t.Errorf("reader: %v", err)
					return
				}
				_, rows, err := p.Query(`SELECT sum(n), count(*) FROM a`)
				if err != nil || rows[0][0].I != 1000 || rows[0][1].I != 2 {
					t.Errorf("reader: %v, %v", rows, err)
				}
				p.Close()
			}
		})
	}
	ws.Wait()
	close(stop)
	rs.Wait()
	if t.Failed() {
		return
	}
	if swaps.Load() < 4 {
		t.Fatalf("%d swaps in %d commits", swaps.Load(), commits.Load())
	}
	s.Discard()
	p, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	_, rows, err := p.Query(`SELECT count(*), count(DISTINCT id) FROM t WHERE id >= 1000000`)
	if err != nil || rows[0][0].I != commits.Load() || rows[0][1].I != commits.Load() {
		t.Fatalf("%v rows, %v, after %d commits", rows, err, commits.Load())
	}
	es, _ := os.ReadDir(filepath.Dir(path))
	for _, e := range es {
		if n := e.Name(); n != "a.musq" && n != "a.musq.lock" && n != "a.musq.delta" {
			t.Errorf("%s is left", n)
		}
	}
}

// TestCompactionBesideWaitsForTheLastSession: closing the last session puts
// the file in place; discarding it leaves the files as they were, and none
// behind.
func TestCompactionBesideWaitsForTheLastSession(t *testing.T) {
	for _, finish := range []bool{true, false} {
		path, s := besideDB(t)
		buildBeside(t, path, s, func(int) error { return nil })
		want := sessionState(t, s)
		before, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		b := runningMerge(path)
		go func() { // the swap is held until the session leaves
			for !b.awaited.Load() || !finish && !b.stop.Load() {
				time.Sleep(time.Millisecond)
			}
			close(besideGo)
		}()
		if finish {
			err = s.Close()
		} else {
			err = s.Discard()
		}
		if err != nil {
			t.Fatal(err)
		}
		after, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if finish == os.SameFile(before, after) {
			t.Errorf("finish %v: the file was replaced: %v", finish, !finish)
		}
		if es, _ := os.ReadDir(filepath.Dir(path)); len(es) != 3 {
			t.Errorf("finish %v left %v", finish, es)
		}
		if got := fileState(t, path); got != want {
			t.Errorf("finish %v: got\n%.600s\nwant\n%.600s", finish, got, want)
		}
	}
}

// TestCompactionBesideATransaction: a transaction open while the files are
// replaced commits, and the statement after it reads the new files, or a
// session always in one would keep the first it opened for good.
func TestCompactionBesideATransaction(t *testing.T) {
	path, s := besideDB(t)
	defer s.Discard()
	next := buildBeside(t, path, s, func(int) error { return nil })
	besideWrite(t, s, next)
	if _, err := s.RefreshIfStale(); err != nil {
		t.Fatal(err)
	}
	old := s.src
	for _, q := range []string{`BEGIN`, `INSERT INTO t VALUES(900000, 1, 'in it')`} {
		if err := s.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	before := sessionState(t, s)
	goOn(t, path)
	if got := sessionState(t, s); got != before {
		t.Fatalf("the swap changed what a transaction reads: got\n%.600s\nwant\n%.600s", got, before)
	}
	if err := s.Exec(`COMMIT`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Commit(); err != nil {
		t.Fatal(err)
	}
	if got := fileState(t, path); got != before {
		t.Fatalf("after its commit the file has\n%.600s\nwant\n%.600s", got, before)
	}
	if _, err := s.RefreshIfStale(); err != nil {
		t.Fatal(err)
	}
	if s.src == old {
		t.Error("the session still reads the file that was replaced")
	}
	besideWrite(t, s, next+1)
	if got, want := fileState(t, path), sessionState(t, s); got != want {
		t.Fatalf("the commit after has\n%.600s\nwant\n%.600s", got, want)
	}
}

// TestRewriteBesideACompaction: a rewrite of the file while a compaction runs
// beside it stands: the compaction gives up, and removes its own files only.
func TestRewriteBesideACompaction(t *testing.T) {
	path, s := besideDB(t)
	defer s.Discard()
	next := buildBeside(t, path, s, func(int) error { return nil })
	b := runningMerge(path)
	other := b.from
	other.gen++
	if l := (tailLog{segPath: path, from: b.from, read: b.from.end}); l.copyTo(b.from) != nil || l.copyTo(other) == nil {
		t.Error("a log as long as the one the file was built from, of other files, was taken for it")
	}
	for _, q := range []string{`CREATE TABLE late(x)`, `INSERT INTO late VALUES(7)`} {
		if err := s.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Commit(); err != nil {
		t.Fatal(err)
	}
	left := func() (out []string) {
		es, _ := os.ReadDir(filepath.Dir(path))
		for _, e := range es {
			out = append(out, e.Name())
		}
		return out
	}
	if got := left(); len(got) != 5 { // the pair, the lock file, and the two being built
		t.Errorf("a rewrite took a file in use: %v left", got)
	}
	want := sessionState(t, s)
	goOn(t, path)
	if got := left(); len(got) != 3 {
		t.Errorf("%v left", got)
	}
	if got := fileState(t, path); got != want {
		t.Fatalf("got\n%.600s\nwant\n%.600s", got, want)
	}
	besideWrite(t, s, next)
	if got, want := fileState(t, path), sessionState(t, s); got != want {
		t.Fatalf("a commit after: got\n%.600s\nwant\n%.600s", got, want)
	}
}

// TestCheckpointBesideCommits: PRAGMA wal_checkpoint(TRUNCATE) of a large pair
// folds in what was committed before it while other sessions commit, and what
// they committed meanwhile stays in the log.
func TestCheckpointBesideCommits(t *testing.T) {
	path, s := besideDB(t)
	defer s.Discard()
	mustCommit(t, s, `PRAGMA journal_mode=WAL`)
	for i := range 20 {
		besideWrite(t, s, i)
	}
	want := sessionState(t, s)
	c, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Discard()
	built, held := make(chan struct{}), make(chan struct{})
	mergeSwapHookForTest = func(step int) error {
		if step == 1 {
			close(built)
			<-held
		}
		return nil
	}
	done := make(chan error)
	go func() {
		err := c.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
		if err == nil {
			_, err = c.Commit()
		}
		done <- err
	}()
	<-built
	if got := fileState(t, path); got != want {
		t.Fatalf("while it runs a reader has\n%.600s\nwant\n%.600s", got, want)
	}
	for i := range 5 {
		besideWrite(t, s, 20+i) // does not wait for it
	}
	want = sessionState(t, s)
	close(held)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := fileState(t, path); got != want {
		t.Fatalf("after it a reader has\n%.600s\nwant\n%.600s", got, want)
	}
	var batches int
	if err := withPubLimit(path, func(lim deltaLimit) error {
		f, st, err := readSegmentPairUnlocked(path, lim)
		if err == nil {
			batches = st.batches
			f.Close()
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if batches != 5 {
		t.Fatalf("%d batches in the log after it, want the 5 committed since", batches)
	}
	mergeSwapHookForTest = nil
	if _, err := c.RefreshIfStale(); err != nil {
		t.Fatal(err)
	}
	mustCommit(t, c, `PRAGMA wal_checkpoint(TRUNCATE)`)
	if segLogNonEmpty(path) {
		t.Fatal("a checkpoint nobody commits beside left a log")
	}
	if got := fileState(t, path); got != want {
		t.Fatalf("after the second a reader has\n%.600s\nwant\n%.600s", got, want)
	}
}
