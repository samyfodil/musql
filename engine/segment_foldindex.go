package engine

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"slices"
)

// A TEXT equality seek under NOCASE or RTRIM. A column's index lists its
// values by their bytes, which is equality under BINARY only, so a seek under
// another built-in sequence asks an order over the index's distinct values:
// by the bytes that sequence compares, built on first use and held in memory.
// The rows it names are those of every value equal to the probe under the
// sequence, ascending, which is the order C reads them from an index on the
// column: equal keys, by rowid.

// seekFoldColl is the sequence a TEXT seek under coll folds by, "" for BINARY,
// whose bytes decide. false for a sequence the indexes cannot serve.
func seekFoldColl(coll string) (string, bool) {
	switch {
	case equalFoldName(effectiveCollation(coll), "BINARY"):
		return "", true
	case equalFoldName(coll, "NOCASE"):
		return "NOCASE", true
	case equalFoldName(coll, "RTRIM"):
		return "RTRIM", true
	}
	return "", false
}

// foldCompare orders two texts so that they tie exactly when fold, NOCASE or
// RTRIM, holds them equal. NOCASE (nocaseCompare) holds equal two texts of one
// length whose ASCII-lowered bytes agree up to and with their first NUL.
func foldCompare(fold string, a, b []byte) int {
	if fold != "NOCASE" {
		return bytes.Compare(rtrimTrailingSpaces(a), rtrimTrailingSpaces(b))
	}
	if c := cmp.Compare(len(a), len(b)); c != 0 {
		return c
	}
	for i := range a {
		la, lb := asciiLowerByte(a[i]), asciiLowerByte(b[i])
		if la != lb {
			return cmp.Compare(la, lb)
		}
		if la == 0 {
			break
		}
	}
	return 0
}

// foldKey is what texts equal under fold share and no other text has.
func foldKey(fold string, b []byte) string {
	if fold != "NOCASE" {
		return string(rtrimTrailingSpaces(b))
	}
	k := b
	if i := bytes.IndexByte(b, 0); i >= 0 {
		k = b[:i+1]
	}
	out := make([]byte, len(k), len(k)+8)
	for i, c := range k {
		out[i] = asciiLowerByte(c)
	}
	return string(binary.LittleEndian.AppendUint64(out, uint64(len(b))))
}

type segFoldKey struct {
	col  int
	fold string
}

// foldEntry is the bytes of a distinct value: value e of a segIdxCodecBytes
// index, or the row at place e of a segIdxCodecBytesPerm one's order.
func (x *segDiskIndex) foldEntry(e int32) []byte {
	if x.codec == segIdxCodecBytesPerm {
		v, _ := x.rowBytes(int(uint24(x.posts[3*int(e):]))) // validated at open
		return v
	}
	return x.bytesAt(int(e))
}

// buildFoldOrder is the index's distinct values in foldCompare's order: each
// value of a segIdxCodecBytes index, the first place of each run of a
// segIdxCodecBytesPerm one. nil for any other codec.
func (x *segDiskIndex) buildFoldOrder(fold string) []int32 {
	var order []int32
	switch x.codec {
	case segIdxCodecBytes:
		order = make([]int32, x.nVals)
		for i := range order {
			order[i] = int32(i)
		}
	case segIdxCodecBytesPerm:
		var prev []byte
		for k := range x.nRows {
			b := x.foldEntry(int32(k))
			if k == 0 || !bytes.Equal(b, prev) {
				order = append(order, int32(k))
			}
			prev = b
		}
	default:
		return nil
	}
	slices.SortFunc(order, func(p, q int32) int { return foldCompare(fold, x.foldEntry(p), x.foldEntry(q)) })
	return order
}

// rowsForFold appends the rows holding a value equal to probe under fold,
// ascending.
func (x *segDiskIndex) rowsForFold(order []int32, fold string, probe []byte, dst []int32) []int32 {
	at, runs := len(dst), 0
	k, _ := slices.BinarySearchFunc(order, probe, func(e int32, p []byte) int { return foldCompare(fold, x.foldEntry(e), p) })
	for ; k < len(order) && foldCompare(fold, x.foldEntry(order[k]), probe) == 0; k++ {
		e := order[k]
		if x.codec != segIdxCodecBytesPerm {
			dst = x.appendPosts(int(e), dst)
		} else {
			v := x.foldEntry(e)
			for j := int(e); j < x.nRows; j++ {
				pos := int(uint24(x.posts[3*j:]))
				if b, _ := x.rowBytes(pos); !bytes.Equal(b, v) {
					break
				}
				dst = append(dst, int32(pos))
			}
		}
		runs++
	}
	if runs > 1 {
		slices.Sort(dst[at:])
	}
	return dst
}

// foldOrderFor is col's buildFoldOrder over x, built on first use.
func (s *segment) foldOrderFor(col int, x *segDiskIndex, fold string) []int32 {
	s.eqMu.Lock()
	defer s.eqMu.Unlock()
	k := segFoldKey{col, fold}
	order, seen := s.foldIdx[k]
	if !seen {
		if s.foldIdx == nil {
			s.foldIdx = map[segFoldKey][]int32{}
		}
		order = x.buildFoldOrder(fold)
		s.foldIdx[k] = order
	}
	return order
}

// eqRowidsFold is eqRowidsOf for a TEXT probe under fold: the rows of every
// value the index lists whose bytes equal the probe's under it, ascending.
func (s *rowStore) eqRowidsFold(col int, probe Value, fold string) ([]uint64, bool) {
	if s == nil || probe.Typ != Text {
		return nil, false
	}
	idx, ok := s.eqIndexFor(col)
	if !ok || len(idx.rows) != 0 {
		return nil, false
	}
	names, built := idx.folds[fold]
	if !built {
		names = make(map[string][]string)
		for k := range idx.bytes {
			fk := foldKey(fold, []byte(k))
			names[fk] = append(names[fk], k)
		}
		if idx.folds == nil {
			idx.folds = map[string]map[string][]string{}
		}
		idx.folds[fold] = names
	}
	var out []uint64
	lists := 0
	for _, k := range names[foldKey(fold, probe.S)] {
		if hits := idx.bytes[k]; len(hits) > 0 {
			out = append(out, hits...)
			lists++
		}
	}
	out = append(out, idx.short...)
	if lists > 1 || len(idx.short) > 0 {
		slices.Sort(out)
		out = slices.Compact(out)
	}
	return out, true
}

// noteFoldValue records a value new to the index under each fold built.
func (idx *rsEqIndex) noteFoldValue(k string) {
	for fold, names := range idx.folds {
		fk := foldKey(fold, []byte(k))
		if !slices.Contains(names[fk], k) {
			names[fk] = append(names[fk], k)
		}
	}
}
