package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/samyfodil/musql/internal/filelock"
	"github.com/samyfodil/musql/internal/fsio"
	"github.com/samyfodil/musql/internal/mmapfile"
)

// Compaction folds the row-major delta back into columnar segments.
// The delta is the cheap append half of persistence; compaction restores
// the columnar fast paths that the delta disrupts.
//
// ---- crash safety ----
//
// The new segment file is written to a TEMPORARY path in the same directory,
// fsynced, then renamed over the old one; only then is the delta removed. Every
// interruption leaves a readable pair:
//
//   - before the rename: the old segments plus the whole delta, which is the
//     state that was already being read. The temp file is garbage and is
//     removed by the next attempt (removeLeftovers).
//   - after the rename, before the delta is gone: the NEW segments plus a delta
//     whose header names the OLD file's identity, so replaySegDelta rejects the
//     pairing (errDeltaNotForThisFile) rather than applying the log twice, and
//     a recovery serves the new file alone (pubRecover).
//
// That last case is the one worth stating plainly, because applying a log twice
// is not a slow answer, it is a wrong one: the log's rows would be re-put over
// segments that already contain them (harmless) and its tombstones re-applied to
// rowids a later insert had reused (not harmless). Naming the base file in the
// delta's header is what makes the pairing checkable instead of assumed.

// CompactSegmentFile folds segPath's delta into its segments and removes the
// delta, leaving a segment file whose own recorded state is the one the pair had.
//
// It reports whether anything was done: a missing or empty delta is not an error
// and not work.
func CompactSegmentFile(segPath string) (bool, error) {
	var did bool
	err := withSegmentWriterWait(segPath, BusyTimeout, func(lf *os.File, pin func(func() error) error) error {
		var cerr error
		did, cerr = compactSegmentFile(segPath, false, lf, func(install func() error) error {
			return pin(func() error { return pubReplaceAlone(segPath, lf, install) })
		})
		return cerr
	})
	return did, err
}

// compactSegmentFile is CompactSegmentFile, leaving a written-ahead delta tail
// behind when tail is set (segment_delta_tail.go). The caller holds the writer
// byte on lf; replace runs the swap of the files, under exclusive ownership,
// and publishes what it leaves.
func compactSegmentFile(segPath string, tail bool, lf *os.File, replace func(install func() error) error) (bool, error) {
	// Every change to the pair is announced in the lock file's change word
	// (segment_change.go), so a reader's freshness check can skip the stamps.
	endChange, cerr := segChangeBegin(segPath)
	if cerr != nil {
		return false, cerr
	}
	defer endChange()
	f, err := OpenSegmentFile(segPath)
	if err != nil {
		return false, err
	}
	baseCtr, basePages := f.srcChangeCounter, f.srcPageCount
	deltaPath := segDeltaPath(segPath)
	// MAPPED, not read: the replay's rows alias these bytes, and a read put the
	// whole log on the heap beside them.
	dm, derr := mmapfile.Open(deltaPath)
	if derr != nil {
		f.Close()
		if os.IsNotExist(derr) {
			return false, nil
		}
		return false, derr
	}
	defer dm.Close()
	// The published log only: past it lies what a failed commit left.
	var st *segDeltaState
	rerr := heldPub(segPath, lf, func(lim deltaLimit) error {
		var err error
		st, err = replayPublished(f, dm.Data(), lim, f.committedRows())
		return err
	})
	if rerr == nil {
		rerr = f.applyDeltaCatalog(st.catalog)
	}
	if rerr != nil {
		f.Close()
		return false, rerr
	}
	if st.empty() && st.catalog == nil {
		f.Close()
		// A delta that carries no surviving change still moved the pair's
		// recorded state, so it cannot simply be deleted: rewriting the segment
		// file at the new state is what makes removing it safe.
		if st.endCtr == baseCtr && st.endPages == basePages {
			return false, fsio.Remove(deltaPath)
		}
	}

	removeLeftovers(segPath, lf)
	tmpPath, werr := writeCompacted(segPath, f, st, nil)
	if werr != nil {
		return false, werr
	}
	defer os.Remove(tmpPath) // a no-op once the rename below has taken it
	// Only the rename is the swap. The new file holds exactly the published
	// state, so it is published at once, before the directory's sync: a reader
	// can see nothing the old pair did not hold, and a crash before the sync
	// leaves the old pair, the same state. The old delta, left beside the new
	// file until it goes, names the old file, so no reader replays it.
	if rerr := replace(func() error {
		return fsio.Rename(tmpPath, segPath) // see fsio.Rename
	}); rerr != nil {
		return false, rerr
	}
	// Only now: before the rename is durable the delta is the only record of
	// these rows. Left behind, it is harmless (above) and the next commit or
	// rewrite replaces it.
	if syncDir(segPath) != nil {
		return true, nil
	}
	fsio.Remove(deltaPath)
	syncDir(segPath)
	// Already durable: a tail that fails to write leaves no delta, as before.
	if tail {
		if fi, serr := os.Stat(segPath); serr == nil {
			writeDeltaTail(segPath, st.endCtr, st.endPages, deltaTailSize(fi.Size()))
		}
	}
	return true, nil
}

