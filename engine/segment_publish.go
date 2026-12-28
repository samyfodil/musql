package engine

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math/rand/v2"
	"os"
	"runtime"
	"sync"
	"time"

	"github.com/samyfodil/musql/internal/filelock"
	"github.com/samyfodil/musql/internal/fsio"
	"github.com/samyfodil/musql/internal/fsstamp"
	"github.com/samyfodil/musql/internal/mmapfile"
)

// THE PUBLICATION, from segment file version 10: what C's wal-index header is
// to its WAL. A commit appends its batch to the delta, syncs it, and only then
// stores the new end in a two-slot record in the lock file (seq and checksum
// per slot); readers replay the delta only to that end. Invariants, which
// every change here is checked against:
//
//  1. An acknowledged commit is never discarded: nothing truncates, replaces,
//     zeroes or overwrites a delta at or before a published end of its file.
//  2. Nothing past the published end is served while the lifetime (segLiveByte)
//     is live; the lifetime-end recovery serves it, synced first, never fenced.
//  3. A failed commit's batch is never served: zeroed, or its record fenced
//     and synced, naming the batch by the checksum it ends with. The next
//     commit zeroes that batch and stores its record unfenced, the lock file
//     synced, before it writes: no lock file a power loss leaves fences it,
//     and a stale copy of one only when its batch is byte for byte the fenced
//     one; a sync that fails stores the fence back for the commit after. A
//     replacement zeroes what lies past the published end before it publishes
//     "unknown" (end -1), which the recovery after it replays whole. A
//     replacement whose rename landed is the state, whatever fails after it.
//  4. Readers never fail a commit that appends nor make it wait beyond a brief
//     hold: they read the record without a lock, twice until both reads agree
//     (C's walIndexTryHdr). Only the writer byte and a locking_mode=exclusive
//     SHARED holder make such a commit wait its busy timeout, and both before
//     it writes. A commit that rewrites the file (DDL, a bulk load past the
//     compaction threshold, max_size) renames under the pin, which a reader
//     holds while it reads the files: a session's open or refresh for that
//     read, CommitState for its caller's fn, PinCommittedFiles for its opens
//     (on Windows, its copies). The rewrite waits for the pin up to the larger
//     of its busy timeout and BusyTimeout, and past that fails with BUSY
//     before it renames.
//  5. Nothing a commit waits for after its fsync can be held for long: its
//     store's only rivals are kept out by the writer and commit bytes.
//  6. A delta naming another file is discarded only when provably older (its
//     header's counter below the file's: every replacement gives its file a
//     counter past the log it absorbs); any other is errDeltaNotForThisFile.
//  7. No write lands in place in a delta another connection may have mapped.
//  8. A record is used only when it describes the files; otherwise the reader
//     recovers under the writer byte. No view is caught up across generations.

// segPubVersion is the first segment file version under this protocol. A file
// before it is written as before: every build that can open it holds the
// state byte across a commit's fsync, and readers replay the whole log.
const segPubVersion = 10

// The lock file's bytes under the publication: 0 the pin (shared while a
// reader reads the files, exclusive to replace them), 1 the writer byte (a
// commit's append to its publication, a BEGIN IMMEDIATE to its end), and:
const (
	// segPubByte is held shared by a locking_mode=exclusive connection, as C's
	// SHARED, and exclusive for a moment by a writer checking for one and
	// storing the record. Readers never take it.
	segPubByte = 2
	// segLiveByte is held shared by every session for its lifetime; whoever
	// takes it exclusive is alone, and recovers as walIndexRecover does after
	// C's DMS lock.
	segLiveByte = 3
	// segCommitByte is exclusive from a commit's check of the publication to
	// its store; a locking-mode holder takes it shared before the publication
	// byte, so it waits for a commit past its check rather than failing it
	// after its sync, as C grants no SHARED inside a writer's EXCLUSIVE.
	segCommitByte = 4
)

const (
	pubMagic    = "MQPB"
	pubSlotOff  = changeWordOff + 64
	pubSlotSize = 72
)

// pubRecord is a published state: the segment file it pairs with (base), and
// how far into the delta a reader may replay (end, where the chain's checksum
// is cksum and the pair is at endCtr/endPages). end 0 is the segment file
// alone; end -1 is a replacement in progress, which a reader recovers from.
// gen changes whenever the files are replaced. fenced is stored by a commit
// that failed after its write and could not zero its batch, and fence is the
// checksum that batch ends with (0 when its write failed before it was
// whole): the lifetime-end recovery does not extend a fenced record past that
// batch, and the next commit takes the fence back before it writes over it
// (clearFence).
type pubRecord struct {
	seq, gen           uint64
	end                int64
	cksum              uint64
	endCtr, endPages   uint32
	baseCtr, basePages uint32
	fenced             bool
	fence              uint64
}

// pubBufs holds the buffers a record is read and written through, which
// escape to the file calls: a commit reads and stores the record several
// times. A read takes two copies of both slots.
var pubBufs = sync.Pool{New: func() any { return new([4 * pubSlotSize]byte) }}

