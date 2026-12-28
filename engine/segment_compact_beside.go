package engine

import (
	"encoding/binary"
	"errors"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/samyfodil/musql/internal/filelock"
	"github.com/samyfodil/musql/internal/fsio"
	"github.com/samyfodil/musql/internal/mmapfile"
)

// A COMPACTION BESIDE THE COMMITS. A compaction rewrites the file, and the
// commit that took the log past compactionThreshold did all of it, 5 to 9 s for
// a 360 MB pair, with every other writer waiting for the writer byte it held.
// For a pair of mergeAheadMin or more that commit only starts it, on a
// goroutine: the published pair is read and the new file written beside it
// without the writer byte, which is taken only to put the file in place, for
// the time of one commit's sync and two renames.
//
// Commits go on meanwhile, so the swap replaces two files: the segment file,
// and the delta with one that names the new file and holds the batches
// committed since. No rename replaces two files, so a crash may fall between
// them. In order:
//
//  1. the new file, synced, takes the name <path>.compact-next;
//  2. the new delta, synced, is renamed over the delta;
//  3. <path>.compact-next is renamed over the file.
//
// Before 2 the old pair is whole and .compact-next is garbage. After 3 the new
// pair is. Between them the delta names a file newer than the one beside it,
// which was always refused (errDeltaNotForThisFile), and the next recovery finds
// that file in .compact-next and does 3 (finishSwap). A build that does not know
// the name refuses the pair: an error, never the old file without its log.
//
// 2 and 3 run as every replacement does: under the writer byte and the pin,
// between a record of "unknown" and the new one, so no reader sees a step of
// it. Every session, this process's too, follows it as it follows another
// connection's compaction.

const (
	// segMergeByte is held exclusive while a file is built beside the commits,
	// by whoever builds it, and while leftovers are removed (removeLeftovers).
	segMergeByte = 5

	segNextSuffix = ".compact-next"

	// mergeAheadHeld is how many thresholds the log may reach before a commit
	// compacts the pair itself: four quarters of the file, so a writer faster
	// than the build doubles the pair and no more.
	mergeAheadHeld = 4

	// mergeSwapWait bounds each wait of a swap for the bytes it needs, and the
	// pause after one: a commit is never held off for longer by a swap that is
	// itself waiting for a reader.
	mergeSwapWait = 50 * time.Millisecond
)

// mergeAheadMin is the pair size from which a compaction runs beside the
// commits: a smaller one takes a commit under half a second.
var mergeAheadMin int64 = 32 << 20

// mergeAheadWanted is false where a file another handle has open cannot be
// renamed over, so step 3 could fail for as long as a reader keeps the file
// mapped, and on js/wasm, which has one thread.
const mergeAheadWanted = runtime.GOOS != "windows" && runtime.GOOS != "js"

var errMergeStopped = errors.New("engine: compaction stopped")

// mergeAhead is one compaction beside the commits.
type mergeAhead struct {
	segPath string
	lf      *os.File // holds segMergeByte
	stop    atomic.Bool
	awaited atomic.Bool // someone waits for it: its swap gives up after BusyTimeout
	done    chan struct{}

	// Set before done is closed.
	from pubRecord // the state it folded
	err  error
}

// mergesAhead is this process's compactions and its sessions on each file: the
// last to leave waits for the compaction, or stops it.
var mergesAhead struct {
	sync.Mutex
	files map[string]*mergeFile
}

type mergeFile struct {
	sessions int
	running  *mergeAhead
	// retry is the log size a compaction is tried again at, after one failed:
	// a full disk is not filled again at every commit.
	retry int64
}

func mergeKey(segPath string) string {
	if abs, err := filepath.Abs(segPath); err == nil {
		return abs
	}
	return segPath
}

func joinMerges(segPath string) {
	m, k := &mergesAhead, mergeKey(segPath)
	m.Lock()
	defer m.Unlock()
	if m.files == nil {
		m.files = map[string]*mergeFile{}
	}
	if m.files[k] == nil {
		m.files[k] = &mergeFile{}
	}
	m.files[k].sessions++
}

// leaveMerges is a session of segPath closing. The last one waits for the
// compaction the process began, as C's last connection checkpoints: left to
// the exit it would be lost, and each short-lived process would begin it again.
// With finish false it is stopped.
func leaveMerges(segPath string, finish bool) {
	m, k := &mergesAhead, mergeKey(segPath)
	m.Lock()
	f := m.files[k]
	if f == nil {
		m.Unlock()
		return
	}
	f.sessions--
	last, b := f.sessions <= 0, f.running
	if last {
		delete(m.files, k)
	}
	m.Unlock()
	if last && b != nil {
		b.awaited.Store(true)
		if !finish {
			b.stop.Store(true)
		}
		<-b.done
	}
}