// writeCompacted writes the file that f and its log st fold into beside
// segPath, synced, and returns its name. It closes f. stop, when not nil, ends
// it early once set.
func writeCompacted(segPath string, f *SegmentFile, st *segDeltaState, stop *atomic.Bool) (tmpPath string, err error) {
	defer f.Close()
	w, err := newSegFileWriterFor(segPath)
	if err != nil {
		return "", err
	}
	w.stop = stop
	defer w.discard()
	tables, err := mergeSegmentsWithDelta(f, st, w)
	if err != nil {
		return "", err
	}
	// The CATALOG rides through unchanged. Compaction rewrites the ROWS; it has no
	// business touching the schema, and calling the catalog-less WriteSegmentFile
	// here silently dropped every index, view, trigger and AUTOINCREMENT counter
	// from the file it produced -- caught by TestExportImportIsLossless, which
	// compacts on the way out. The log's last catalog record is the catalog by
	// now (applyDeltaCatalog), and is folded in with the rows.
	cat := f.Catalog()

	tmp, err := os.CreateTemp(filepath.Dir(segPath), filepath.Base(segPath)+rewriteCompact)
	if err != nil {
		return "", err
	}
	tmpPath = tmp.Name()
	tmp.Close()
	defer func() {
		if err != nil {
			os.Remove(tmpPath)
		}
	}()

	// The compacted file records the state the PAIR was at, which is what makes
	// it a drop-in replacement: a reader that accepted segments+delta accepts
	// this file alone. The old file stays mapped until here: carried segments
	// were written to the scratch straight out of it.
	if err := w.finish(tmpPath, tables, cat, st.endCtr, st.endPages); err != nil {
		return "", err
	}
	return tmpPath, syncSegFile(tmpPath)
}

// The names of the files a rewrite of a database makes beside it, after the
// database's own (os.CreateTemp puts digits for the star). The .tmp at their end
// is what lets removeLeftovers remove them: a copy someone made by hand and
// dated, "shop.musq.delta-20261227", has none.
const (
	rewriteScratch = ".segments-*.tmp"
	rewriteCompact = ".compact-*.tmp"
	rewriteDDL     = ".ddl-*.tmp"
	rewriteDelta   = ".delta-*.tmp"
)

// removeLeftovers removes what a crash left of an earlier rewrite of segPath,
// up to a whole database a file. Every such file is made under the writer byte,
// which the caller holds, or under the merge byte, which is taken here on lf
// unless it is held: then a file is being built, and nothing is removed. So
// none is in use. What a build before this one left has other names and stays:
// ".segments-N" does not say whose it is.
func removeLeftovers(segPath string, lf *os.File) {
	if ok, err := filelock.LockRange(lf, segMergeByte, 1, true); err != nil || !ok {
		return
	}
	defer releaseLock(lf, segMergeByte, 1)
	removeLeftoversHeld(segPath)
}