func (r *pubRecord) encode(b []byte) {
	copy(b, pubMagic)
	clear(b[4:8])
	clear(b[64:68])
	if r.fenced {
		b[4] = 1
	}
	binary.LittleEndian.PutUint64(b[8:], r.seq)
	binary.LittleEndian.PutUint64(b[16:], r.gen)
	binary.LittleEndian.PutUint64(b[24:], uint64(r.end))
	binary.LittleEndian.PutUint64(b[32:], r.cksum)
	binary.LittleEndian.PutUint32(b[40:], r.endCtr)
	binary.LittleEndian.PutUint32(b[44:], r.endPages)
	binary.LittleEndian.PutUint32(b[48:], r.baseCtr)
	binary.LittleEndian.PutUint32(b[52:], r.basePages)
	binary.LittleEndian.PutUint64(b[56:], r.fence)
	binary.LittleEndian.PutUint32(b[68:], crc32.Checksum(b[:68], crc32.MakeTable(crc32.Castagnoli)))
}

func decodePub(b []byte) (pubRecord, bool) {
	if len(b) < pubSlotSize || string(b[:4]) != pubMagic ||
		binary.LittleEndian.Uint32(b[68:]) != crc32.Checksum(b[:68], crc32.MakeTable(crc32.Castagnoli)) {
		return pubRecord{}, false
	}
	r := pubRecord{
		seq:       binary.LittleEndian.Uint64(b[8:]),
		gen:       binary.LittleEndian.Uint64(b[16:]),
		end:       int64(binary.LittleEndian.Uint64(b[24:])),
		cksum:     binary.LittleEndian.Uint64(b[32:]),
		endCtr:    binary.LittleEndian.Uint32(b[40:]),
		endPages:  binary.LittleEndian.Uint32(b[44:]),
		baseCtr:   binary.LittleEndian.Uint32(b[48:]),
		basePages: binary.LittleEndian.Uint32(b[52:]),
		fenced:    b[4]&1 != 0,
		fence:     binary.LittleEndian.Uint64(b[56:]),
	}
	if r.seq == 0 || r.end < -1 {
		return pubRecord{}, false
	}
	return r, true
}

// readPub is the newest slot that decodes. It takes no lock: both slots are
// read twice until the two reads agree, as walIndexTryHdr compares its two
// header copies, so a read that overlaps a store is taken again. A store torn
// by a crash, or one stalled across both reads, fails its checksum and leaves
// the other slot: the publication before that store.
func readPub(f *os.File) (pubRecord, bool) {
	return readPubAs(f, false)
}

// readPubAs is readPub, reading once when held: the caller holds the
// publication byte exclusive, so no store overlaps the read.
func readPubAs(f *os.File, held bool) (pubRecord, bool) {
	b := pubBufs.Get().(*[4 * pubSlotSize]byte)
	defer pubBufs.Put(b)
	one, two := b[:2*pubSlotSize], b[2*pubSlotSize:]
	var n int
	var start time.Time
	for i := 0; ; i++ {
		n, _ = fsio.ReadAt(f, one, pubSlotOff)
		if held {
			break
		}
		m, _ := fsio.ReadAt(f, two, pubSlotOff)
		if n == m && string(one[:n]) == string(two[:m]) {
			break
		}
		// A store is a single write of one slot, under the writer byte, so
		// reads disagree only for a moment; a file that never reads the same
		// twice is answered from the last read after BusyTimeout.
		if i < 16 {
			runtime.Gosched()
			continue
		}
		if start.IsZero() {
			start = time.Now()
		} else if time.Since(start) > BusyTimeout {
			break
		}
		time.Sleep(50 * time.Microsecond)
	}
	var best pubRecord
	ok := false
	for i := 0; (i+1)*pubSlotSize <= n; i++ {
		if r, rok := decodePub(one[i*pubSlotSize:]); rok && (!ok || r.seq > best.seq) {
			best, ok = r, true
		}
	}
	return best, ok
}

// writePubHookForTest, when set, can fail a store before it is written.
var writePubHookForTest func(r pubRecord) error

// writePub stores r over the older slot. The caller holds the publication
// byte exclusive and the writer byte, so nothing else stores meanwhile.
func writePub(f *os.File, r pubRecord) error {
	if writePubHookForTest != nil {
		if err := writePubHookForTest(r); err != nil {
			return err
		}
	}
	cur, ok := readPubAs(f, true)
	r.seq = 1
	if ok {
		r.seq = cur.seq + 1
	}
	b := pubBufs.Get().(*[4 * pubSlotSize]byte)
	defer pubBufs.Put(b)
	r.encode(b[:pubSlotSize])
	_, err := fsio.WriteAt(f, b[:pubSlotSize], pubSlotOff+int64(r.seq%2)*pubSlotSize)
	return err
}

// pubStore publishes r, holding the publication byte only for the store.
func pubStore(lf *os.File, r pubRecord, wait time.Duration) error {
	return pubStoreAs(lf, r, wait, false)
}

// errPubHoldLost says a store through a descriptor holding the publication
// byte shared could not take that hold back after it.
var errPubHoldLost = errors.New("engine: segment publication hold not retaken")

// pubStoreAs is pubStore through a descriptor that, when shared, holds the
// publication byte shared for locking_mode=exclusive: the store converts that
// hold and gives it back as it was. The caller holds the writer byte, which
// every exclusive taker of the publication byte holds too, so nothing takes it
// in between.
func pubStoreAs(lf *os.File, r pubRecord, wait time.Duration, shared bool) error {
	if err := acquireLock(lf, segPubByte, 1, true, wait); err != nil {
		return segmentLockBusy(err, "publication")
	}
	err := writePub(lf, r)
	releaseLock(lf, segPubByte, 1)
	if shared {
		if lerr := acquireLock(lf, segPubByte, 1, false, wait); lerr != nil {
			return errors.Join(err, fmt.Errorf("%w: %w", errPubHoldLost, lerr))
		}
	}
	return err
}

