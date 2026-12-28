package engine

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// killHelperEnv makes the test binary a process that writes until it is killed:
// "<first writer> <step> <nth> <path>".
const killHelperEnv = "MUSQL_KILL_HELPER"

const (
	killWriters = 2 // in each process
	killKept    = 20
	// killSteps are where a process kills itself: 1 to 3 before each rename of a
	// swap, 4 once the last is done and nothing says so yet. 0 leaves it to the
	// parent, at any moment.
	killSteps = 4
)

func killSelf() {
	if p, err := os.FindProcess(os.Getpid()); err == nil {
		p.Kill()
	}
	select {}
}

// TestKilledWriterHelper is not a test: TestKilledWritersLoseNothing runs it in
// processes of its own and kills them.
func TestKilledWriterHelper(t *testing.T) {
	arg := strings.SplitN(os.Getenv(killHelperEnv), " ", 4)
	if len(arg) != 4 {
		t.Skip("a process of TestKilledWritersLoseNothing")
	}
	first, _ := strconv.Atoi(arg[0])
	step, _ := strconv.Atoi(arg[1])
	nth, _ := strconv.Atoi(arg[2])
	path := arg[3]
	mergeAheadMin = 1
	mergeSwapHookForTest = func(s int) error {
		if s != min(step, 3) {
			return nil
		}
		if nth--; nth > 0 {
			return nil
		}
		if step < 4 {
			killSelf()
		}
		was, err := os.Stat(path)
		if err != nil {
			return err
		}
		go func() {
			for {
				if is, err := os.Stat(path); err != nil || !os.SameFile(was, is) {
					killSelf()
				}
			}
		}()
		return nil
	}
	var ws sync.WaitGroup
	for i := range killWriters {
		ws.Go(func() { killWriter(path, first+i) })
	}
	ws.Wait()
	os.Exit(1)
}

// killWriter commits for as long as it lives, and says each commit once it is
// answered.
func killWriter(path string, w int) {
	must := func(err error) {
		if err != nil {
			fmt.Printf("writer %d: %v\n", w, err)
			os.Exit(1)
		}
	}
	waiting := func(f func() error) error {
		err := f()
		for ; errors.Is(err, ErrBusy); err = f() {
			time.Sleep(time.Millisecond)
		}
		return err
	}
	var n *Session
	must(waiting(func() (err error) { n, err = OpenWrite(path); return err }))
	for {
		must(waiting(func() error { return n.BeginWriteTxn(false) }))
		_, err := n.RefreshIfStale()
		must(err)
		_, rows, err := n.Query(fmt.Sprintf(`SELECT k FROM last WHERE w = %d`, w), nil)
		must(err)
		k := rows[0][0].I + 1
		for _, q := range []string{
			fmt.Sprintf(`INSERT INTO done VALUES(%d, %d)`, w, k),
			fmt.Sprintf(`UPDATE last SET k = k + 1 WHERE w = %d`, w),
			fmt.Sprintf(`UPDATE acc SET v = v + CASE id WHEN 1 THEN %d ELSE -%d END`, k, k),
			fmt.Sprintf(`INSERT INTO fill(w, k, v) VALUES(%d, %d, hex(randomblob(%d)))`, w, k, 1000+rand.IntN(40000)),
			fmt.Sprintf(`DELETE FROM fill WHERE w = %d AND k = %d`, w, k-killKept),
		} {
			must(n.Exec(q))
		}
		_, err = n.Commit()
		must(err)
		fmt.Printf("%d %d\n", w, k)
		// What replaces the files another way, in between.
		q := ""
		switch rand.IntN(60) {
		case 0:
			q = `VACUUM`
		case 1:
			q = `PRAGMA wal_checkpoint(TRUNCATE)`
		case 2:
			q = fmt.Sprintf(`CREATE TABLE IF NOT EXISTS extra%d(x)`, rand.IntN(5))
		}
		if q != "" {
			_, err := n.RefreshIfStale()
			if err == nil {
				err = n.Exec(q)
			}
			if err == nil {
				_, err = n.Commit()
			}
			if errors.Is(err, ErrBusy) {
				n.Discard()
				must(waiting(func() (err error) { n, err = OpenWrite(path); return err }))
				continue
			}
			must(err)
		}
	}
}

// killChild is one process of writers.
type killChild struct {
	cmd    *exec.Cmd
	out    sync.WaitGroup
	killed atomic.Bool
}