// removeLeftoversHeld is removeLeftovers for a caller holding both bytes.
func removeLeftoversHeld(segPath string) {
	if _, ctr, pages, err := segHead(segPath); err != nil || swapUnfinished(segPath, ctr, pages) {
		return // what is there is part of the database: a recovery's to put in place
	}
	dir, base := filepath.Split(segPath)
	if dir == "" {
		dir = "."
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		rest, ok := strings.CutPrefix(e.Name(), base)
		if !ok || !e.Type().IsRegular() {
			continue
		}
		if rest == segNextSuffix {
			os.Remove(filepath.Join(dir, e.Name()))
			continue
		}
		for _, name := range []string{rewriteScratch, rewriteCompact, rewriteDDL, rewriteDelta} {
			kind, end, _ := strings.Cut(name, "*")
			digits, ok := strings.CutPrefix(rest, kind)
			digits, ended := strings.CutSuffix(digits, end)
			if ok && ended && digits != "" && strings.Trim(digits, "0123456789") == "" {
				os.Remove(filepath.Join(dir, e.Name()))
			}
		}
	}
}

// segsCarried counts segments compaction carried over as their bytes. A test
// needs it because a rebuilt untouched segment is byte-identical to the one it
// replaces -- the encoding is deterministic -- so the file cannot say which
// happened.
var segsCarried atomic.Int64

// SegsCarriedForTest reads and clears segsCarried.
func SegsCarriedForTest() int64 { return segsCarried.Swap(0) }