// lockPubShared takes lf's publication byte shared, as locking_mode=exclusive
// holds it, once no commit is between its check of the publication and its
// own store (segCommitByte).
func lockPubShared(lf *os.File, wait time.Duration) error {
	if err := acquireLock(lf, segCommitByte, 1, false, wait); err != nil {
		return err
	}
	defer releaseLock(lf, segCommitByte, 1)
	return acquireLock(lf, segPubByte, 1, false, wait)
}

// pubLoad reads the record. It takes no lock (readPub), so a reader never
// holds anything a commit waits for.
func pubLoad(lf *os.File) deltaLimit {
	r, ok := readPub(lf)
	return deltaLimit{rec: r, ok: ok}
}

// pubLoadAs is pubLoad holding the publication byte exclusive when excl: a
// writer's check, before it writes, that no connection holds it shared for
// locking_mode=exclusive. wait bounds the wait for such a holder.
func pubLoadAs(lf *os.File, excl bool, wait time.Duration) (deltaLimit, error) {
	if !excl {
		return pubLoad(lf), nil
	}
	if err := acquireLock(lf, segPubByte, 1, true, wait); err != nil {
		return deltaLimit{}, segmentLockBusy(err, "write")
	}
	r, ok := readPubAs(lf, true)
	releaseLock(lf, segPubByte, 1)
	return deltaLimit{rec: r, ok: ok}, nil
}

// errPubRecover says a record does not describe the files a reader found. It
// never reaches a caller: the reader recovers and reads again.
var errPubRecover = errors.New("engine: segment publication does not describe the files")

// deltaLimit is how far a reader may replay a delta: the published end, for a
// file at segPubVersion or later.
type deltaLimit struct {
	rec pubRecord
	ok  bool
}

// cut is the part of data a reader of f may replay: all of it before
// segPubVersion, the published bytes from it.
func (lim deltaLimit) cut(f *SegmentFile, data []byte) ([]byte, error) {
	if f.version < segPubVersion {
		return data, nil
	}
	r := lim.rec
	if !lim.ok || r.end < 0 || r.baseCtr != f.srcChangeCounter || r.basePages != f.srcPageCount {
		return nil, errPubRecover
	}
	if r.end == 0 {
		if r.endCtr != r.baseCtr || r.endPages != r.basePages {
			return nil, errPubRecover
		}
		// The header alone, when it is this file's, so the log's version is
		// known; a stale log is nothing, and any other is refused.
		if _, ok := deltaHeaderFor(data, r.baseCtr, r.basePages); ok {
			return data[:segDeltaHdrSize], nil
		}
		return nil, staleDelta(data, r.baseCtr, r.basePages)
	}
	if r.end < segDeltaHdrSize || int64(len(data)) < r.end {
		return nil, errPubRecover
	}
	return data[:r.end], nil
}

// deltaHeaderFor is the version of the delta header that b starts with, when
// it is whole and names the segment file of baseCtr and basePages.
func deltaHeaderFor(b []byte, baseCtr, basePages uint32) (uint32, bool) {
	version, ctr, pages, ok := deltaHeader(b)
	if !ok || ctr != baseCtr || pages != basePages {
		return 0, false
	}
	return version, true
}

// deltaHeader is the version of the whole delta header b starts with, and the
// segment file it names.
func deltaHeader(b []byte) (version, ctr, pages uint32, ok bool) {
	if len(b) < segDeltaHdrSize || string(b[:4]) != segDeltaMagic {
		return 0, 0, 0, false
	}
	version = binary.LittleEndian.Uint32(b[4:])
	if version < 1 || version > segDeltaVersion ||
		binary.LittleEndian.Uint64(b[24:]) != segDeltaChecksum(version, b[:24], 0) {
		return 0, 0, 0, false
	}
	return version, binary.LittleEndian.Uint32(b[8:]), binary.LittleEndian.Uint32(b[12:]), true
}

// staleDelta checks b, the start of a delta that is not the log of the segment
// file of ctr and pages, and returns nil when the file may stand alone: b is
// no whole header, so no commit can have published a batch in it, or it names
// an older file, which a replacement absorbed -- a compaction gives its file
// the log's end counter, a rewrite one past it and an install one past the
// state it replaces. A delta naming any other file may hold commits this file
// lacks (an older file put back, or a rename that did not reach the disk) and
// is errDeltaNotForThisFile: it is never served beside this file nor
// replaced.
func staleDelta(b []byte, ctr, pages uint32) error {
	_, dctr, dpages, ok := deltaHeader(b)
	if !ok || dctr < ctr {
		return nil
	}
	return fmt.Errorf("%w (delta was built for counter %d pages %d; this file is counter %d pages %d)",
		errDeltaNotForThisFile, dctr, dpages, ctr, pages)
}