// mergesBeside reports whether this session's compactions of a pair of size
// bytes run beside the commits. One that keeps the writer byte would never let
// the swap in.
func (n *Session) mergesBeside(size int64) bool {
	return mergeAheadWanted && size >= mergeAheadMin && n.pubFile && !n.DB.inMemory && n.maxSize == 0 && !n.modeHeld && n.segLockFile == nil
}

// compactBeside is compactIfWorthIt's compaction for a pair large enough to be
// compacted beside the commits: it sees that one is running. false leaves the
// compaction to the caller.
func (n *Session) compactBeside(segSize, logSize, threshold int64) bool {
	if logSize < threshold || !n.mergesBeside(segSize+logSize) {
		return false
	}
	if logSize >= mergeAheadHeld*threshold {
		stopMerge(n.segPath)
		return false
	}
	startMerge(n.segPath, logSize, threshold/4)
	return true
}

// foldLog folds every batch committed so far into the file, beside the commits
// that go on (segmentWALCheckpoint). false leaves it to a rewrite.
func (n *Session) foldLog() bool {
	if n.txnLock || n.live == nil {
		return false
	}
	now, ok := readPub(n.live)
	if !ok || !n.mergesBeside(n.pairStamp()[0].size+now.end) {
		return false
	}
	// A compaction already running may have begun before the last of them.
	for range 2 {
		b := startMerge(n.segPath, math.MaxInt64, 0)
		if b == nil {
			return false
		}
		b.awaited.Store(true)
		<-b.done
		if b.err != nil {
			return false
		}
		if b.from.endCtr >= now.endCtr {
			return true
		}
	}
	return false
}

// startMerge starts a compaction of segPath beside the commits, or answers the
// one this process is at. nil where another process is at one, or one of this
// process failed when the log was not again bytes shorter than logSize.
func startMerge(segPath string, logSize, again int64) *mergeAhead {
	mergesAhead.Lock()
	defer mergesAhead.Unlock()
	f := mergesAhead.files[mergeKey(segPath)]
	if f == nil {
		return nil
	}
	if f.running != nil {
		return f.running
	}
	if logSize < f.retry {
		return nil
	}
	lf, err := openSegmentLockFile(segPath)
	if err != nil {
		return nil
	}
	if ok, err := filelock.LockRange(lf, segMergeByte, 1, true); err != nil || !ok {
		lf.Close()
		return nil
	}
	b := &mergeAhead{segPath: segPath, lf: lf, done: make(chan struct{})}
	f.running, f.retry = b, 0
	go func() {
		b.err = b.run()
		mergesAhead.Lock()
		f.running = nil
		if b.err != nil && !errors.Is(b.err, errMergeStopped) {
			f.retry = logSize + again
		}
		mergesAhead.Unlock()
		lf.Close()
		close(b.done)
	}()
	return b
}

func (b *mergeAhead) run() error {
	// Room first: what a crash left may be as large as the file to come.
	if err := withSegmentWriterWait(b.segPath, BusyTimeout, func(*os.File, func(func() error) error) error {
		removeLeftoversHeld(b.segPath)
		return nil
	}); err != nil && !errors.Is(err, ErrBusy) {
		return err
	}
	var f *SegmentFile
	var dm *mmapfile.File
	err := withSegmentReadLockWait(b.segPath, BusyTimeout, func(lim deltaLimit) (err error) {
		if f, err = OpenSegmentFile(b.segPath); err != nil {
			return err
		}
		if dm, err = mmapfile.Open(segDeltaPath(b.segPath)); err != nil {
			f.Close()
			return err
		}
		_, err = lim.cut(f, dm.Data())
		if v, _, _, ok := deltaHeader(dm.Data()); err == nil && (f.version < segPubVersion || lim.rec.end == 0 ||
			!ok || v != segDeltaVersion || len(f.legacyConcat) > 0) {
			// The batches committed meanwhile are copied as they are, so they have
			// to be ones the new file's log may hold.
			err = errMergeStopped
		}
		if err != nil {
			f.Close()
			dm.Close()
		}
		b.from = lim.rec
		return err
	})
	if err != nil {
		return err
	}
	defer dm.Close()
	st, err := replayPublished(f, dm.Data(), deltaLimit{rec: b.from, ok: true}, f.committedRows())
	if err == nil {
		err = f.applyDeltaCatalog(st.catalog)
	}
	if err != nil {
		f.Close()
		return err
	}
	tmp, err := writeCompacted(b.segPath, f, st, &b.stop)
	if err != nil {
		return err
	}
	return b.swap(tmp, st.endCtr, st.endPages)
}