// mergeSegmentsWithDelta is the compacted content of every table: its segment
// rows with the log's removals dropped and its puts substituted, plus the rows
// the log added, all in rowid order.
//
// Each segment goes to w as soon as it is built, and the returned tables carry
// only their metadata: the compaction holds one segment's rows at a time, not
// the database.
func mergeSegmentsWithDelta(f *SegmentFile, st *segDeltaState, w *segFileWriter) ([]ConvertedTable, error) {
	var out []ConvertedTable
	for ti, t := range f.Tables() {
		segs, serr := t.openSegments()
		if serr != nil {
			return nil, serr
		}
		ct := ConvertedTable{Name: t.Name, SQL: t.SQL, Cols: t.Cols, IPK: t.IPK, Rank: t.Rank, Rowid: t.Rowid, Root: t.Root}
		colInfos := make([]columnInfo, len(ct.Cols))
		for i, n := range ct.Cols {
			colInfos[i].Name = n
		}
		dead := st.dead[ti]
		deadIDs := make([]int64, 0, len(dead))
		for rowid := range dead {
			deadIDs = append(deadIDs, rowid)
		}
		slices.Sort(deadIDs)
		// pending is the run of rows to re-encode, cut into segments as it fills
		// (segCutter) -- so a table is never held, only its next segment -- and
		// flushed whenever a segment is carried over whole, and at the end.
		cut := &segCutter{cols: colInfos, what: t.Name, emit: func(raw []byte) error { return w.addSegment(ti, raw) }}
		var emitErr error
		flush := func() error {
			if err := cut.flush(); err != nil {
				return fmt.Errorf("engine: compaction: %w", err)
			}
			return nil
		}
		emit := func(rowid uint64, vals []Value) {
			if emitErr == nil {
				emitErr = cut.add(rowid, vals)
			}
		}
		dRows, dVals := st.rowsFor(ti), st.live[ti]
		di := 0
		for k, sg := range segs {
			nCols := len(sg.cols)
			if sg.nRows > 0 {
				lo, hi := int64(sg.Rowid(0)), int64(sg.Rowid(sg.nRows-1))
				for di < len(dRows) && dRows[di].rowid < lo {
					emit(uint64(dRows[di].rowid), dVals.decode(dRows[di].ref, nil, allColumns))
					di++
				}
				// A SEGMENT NO LOG RECORD TOUCHES IS CARRIED OVER AS ITS BYTES.
				// Re-encoding it would produce the same rows, and it was most of
				// what a compaction cost: an append-only load leaves every segment
				// but the last untouched, and rebuilding them all made each
				// compaction O(table): 31% of a sustained load of 20,000-row
				// transactions, whose commits compact every other time, and most
				// of a bulk UPDATE's.
				//
				// Untouched means no put and no removal in [lo, hi]; the segments
				// partition the rowid range in order, so a put outside every
				// segment lands in pending between them. Two more conditions:
				// its column count is the table's (a segment is rebuilt against
				// the current column list), and it is full or nothing follows it
				// -- a short segment with rows after it is merged into them, so
				// appends fill the tail segment instead of leaving one short
				// segment per compaction.
				hitDead := func() bool {
					j, _ := slices.BinarySearch(deadIDs, lo)
					return j < len(deadIDs) && deadIDs[j] <= hi
				}
				touched := (di < len(dRows) && dRows[di].rowid <= hi) || hitDead()
				if !touched && nCols == len(t.Cols) && (segmentFull(sg.nRows, t.segs[k]) || di == len(dRows)) {
					if err := flush(); err != nil {
						return nil, err
					}
					// Written straight from the mapping, which stays open until
					// the new file is finished (CompactSegmentFile).
					if err := w.addSegment(ti, t.segs[k]); err != nil {
						return nil, err
					}
					segsCarried.Add(1)
					continue
				}
			}
			for i := 0; i < sg.nRows; i++ {
				rowid := int64(sg.Rowid(i))
				for di < len(dRows) && dRows[di].rowid < rowid {
					emit(uint64(dRows[di].rowid), dVals.decode(dRows[di].ref, nil, allColumns))
					di++
				}
				if di < len(dRows) && dRows[di].rowid == rowid {
					emit(uint64(rowid), dVals.decode(dRows[di].ref, nil, allColumns))
					di++
					continue
				}
				if dead[rowid] {
					continue
				}
				w := sg.Width(i)
				if w > nCols {
					w = nCols
				}
				row := make([]Value, w)
				for c := 0; c < w; c++ {
					row[c] = sg.Value(c, i)
				}
				emit(uint64(rowid), row)
			}
		}
		for ; di < len(dRows); di++ {
			emit(uint64(dRows[di].rowid), dVals.decode(dRows[di].ref, nil, allColumns))
		}
		if emitErr != nil {
			return nil, emitErr
		}
		if err := flush(); err != nil {
			return nil, err
		}
		out = append(out, ct)
	}
	// Table order is the input file's, unchanged: WriteSegmentFile writes the
	// slice it is given in order, so a compacted file's table INDEXES are the
	// same as the file it replaces. A delta numbers its records by that index,
	// so reordering here would silently repoint every future record.
	return out, nil
}

// syncSegFile fsyncs a freshly written segment file, so the rename that follows
// publishes bytes that are actually on the device. A variable, so a test can
// hold it.
var syncSegFile = fsyncSegFile

func fsyncSegFile(path string) error {
	// Opened for writing: Windows' FlushFileBuffers refuses a read-only handle.
	fh, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	if serr := fh.Sync(); serr != nil {
		fh.Close()
		return serr
	}
	return fh.Close()
}

// syncDir fsyncs the directory containing path so a create or rename of its
// entry is itself durable (syncDirStrict): a caller that must not go on
// without the entry durable checks its error. A variable, so a test can hold
// or fail it.
var syncDir = syncDirStrict

func fsyncDirBestEffort(path string) error {
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return nil
	}
	defer d.Close()
	d.Sync() // best-effort, as above
	return nil
}