// check confirms a replay of cut's bytes ended where the record says.
func (lim deltaLimit) check(f *SegmentFile, st *segDeltaState) error {
	if f.version < segPubVersion || lim.rec.end == 0 {
		return nil
	}
	r := lim.rec
	if st.bytes != r.end || st.cksum != r.cksum || st.endCtr != r.endCtr || st.endPages != r.endPages {
		return errPubRecover
	}
	return nil
}

// replayPublished replays data as far as lim lets a reader of f.
func replayPublished(f *SegmentFile, data []byte, lim deltaLimit, base func(ti int, rowid int64) ([]Value, bool)) (*segDeltaState, error) {
	data, err := lim.cut(f, data)
	if err != nil {
		return nil, err
	}
	st, err := replaySegDelta(data, f.srcChangeCounter, f.srcPageCount, base)
	if err != nil {
		return nil, err
	}
	if err := lim.check(f, st); err != nil {
		return nil, err
	}
	if err := f.fixLegacyConcatDelta(st); err != nil {
		return nil, err
	}
	return st, nil
}

// segHead is a segment file's version and identity, read from its header.
func segHead(segPath string) (version, ctr, pages uint32, err error) {
	f, err := os.Open(segPath)
	if err != nil {
		return 0, 0, 0, err
	}
	defer f.Close()
	var b [24]byte
	if n, _ := fsio.ReadAt(f, b[:], 0); n < len(b) || string(b[:4]) != segFileMagic {
		return 0, 0, 0, errors.New("segment file: not a segment file")
	}
	return binary.LittleEndian.Uint32(b[4:]), binary.LittleEndian.Uint32(b[16:]), binary.LittleEndian.Uint32(b[20:]), nil
}