// mergeSwapHookForTest, when set, runs before each rename of a swap (steps 1
// to 3 above) and can fail it there, leaving what a crash would.
var mergeSwapHookForTest func(step int) error

func mergeSwapStep(step int) error {
	if mergeSwapHookForTest != nil {
		return mergeSwapHookForTest(step)
	}
	return nil
}

// swap puts tmp, which stands for the state from, in the place of the file,
// and beside it a log of the batches committed since.
func (b *mergeAhead) swap(tmp string, ctr, pages uint32) error {
	mine := tmp // what is garbage if this fails; .compact-next is the state's from step 2 on
	defer func() {
		if mine != "" {
			os.Remove(mine)
		}
	}()
	fi, err := os.Stat(tmp)
	if err != nil {
		return err
	}
	log, err := newTailLog(b.segPath, b.from, ctr, pages, deltaTailSize(fi.Size()))
	if err != nil {
		return err
	}
	defer log.discard()
	// Most of them are copied and synced here, before any commit has to wait.
	if cur, ok := readPub(b.lf); ok {
		if err := log.copyTo(cur); err != nil {
			return err
		}
	}
	next := b.segPath + segNextSuffix
	if err := mergeSwapStep(1); err != nil {
		return err
	}
	if err := fsio.Rename(tmp, next); err != nil {
		return err
	}
	mine = next
	if err := syncDir(b.segPath); err != nil {
		return err
	}
	for start := time.Now(); ; time.Sleep(mergeSwapWait) {
		if b.stop.Load() || b.awaited.Load() && time.Since(start) > BusyTimeout {
			return errMergeStopped
		}
		err := withSegmentWriterWait(b.segPath, mergeSwapWait, func(lf *os.File, pin func(func() error) error) error {
			// A locking_mode=exclusive reader refuses the replacement, as it does a
			// commit: found out here, and kept out from here on (lockPubShared).
			if err := acquireLock(lf, segCommitByte, 1, true, mergeSwapWait); err != nil {
				return err
			}
			defer releaseLock(lf, segCommitByte, 1)
			if err := acquireLock(lf, segPubByte, 1, true, 0); err != nil {
				return err
			}
			releaseLock(lf, segPubByte, 1)
			cur, ok := readPub(lf)
			if !ok {
				return errMergeStopped
			}
			if err := log.copyTo(cur); err != nil {
				return err
			}
			return pin(func() error {
				endChange, err := segChangeBeginOn(b.segPath, lf)
				if err != nil {
					return err
				}
				defer endChange()
				return pubReplaceWith(b.segPath, lf, log.record(cur), func() error {
					if err := mergeSwapStep(2); err != nil {
						return err
					}
					if err := fsio.Rename(log.f.Name(), segDeltaPath(b.segPath)); err != nil {
						return err
					}
					mine = ""
					if err := syncDir(b.segPath); err != nil {
						return err
					}
					if err := mergeSwapStep(3); err != nil {
						return err
					}
					if err := fsio.Rename(next, b.segPath); err != nil {
						return err
					}
					return syncDir(b.segPath)
				})
			})
		})
		if !errors.Is(err, ErrBusy) {
			return err
		}
	}
}

// tailLog is the delta a swap leaves: the new file's, holding the batches
// committed since the state it was built from.
type tailLog struct {
	segPath    string
	f          *os.File
	from       pubRecord // the old log's record at that state
	ctr, pages uint32    // the new file's

	read     int64 // where in the old log the next batch to copy begins
	oldCksum uint64
	end      int64
	cksum    uint64
}

func newTailLog(segPath string, from pubRecord, ctr, pages uint32, zeros int64) (*tailLog, error) {
	f, err := os.CreateTemp(filepath.Dir(segPath), filepath.Base(segPath)+rewriteDelta)
	if err != nil {
		return nil, err
	}
	hdr := segDeltaHeader(ctr, pages)
	l := &tailLog{segPath: segPath, f: f, from: from, ctr: ctr, pages: pages, read: from.end, oldCksum: from.cksum,
		end: segDeltaHdrSize, cksum: binary.LittleEndian.Uint64(hdr[24:])}
	if err := writeZeroTail(f, hdr, zeros); err != nil {
		l.discard()
		return nil, err
	}
	return l, nil
}