func (c *killChild) kill() {
	c.killed.Store(true)
	c.cmd.Process.Kill()
	c.out.Wait()
	c.cmd.Wait()
}

// killAcked is the last commit of each writer that was answered.
type killAcked [2 * killWriters]atomic.Int64

func (a *killAcked) now() (floor [2 * killWriters]int64) {
	for i := range a {
		floor[i] = a[i].Load()
	}
	return floor
}

func startKillChild(t *testing.T, path string, first, step, nth int, acked *killAcked) *killChild {
	t.Helper()
	c := &killChild{cmd: exec.Command(os.Args[0], "-test.run=^TestKilledWriterHelper$", "-test.count=1")}
	c.cmd.Env = append(os.Environ(), fmt.Sprintf("%s=%d %d %d %s", killHelperEnv, first, step, nth, path))
	out, err := c.cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	c.cmd.Stderr = os.Stderr
	if err := c.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	c.out.Go(func() {
		for r := bufio.NewReader(out); ; {
			l, err := r.ReadString('\n')
			if err != nil {
				if err != io.EOF && !errors.Is(err, os.ErrClosed) {
					t.Error(err)
				}
				return
			}
			var w int
			var k int64
			if n, _ := fmt.Sscanf(l, "%d %d", &w, &k); n != 2 {
				t.Errorf("a writing process says %q", l)
				continue
			}
			acked[w].Store(k)
		}
	})
	return c
}

// checkKilled is the state a reader has: whole, and no older than floor.
func checkKilled(floor [2 * killWriters]int64, query func(string) ([][]Value, error)) error {
	rows, err := query(`SELECT l.w, l.k, (SELECT sum(v) FROM acc), count(d.k), coalesce(max(d.k), 0),
		(SELECT count(*) FROM fill f WHERE f.w = l.w), (SELECT coalesce(min(f.k), 1) FROM fill f WHERE f.w = l.w)
		FROM last l LEFT JOIN done d ON d.w = l.w GROUP BY l.w ORDER BY l.w`)
	if err != nil {
		return err
	}
	if len(rows) != len(floor) {
		return fmt.Errorf("%d writers, want %d", len(rows), len(floor))
	}
	for w, r := range rows {
		last, sum, count, top, filled, low := r[1].I, r[2].I, r[3].I, r[4].I, r[5].I, r[6].I
		if last < floor[w] {
			return fmt.Errorf("writer %d: commit %d was answered, the last there is %d", w, floor[w], last)
		}
		if sum != 0 || count != last || top != last || filled != min(last, killKept) || low != max(1, last-killKept+1) {
			return fmt.Errorf("writer %d: half a commit: last %d, accounts %d, rows %d up to %d, %d kept from %d", w, last, sum, count, top, filled, low)
		}
	}
	return nil
}

func checkKilledFile(path string, floor [2 * killWriters]int64) error {
	p, err := Open(path)
	if err != nil {
		return err
	}
	defer p.Close()
	return checkKilled(floor, func(q string) ([][]Value, error) { _, rows, err := p.Query(q); return rows, err })
}

func checkKilledSession(s *Session, floor [2 * killWriters]int64) error {
	if _, err := s.RefreshIfStale(); err != nil {
		return err
	}
	return checkKilled(floor, func(q string) ([][]Value, error) { _, rows, err := s.Query(q, nil); return rows, err })
}