// pubRecover publishes what the files hold, as walIndexRecover rebuilds the
// wal-index from the WAL. The caller holds the writer byte on lf, so no commit
// or replacement runs meanwhile; shared says lf holds the publication byte
// shared too (pubStoreAs), and wait bounds the store's wait for that byte.
//
// A record that describes the files is kept, unless extend: then the
// checksum-valid batches past it are served too, which is right only once the
// publication's lifetime has ended (segLiveByte). Bytes served for the first
// time are synced first, and the directory with them, since the writer may
// have died before its own sync; a failed sync is reported and serves
// nothing.
//
// A delta that names an older segment file is no log of this one: a
// replacement renamed a file holding every row over the one it named, and
// stopped before it published that file or removed the delta. The file alone
// is the state, as a reader with nothing published past the file ignores such
// a delta (cut), and as C ignores WAL frames whose salts are not the header's.
// The next commit replaces it rather than writing into it (appendPublished).
// A delta naming any other file is refused (staleDelta).
func pubRecover(segPath string, lf *os.File, extend bool, wait time.Duration, shared bool) error {
	version, baseCtr, basePages, err := segHead(segPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if version < segPubVersion {
		return nil
	}
	// First, whatever the record says: after a power loss it may be any older one.
	if swapUnfinished(segPath, baseCtr, basePages) {
		if err := finishSwap(segPath); err != nil {
			return err
		}
		if _, baseCtr, basePages, err = segHead(segPath); err != nil {
			return err
		}
	}
	cur, curOK := readPub(lf)
	valid := curOK && cur.end >= 0 && cur.baseCtr == baseCtr && cur.basePages == basePages
	dpath := segDeltaPath(segPath)
	if valid && cur.end > 0 {
		valid = pubEndsAt(dpath, cur)
	}
	if valid && cur.end == 0 {
		valid = cur.endCtr == baseCtr && cur.endPages == basePages
	}
	if valid && (!extend || !pubMorePast(dpath, cur) || cur.fenced && pubFencedPast(dpath, cur)) {
		return nil
	}
	m, data, err := mapSegDelta(dpath)
	if err != nil {
		return err
	}
	if m != nil {
		defer m.Close()
	}
	st, err := replaySegDelta(data, baseCtr, basePages, nil)
	if errors.Is(err, errDeltaNotForThisFile) {
		if err = staleDelta(data, baseCtr, basePages); err != nil {
			return err
		}
		st, err = replaySegDelta(nil, baseCtr, basePages, nil)
	}
	if err != nil {
		if valid {
			return nil // nothing to extend by: the publication stands
		}
		return err
	}
	r := pubRecord{gen: cur.gen, endCtr: st.endCtr, endPages: st.endPages, baseCtr: baseCtr, basePages: basePages}
	if !valid {
		r.gen = cur.gen + 1
		if !curOK {
			r.gen = rand.Uint64()
		}
	}
	if st.version != 0 && st.batches > 0 {
		r.end, r.cksum = st.bytes, st.cksum
	}
	if valid && r.end <= cur.end {
		return nil
	}
	if r.end > 0 {
		if err := syncDeltaPath(dpath); err != nil {
			return err
		}
		if err := recoverSyncDir(segPath); err != nil {
			return err
		}
	}
	done, err := segChangeBeginOn(segPath, lf)
	if err != nil {
		return err
	}
	defer done()
	return pubStoreAs(lf, r, wait, shared)
}

// recoverSyncDir is syncDirStrict, a variable so a test can fail it.
var recoverSyncDir = syncDirStrict

// pubEndsAt reports whether r's checksum is stored where r ends: the trailer
// of the batch r published.
func pubEndsAt(dpath string, r pubRecord) bool {
	f, err := os.Open(dpath)
	if err != nil {
		return false
	}
	defer f.Close()
	var b [16]byte
	if n, _ := fsio.ReadAt(f, b[:], r.end-16); n < 16 {
		return false
	}
	return binary.LittleEndian.Uint32(b[:]) == r.endCtr && binary.LittleEndian.Uint32(b[4:]) == r.endPages &&
		binary.LittleEndian.Uint64(b[8:]) == r.cksum
}

// pubMorePast reports whether the delta has bytes where a batch past r would
// begin: a length word that is not zero.
func pubMorePast(dpath string, r pubRecord) bool {
	f, err := os.Open(dpath)
	if err != nil {
		return false
	}
	defer f.Close()
	at := r.end
	if at == 0 {
		at = segDeltaHdrSize
	}
	var b [8]byte
	n, _ := fsio.ReadAt(f, b[:], at)
	return n > 0 && binary.LittleEndian.Uint64(b[:]) != 0
}

// pubFencedPast reports whether the batch past fenced record r is the one it
// fences: it ends with r.fence, or r names none. Any other batch there was
// written after the fence was taken back, by a commit whose unfenced record a
// power loss or a stale copy of the lock file lost.
func pubFencedPast(dpath string, r pubRecord) bool {
	if r.fence == 0 {
		return true
	}
	f, err := os.Open(dpath)
	if err != nil {
		return true
	}
	defer f.Close()
	var v [4]byte
	if n, _ := fsio.ReadAt(f, v[:], 4); n < 4 {
		return true
	}
	at := max(r.end, segDeltaHdrSize)
	width := segDeltaLenWidth(binary.LittleEndian.Uint32(v[:]))
	var b [8]byte
	if n, _ := fsio.ReadAt(f, b[:width], at); int64(n) < width {
		return true
	}
	n := int64(binary.LittleEndian.Uint64(b[:]))
	if n < 0 {
		return true
	}
	if k, _ := fsio.ReadAt(f, b[:], at+width+n+8); k < 8 {
		return true
	}
	return binary.LittleEndian.Uint64(b[:]) == r.fence
}

// clearFence takes back the fence of r, the publication a commit is about to
// write past: the fenced batch is zeroed and synced, and r stored unfenced in
// both slots with the lock file synced. Otherwise a power loss could leave
// the lock file at the fenced record -- a commit's store is never synced --
// and the recovery would stop at the batch acknowledged there, when it is
// the fenced one again (an identical retry).
//
// When the sync fails, the disk may hold the fence still, so it is stored
// back: the next commit then finds it and takes it back again, synced,
// rather than writing past a fence only the page cache has lost.
func clearFence(segPath string, lf *os.File, r pubRecord) error {
	if err := zeroPastPublished(segPath, r); err != nil {
		return err
	}
	taken := r
	taken.fenced, taken.fence = false, 0
	// The fence goes back whenever a store or the sync fails: the disk, or
	// the one slot already stored, may hold it still.
	restore := func() {
		if pubStore(lf, r, BusyTimeout) == nil {
			syncFence(segPath, lf)
		}
	}
	for range 2 {
		if err := pubStore(lf, taken, BusyTimeout); err != nil {
			restore()
			return err
		}
	}
	if err := syncLockFile(lf); err != nil {
		restore()
		return err
	}
	return nil
}

// ofFileStamp is fsstamp.OfFile, a variable so a test can take the path a
// platform without descriptor stamps (the BSDs) takes.
var ofFileStamp = fsstamp.OfFile

// heldStillLinked reports whether f, the delta held open, is still the file
// the path names: by its link count where the platform stamps a descriptor,
// else by comparing it with a stat of the path.
func heldStillLinked(f *os.File, path string) bool {
	if _, _, linked, ok := ofFileStamp(f.Fd()); ok {
		return linked
	}
	pi, err := os.Stat(path)
	if err != nil {
		return false
	}
	fi, err := f.Stat()
	return err == nil && os.SameFile(pi, fi)
}

// syncLockFile makes the lock file's record durable; a variable so a test can
// see what a power loss would leave.
var syncLockFile = func(f *os.File) error { return fsyncFile(f, false) }

// syncFence makes a stored fence durable: the lock file, and its directory
// entry, which a creator that died or failed its directory sync may have left
// unsynced -- a power loss dropping the lock file would drop the fence.
func syncFence(segPath string, lf *os.File) {
	if syncLockFile(lf) == nil {
		syncLockDir(segPath)
	}
}

// syncDeltaPath fsyncs the delta at dpath through datasyncDelta.
func syncDeltaPath(dpath string) error {
	f, err := os.OpenFile(dpath, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	return datasyncDelta(f)
}

// joinLive takes lf's share of the publication's lifetime. When nobody else
// holds one, the lifetime ended with the last connection and the files are
// recovered first (pubRecover, extending). The recovery takes the writer byte
// without waiting: anyone holding it is alive, whatever the live byte said.
func joinLive(segPath string, lf *os.File, wait time.Duration) error {
	if ok, err := filelock.LockRange(lf, segLiveByte, 1, true); err != nil {
		return err
	} else if ok {
		var rerr error
		// A file before the publication has nothing to recover, and an older
		// build's writer is not held off even for a try; a missing or
		// unreadable file is the reader's own error to find.
		if v, _, _, herr := segHead(segPath); herr == nil && v >= segPubVersion {
			if wok, werr := filelock.LockRange(lf, segReservedByte, 1, true); werr != nil {
				rerr = werr
			} else if wok {
				rerr = pubRecover(segPath, lf, true, wait, false)
				releaseLock(lf, segReservedByte, 1)
			}
		}
		releaseLock(lf, segLiveByte, 1)
		if rerr != nil {
			return rerr
		}
	}
	if err := acquireLock(lf, segLiveByte, 1, false, wait); err != nil {
		return segmentLockBusy(err, "read")
	}
	return nil
}

// recoverUnderWriter is a reader's fallback for a record that does not
// describe the files: it waits for the writer byte -- holding nothing else,
// so it waits for no one who waits for it -- and recovers under it.
func recoverUnderWriter(segPath string, lf *os.File, wait time.Duration) error {
	if err := acquireLock(lf, segReservedByte, 1, true, wait); err != nil {
		return segmentLockBusy(err, "read")
	}
	defer releaseLock(lf, segReservedByte, 1)
	return pubRecover(segPath, lf, false, wait, false)
}

// pubReplace runs install, which replaces segPath's files, so that a crash
// anywhere inside it leaves a record no reader uses: it publishes a new
// generation as unknown first, and the files' state after. The caller owns
// the files: it holds the pin and writer bytes exclusive.
func pubReplace(segPath string, lf *os.File, install func() error) error {
	if _, err := pubReplaceBegin(segPath, lf); err != nil {
		return err
	}
	if err := install(); err != nil {
		// What install left is recovered at the next read, under the writer
		// byte; a failure before it changed anything recovers the old state.
		return err
	}
	return pubRecover(segPath, lf, false, BusyTimeout, false)
}

// pubReplaceBegin publishes a new generation as unknown, for a replacement
// about to begin, and returns it.
//
// What lies past the published end is zeroed first, or the replacement does
// not begin: under the writer byte nothing there is published -- a failed
// commit's batch, fenced or not, or a dead writer's -- and should the
// replacement stop before installing anything, the recovery after it has no
// publication to stop at and replays the whole log while connections are
// live. The zeros end it at the published end.
func pubReplaceBegin(segPath string, lf *os.File) (uint64, error) {
	cur, ok := readPub(lf)
	gen := rand.Uint64()
	if ok {
		gen = cur.gen + 1
	}
	if ok && cur.end >= 0 {
		if err := zeroPastPublished(segPath, cur); err != nil {
			return 0, err
		}
	}
	return gen, pubStore(lf, pubRecord{gen: gen, end: -1}, BusyTimeout)
}

// zeroPastPublished zeroes and syncs the first word past r's end, when r
// describes the files and a batch begins there.
func zeroPastPublished(segPath string, r pubRecord) error {
	if _, ctr, pages, err := segHead(segPath); err != nil || ctr != r.baseCtr || pages != r.basePages {
		return nil // no publication of this file: the recovery has no end to keep
	}
	dpath := segDeltaPath(segPath)
	f, err := os.OpenFile(dpath, os.O_RDWR, 0)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer f.Close()
	// Another file's log is no part of the state (pubRecover), and is never
	// written into: another connection may still be reading it.
	var hdr [segDeltaHdrSize]byte
	if n, _ := fsio.ReadAt(f, hdr[:], 0); n < len(hdr) {
		return nil
	}
	if _, ok := deltaHeaderFor(hdr[:], r.baseCtr, r.basePages); !ok {
		return nil
	}
	at := r.end
	if at == 0 {
		at = segDeltaHdrSize
	} else if !pubEndsAt(dpath, r) {
		return nil
	}
	var word [8]byte
	fsio.ReadAt(f, word[:], at) // a short read is the log's end: zeros
	if word == [8]byte{} {
		return nil
	}
	clear(word[:])
	if _, err := fsio.WriteAt(f, word[:], at); err != nil {
		return err
	}
	return datasyncDelta(f)
}

// pubReplaceAlone is pubReplace for an install that renames a segment file
// into place which stands alone -- a compaction's or a rewrite's, holding
// every row -- with the old delta still beside it: the file is published by
// itself, so readers go on before the caller removes that delta, which names
// the old file and so is never replayed with the new one (cut). A recovery
// would refuse the pair instead, as it refuses one a crash left.
func pubReplaceAlone(segPath string, lf *os.File, install func() error) error {
	gen, err := pubReplaceBegin(segPath, lf)
	if err != nil {
		return err
	}
	if err := install(); err != nil {
		return err
	}
	_, ctr, pages, err := segHead(segPath)
	if err != nil {
		return err
	}
	return pubStore(lf, pubRecord{gen: gen, endCtr: ctr, endPages: pages, baseCtr: ctr, basePages: pages}, BusyTimeout)
}

// pubReplaceWith is pubReplace for an install that knows the state it leaves:
// r, but for its generation.
func pubReplaceWith(segPath string, lf *os.File, r pubRecord, install func() error) error {
	gen, err := pubReplaceBegin(segPath, lf)
	if err != nil {
		return err
	}
	if err := install(); err != nil {
		return err
	}
	r.gen = gen
	return pubStore(lf, r, BusyTimeout)
}

// heldPub runs fn with the publication, for a caller holding lf's writer
// byte, recovering the record once when it does not describe the files.
func heldPub(segPath string, lf *os.File, fn func(lim deltaLimit) error) error {
	return heldPubAs(segPath, lf, false, BusyTimeout, fn)
}

// heldPubAs is heldPub reading the record as pubLoadAs does.
func heldPubAs(segPath string, lf *os.File, excl bool, wait time.Duration, fn func(lim deltaLimit) error) error {
	for attempt := 0; ; attempt++ {
		lim, err := pubLoadAs(lf, excl, wait)
		if err == nil {
			err = fn(lim)
		}
		if attempt > 0 || !errors.Is(err, errPubRecover) {
			return err
		}
		if rerr := pubRecover(segPath, lf, false, wait, false); rerr != nil {
			return rerr
		}
	}
}

// withPubLimit is heldPub for a caller holding the writer byte on a lock file
// of its own.
func withPubLimit(segPath string, fn func(lim deltaLimit) error) error {
	lf, err := openSegmentLockFile(segPath)
	if err != nil {
		return err
	}
	defer lf.Close()
	return heldPub(segPath, lf, fn)
}

// pubLimitOf is the publication for a caller that takes no lock and cannot
// recover: one reading what its own session committed. A missing lock file
// is no record.
func pubLimitOf(segPath string) (deltaLimit, error) {
	lf, err := os.OpenFile(segPath+segmentLockSuffix, os.O_RDWR, 0)
	if err != nil {
		if os.IsNotExist(err) {
			return deltaLimit{}, nil
		}
		return deltaLimit{}, err
	}
	defer lf.Close()
	return pubLoad(lf), nil
}

// viewIs reports whether lim publishes exactly the state this session's rows
// are at.
func (n *Session) viewIs(lim deltaLimit) bool {
	r, v := lim.rec, n.viewPub
	return lim.ok && r.gen == v.gen && r.end == v.end && r.cksum == v.cksum &&
		r.baseCtr == v.baseCtr && r.basePages == v.basePages
}

// renameOverStaleDelta puts a fresh delta for the segment file of ctr and
// pages over a stale one; a variable so a test can refuse it as a handle held
// open elsewhere does on Windows.
var renameOverStaleDelta = func(segPath string, ctr, pages uint32) error {
	return writeDeltaTail(segPath, ctr, pages, 0)
}

// staleDeltaWritable reports whether a stale delta whose replacement failed
// with err may be written in place instead: the rename was refused only
// because a handle elsewhere holds it open, on a platform where no delta is
// mapped (mmapfile reads a copy), so no reader's view lives in its bytes. A
// reader of it reads the header and finds the file alone, either header.
// Without it a commit would fail for as long as that handle stays open. A
// variable so a test can take it where deltas are mapped.
var staleDeltaWritable = func(err error) bool {
	return !mmapfile.CanMapAt && fsio.HeldOpen(err)
}

// CommitSyncHookForTest, when set, is called by a commit under the
// publication once its batch is written and before its fsync, with the writer
// byte held: a test outside this package holds a commit there.
var CommitSyncHookForTest func()

// appendPublished is appendSegmentDeltaAt for a file under the protocol: the
// batch goes at the published end, over whatever a failed or dead writer left
// there, and is published once synced. The caller holds the writer byte and
// has checked its view against the publication, so the published end is the
// end of the log it read.
func appendPublished(segPath string, baseCtr, basePages uint32, recs []SegDeltaRecord, endCtr, endPages uint32, carry *SegDeltaAppendState, sync syncMode) error {
	lf := carry.lockF
	if lf == nil {
		var err error
		if lf, err = openSegmentLockFile(segPath); err != nil {
			return err
		}
		if runtime.GOOS != "windows" {
			carry.lockF = lf
		} else {
			defer lf.Close()
		}
	}
	endChange, cerr := segChangeBeginOn(segPath, lf)
	if cerr != nil {
		return cerr
	}
	defer endChange()
	path := segDeltaPath(segPath)
	var r pubRecord
	// A session's commit reads the record with the byte exclusive: a
	// connection holding it for locking_mode=exclusive refuses the commit
	// here, before anything is written, after the session's busy timeout, as
	// C's SHARED lock refuses a writer's EXCLUSIVE. Under the commit lock,
	// which keeps a new such holder out until the commit is published
	// (lockPubShared), so the store below has no rival to wait for. The commit
	// byte itself is held by others only for a moment, never across a sync
	// (lockPubShared, a commit's own check and store), so it is waited for
	// whatever the session's timeout.
	excl, wait := carry.pubCheck, BusyTimeout
	if excl {
		wait = carry.pubWait
	}
	if err := acquireLock(lf, segCommitByte, 1, true, BusyTimeout); err != nil {
		return segmentLockBusy(err, "write")
	}
	defer releaseLock(lf, segCommitByte, 1)
	if err := heldPubAs(segPath, lf, excl, wait, func(lim deltaLimit) error {
		r = lim.rec
		if !lim.ok || r.end < 0 {
			return errPubRecover
		}
		if r.baseCtr != baseCtr || r.basePages != basePages {
			return fmt.Errorf("%w (delta was built for counter %d pages %d; this file is counter %d pages %d)",
				errDeltaNotForThisFile, baseCtr, basePages, r.baseCtr, r.basePages)
		}
		// The carried append point vouches for the trailer when it is where
		// the record ends; otherwise the trailer is read.
		if r.end > 0 && !(carry.known && carry.offset == r.end && carry.cksum == r.cksum) && !pubEndsAt(path, r) {
			return errPubRecover
		}
		return nil
	}); err != nil {
		carry.known = false
		return err
	}
	if r.fenced {
		carry.known = false
		if err := clearFence(segPath, lf, r); err != nil {
			return err
		}
		r.fenced, r.fence = false, 0
	}
	// The held descriptor answers while its file is still linked.
	f := carry.f
	if f != nil {
		if !heldStillLinked(f, path) {
			f.Close()
			carry.f, carry.fi, f = nil, nil, nil
		}
	}
	created := false
	openDelta := func() error {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			created = true
		}
		var err error
		if f, err = os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644); err != nil {
			return err
		}
		if runtime.GOOS != "windows" {
			carry.f, carry.fi = f, nil
		}
		return nil
	}
	if f == nil {
		if err := openDelta(); err != nil {
			return err
		}
	}
	if runtime.GOOS == "windows" {
		defer func() { f.Close() }()
	}
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	fileSize := fi.Size()
	off, seed, version := r.end, r.cksum, carry.version
	if r.end == 0 {
		// The segment file alone: the delta starts again from its header,
		// which a rewrite may have written ahead (writeDeltaTail).
		var hdr [segDeltaHdrSize]byte
		n, _ := fsio.ReadAt(f, hdr[:], 0)
		var ok bool
		version, ok = deltaHeaderFor(hdr[:n], baseCtr, basePages)
		inPlace := !ok
		if !ok && n > 0 {
			// Another file's log. An older file's, left by a replacement that
			// stopped before it removed it, or could not, is replaced and never
			// written into, since a connection still reading it may hold it
			// mapped; any other may hold commits this file lacks.
			if err := staleDelta(hdr[:n], baseCtr, basePages); err != nil {
				return err
			}
			f.Close()
			carry.f, carry.fi = nil, nil
			err := renameOverStaleDelta(segPath, baseCtr, basePages)
			if err == nil {
				inPlace, version, fileSize = false, segDeltaVersion, segDeltaHdrSize
			} else if !staleDeltaWritable(err) {
				return err
			}
			if err := openDelta(); err != nil {
				return err
			}
			if inPlace {
				fi, err := f.Stat()
				if err != nil {
					return err
				}
				fileSize = fi.Size()
			}
		}
		copy(hdr[:], segDeltaHeader(baseCtr, basePages))
		if inPlace {
			if _, err := fsio.WriteAt(f, hdr[:], 0); err != nil {
				return err
			}
			version = segDeltaVersion
			fileSize = max(fileSize, segDeltaHdrSize)
		}
		off, seed = segDeltaHdrSize, segDeltaChecksum(version, hdr[:24], 0)
	} else if !carry.known || carry.offset != r.end {
		var v [4]byte
		if n, _ := fsio.ReadAt(f, v[:], 4); n < 4 {
			return errPubRecover
		}
		version = binary.LittleEndian.Uint32(v[:])
	}
	if version < 3 && hasSegRecord(recs) || version < 6 && hasNumericSegRecord(recs) {
		return errDeltaPredatesSegments
	}
	if version < 7 && hasCatalogRecord(recs) {
		return errDeltaPredatesCatalog
	}
	carry.known = false
	// From the first byte written, a failure leaves the batch unpublished, so
	// never served by an open connection; zeroed too, so a recovery after the
	// last connection closes does not serve it either.
	var end int64
	var cksum uint64
	unpublish := func(err error) error {
		if !unpublishSegDeltaBatch(f, off, carry) {
			// Synced, or a power loss could leave the record before it beside
			// the batch's bytes, which the lifetime-end recovery serves.
			fenced := r
			fenced.fenced, fenced.fence = true, cksum
			if pubStore(lf, fenced, BusyTimeout) == nil {
				syncFence(segPath, lf)
			}
		}
		return err
	}
	end, cksum, werr := writeSegDeltaBatch(f, off, seed, version, recs, endCtr, endPages, &carry.buf)
	if werr != nil {
		return unpublish(werr)
	}
	// What lies past the batch must not read as one to a recovery: a longer
	// batch that failed before, or the written-ahead tail (zeros already).
	if end < fileSize {
		var zero [8]byte
		if _, err := fsio.WriteAt(f, zero[:min(fileSize-end, 8)], end); err != nil {
			return unpublish(err)
		}
	}
	if sync != syncNone {
		if CommitSyncHookForTest != nil {
			CommitSyncHookForTest()
		}
		var err error
		if sync == syncFull {
			err = fsyncFile(f, true)
		} else {
			err = datasyncDelta(f)
		}
		if err != nil {
			return unpublish(err)
		}
		// The delta's name is how a reader after a power loss finds the batch:
		// its directory entry is synced before the first batch published
		// through this descriptor, whoever created the file (dirSynced).
		if carry.dirSyncOwed(f, created) {
			if err := syncDeltaDir(segPath); err != nil {
				return unpublish(err)
			}
			carry.dirSynced = f
		}
	}
	np := pubRecord{gen: r.gen, end: end, cksum: cksum, endCtr: endCtr, endPages: endPages, baseCtr: baseCtr, basePages: basePages}
	if err := pubStore(lf, np, BusyTimeout); err != nil {
		return unpublish(err)
	}
	carry.offset, carry.cksum, carry.version, carry.known = end, cksum, version, true
	carry.pub = np
	return nil
}