// discard closes the log, and removes it unless a swap took its name.
func (l *tailLog) discard() {
	l.f.Close()
	os.Remove(l.f.Name())
}

// record is what the swap publishes with the log, once it holds cur's.
func (l *tailLog) record(cur pubRecord) pubRecord {
	r := pubRecord{endCtr: cur.endCtr, endPages: cur.endPages, baseCtr: l.ctr, basePages: l.pages}
	if l.end > segDeltaHdrSize {
		r.end, r.cksum = l.end, l.cksum
	}
	return r
}

// copyTo copies the batches published up to cur, each one's checksum chained
// from its new place, and syncs them. It refuses a log that is not the one the
// new file was built from, or that does not read as it was written.
func (l *tailLog) copyTo(cur pubRecord) error {
	if cur.gen != l.from.gen || cur.end < l.read || cur.baseCtr != l.from.baseCtr || cur.basePages != l.from.basePages {
		return errMergeStopped // the files were replaced since
	}
	if cur.end == l.read {
		return nil
	}
	dm, err := mmapfile.Open(segDeltaPath(l.segPath))
	if err != nil {
		return err
	}
	defer dm.Close()
	data := dm.Data()
	if v, ok := deltaHeaderFor(data, cur.baseCtr, cur.basePages); !ok || v != segDeltaVersion || int64(len(data)) < cur.end {
		return errMergeStopped
	}
	const w = 8 // segDeltaLenWidth(segDeltaVersion)
	for data = data[:cur.end]; l.read < cur.end; {
		rest := data[l.read:]
		if len(rest) < w+segDeltaTrailerSz {
			return errMergeStopped
		}
		n := binary.LittleEndian.Uint64(rest)
		if n == 0 || n > uint64(len(rest)-w-segDeltaTrailerSz) {
			return errMergeStopped
		}
		batch := rest[:w+n+segDeltaTrailerSz-8] // but for its checksum
		if l.oldCksum = segDeltaChecksum(segDeltaVersion, batch, l.oldCksum); l.oldCksum != binary.LittleEndian.Uint64(rest[len(batch):]) {
			return errMergeStopped
		}
		l.cksum = segDeltaChecksum(segDeltaVersion, batch, l.cksum)
		var sum [8]byte
		binary.LittleEndian.PutUint64(sum[:], l.cksum)
		if _, err := fsio.WriteAt(l.f, batch, l.end); err != nil {
			return err
		}
		if _, err := fsio.WriteAt(l.f, sum[:], l.end+int64(len(batch))); err != nil {
			return err
		}
		l.read += int64(len(batch)) + 8
		l.end += int64(len(batch)) + 8
	}
	if l.oldCksum != cur.cksum {
		return errMergeStopped
	}
	return datasyncDelta(l.f)
}

// swapUnfinished reports whether a crash cut a swap between its two renames:
// the delta names a file newer than segPath's, of ctr and pages, and
// .compact-next is that file.
func swapUnfinished(segPath string, ctr, pages uint32) bool {
	f, err := os.Open(segDeltaPath(segPath))
	if err != nil {
		return false // no delta to name one; a reader finds any other error itself
	}
	defer f.Close()
	var hdr [segDeltaHdrSize]byte
	n, _ := fsio.ReadAt(f, hdr[:], 0)
	_, dctr, dpages, ok := deltaHeader(hdr[:n])
	if !ok || dctr <= ctr {
		return false
	}
	v, nctr, npages, err := segHead(segPath + segNextSuffix)
	return err == nil && v >= segPubVersion && nctr == dctr && npages == dpages
}

// finishSwap does the second rename of an unfinished swap, under the writer
// byte. The first is made durable before it: on a disk that kept only the
// second, the file would stand beside its old log, without the batches the new
// one holds.
func finishSwap(segPath string) error {
	if err := syncDir(segPath); err != nil {
		return err
	}
	if err := fsio.Rename(segPath+segNextSuffix, segPath); err != nil {
		return err
	}
	return syncDir(segPath)
}

// stopMerge stops the compaction this process runs beside the commits of
// segPath, whose files the caller is about to replace.
func stopMerge(segPath string) {
	m := &mergesAhead
	m.Lock()
	defer m.Unlock()
	if f := m.files[mergeKey(segPath)]; f != nil {
		f.retry = 0
		if f.running != nil {
			f.running.stop.Store(true)
		}
	}
}