// TestKilledWritersLoseNothing kills processes that commit, compact beside
// their commits, vacuum, checkpoint and change the schema: at every step of a
// swap and at any moment, alone and beside another process of writers, with a
// session of this process on the file and without one. Every commit that was
// answered is there, none is there in part, what this process reads meanwhile
// is whole and as new as the answers, and a compaction leaves nothing of the
// crashes behind. MUSQL_KILL_ROUNDS sets how many are killed.
func TestKilledWritersLoseNothing(t *testing.T) {
	if !mergeAheadWanted {
		t.Skip("compactions do not run beside commits here")
	}
	rounds := 2 * killSteps
	if testing.Short() {
		rounds = killSteps + 1
	}
	if s := os.Getenv("MUSQL_KILL_ROUNDS"); s != "" {
		rounds, _ = strconv.Atoi(s)
	}
	path := filepath.Join(t.TempDir(), "k.musq")
	qs := []string{`CREATE TABLE acc(id INTEGER PRIMARY KEY, v INT)`, `INSERT INTO acc VALUES(1, 0), (2, 0)`,
		`CREATE TABLE last(w INTEGER PRIMARY KEY, k INT)`, `CREATE TABLE done(w INT, k INT, PRIMARY KEY(w, k)) WITHOUT ROWID`,
		`CREATE TABLE fill(id INTEGER PRIMARY KEY, w INT, k INT, v TEXT)`, `CREATE INDEX fillw ON fill(w, k)`}
	var acked killAcked
	for w := range acked {
		qs = append(qs, fmt.Sprintf(`INSERT INTO last VALUES(%d, 0)`, w))
	}
	buildDB(t, path, qs...)

	var held *Session
	defer func() {
		if held != nil {
			held.Discard()
		}
	}()
	seen := map[string]int{} // what the kills left
	var reads atomic.Int64
	for round := range rounds {
		step := round % (2 * killSteps)
		if step > killSteps {
			step = 0
		}
		if (round/3)%2 == 0 != (held != nil) {
			if held != nil {
				held.Discard()
				held = nil
			} else {
				var err error
				if held, err = OpenWriteWait(path, BusyTimeout); err != nil {
					t.Fatal(err)
				}
			}
		}
		stop := make(chan struct{})
		var rs sync.WaitGroup
		reading := func(read func(floor [2 * killWriters]int64) error) {
			rs.Go(func() {
				for {
					select {
					case <-stop:
						return
					default:
					}
					if err := read(acked.now()); err != nil && !errors.Is(err, ErrBusy) {
						t.Errorf("round %d, step %d, while they write: %v", round, step, err)
						return
					}
					reads.Add(1)
				}
			})
		}
		reading(func(floor [2 * killWriters]int64) error { return checkKilledFile(path, floor) })
		if held != nil {
			reading(func(floor [2 * killWriters]int64) error { return checkKilledSession(held, floor) })
		}
		a := startKillChild(t, path, 0, step, 1+rand.IntN(2), &acked)
		var b *killChild
		if round%2 == 1 {
			b = startKillChild(t, path, killWriters, 0, 0, &acked)
		}
		if step == 0 {
			for was, t0 := acked[0].Load(), time.Now(); acked[0].Load() == was && time.Since(t0) < time.Minute; {
				time.Sleep(time.Millisecond)
			}
			time.Sleep(time.Duration(rand.IntN(1500)) * time.Millisecond)
			a.kill()
		} else {
			died := make(chan struct{})
			go func() { a.out.Wait(); close(died) }()
			// Counted in commits: a disk may stop for seconds.
			for was, dead := acked[0].Load(), false; !dead; {
				select {
				case <-died:
					dead = true
				case <-time.After(100 * time.Millisecond):
					if n := acked[0].Load() - was; n > 2000 {
						t.Errorf("round %d: no swap reached step %d in %d commits", round, step, n)
						a.kill()
					}
				}
			}
			a.kill()
		}
		if b != nil {
			time.Sleep(time.Duration(rand.IntN(300)) * time.Millisecond)
			b.kill()
		}
		close(stop)
		rs.Wait()
		if left, _ := filepath.Glob(path + ".*"); b == nil {
			for _, l := range left {
				kind, _, _ := strings.Cut(strings.TrimPrefix(l, path), "-")
				if strings.HasSuffix(l, segNextSuffix) {
					kind = segNextSuffix
				}
				seen[kind]++
			}
		}
		floor := acked.now()
		if held != nil {
			if err := checkKilledSession(held, floor); err != nil {
				t.Errorf("round %d, step %d, the session: %v", round, step, err)
			}
		}
		if err := checkKilledFile(path, floor); err != nil {
			t.Errorf("round %d, step %d, a new reader: %v", round, step, err)
		}
		if round%4 == 3 {
			if _, err := CompactSegmentFile(path); err != nil {
				t.Errorf("round %d: %v", round, err)
			}
			for _, l := range func() []string { l, _ := filepath.Glob(path + ".*"); return l }() {
				if l != segDeltaPath(path) && l != path+segmentLockSuffix {
					t.Errorf("round %d: a compaction left %s", round, filepath.Base(l))
				}
			}
			if err := checkKilledFile(path, floor); err != nil {
				t.Errorf("round %d, step %d, compacted: %v", round, step, err)
			}
		}
		if t.Failed() {
			return
		}
	}
	t.Logf("%d rounds, %d reads while they wrote, commits answered %v, left by the kills %v", rounds, reads.Load(), acked.now(), seen)
}
