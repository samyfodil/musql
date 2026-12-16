package engine

import "os"

// CommitInfo is a database's committed state: the segment file at Path plus
// the first DeltaEnd bytes of its delta. Those bytes are never rewritten while
// the segment file stands, and the segment file is only replaced by rename, so
// a copy of the two is the database.
type CommitInfo struct {
	Path string
	// Counter is the file's change counter: one more per commit.
	Counter uint32
	// DeltaEnd is 0 when there is no delta.
	DeltaEnd int64
}

var commitHook func(CommitInfo)

// CommitState calls fn with path's committed state, holding the shared lock so
// the files are not replaced until fn returns. A commit may still append and
// sync meanwhile: what it adds is not in the state until it is published. A
// commit that rewrites the file waits for fn, up to the larger of its busy
// timeout and BusyTimeout, and fails with BUSY past it (segment_publish.go,
// invariant 4), so a long fn can fail one.
func CommitState(path string, fn func(CommitInfo) error) error {
	return withSegmentReadLock(path, func(lim deltaLimit) error {
		info, err := commitStateUnlocked(path, lim)
		if err != nil {
			return err
		}
		return fn(info)
	})
}

func commitStateUnlocked(path string, lim deltaLimit) (CommitInfo, error) {
	f, err := OpenSegmentFile(path)
	if err != nil {
		return CommitInfo{}, err
	}
	defer f.Close()
	m, data, err := mapSegDelta(segDeltaPath(path))
	if err != nil {
		return CommitInfo{}, err
	}
	if m != nil {
		defer m.Close()
	}
	info := CommitInfo{Path: path, Counter: f.srcChangeCounter}
	st, err := replayPublished(f, data, lim, nil)
	if err != nil {
		return CommitInfo{}, err
	}
	if st.version != 0 {
		info.Counter, info.DeltaEnd = st.endCtr, st.bytes
	}
	return info, nil
}

// ReplaceState runs fn under path's exclusive write lock, as a commit does,
// for a caller that changes the file pair itself. Every session re-checks the
// files at its next statement. fn must leave a committed state; path need not
// exist yet.
func ReplaceState(path string, fn func() error) error {
	return withSegmentWriteLock(path, func(lf *os.File) error {
		done, err := segChangeBegin(path)
		if err != nil {
			return err
		}
		defer done()
		return pubReplace(path, lf, fn)
	})
}

// ReplaceStateFrom is ReplaceState for an existing database, telling fn the
// committed state it replaces. No commit is in flight under the lock.
func ReplaceStateFrom(path string, fn func(CommitInfo) error) error {
	return withSegmentWriteLock(path, func(lf *os.File) error {
		done, err := segChangeBegin(path)
		if err != nil {
			return err
		}
		defer done()
		var info CommitInfo
		if err := heldPub(path, lf, func(lim deltaLimit) error {
			var serr error
			info, serr = commitStateUnlocked(path, lim)
			return serr
		}); err != nil {
			return err
		}
		return pubReplace(path, lf, func() error { return fn(info) })
	})
}
