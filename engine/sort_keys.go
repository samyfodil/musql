package engine

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"math/bits"
	"slices"
)

// appendSortKey appends v to dst so that bytes.Compare of two keys built
// column by column orders them as compareValuesCollatedEnc does under BINARY
// in a UTF-8 database: a NULL first, then INTEGERs by value, then TEXTs and
// then BLOBs by their bytes. An INTEGER takes only the bytes its value needs,
// their count in its tag, so the first bytes of a key, which decide most
// comparisons, hold more columns. A TEXT or BLOB's zero bytes are escaped
// and it ends in two zero bytes, so a prefix sorts first. desc inverts the
// column's bytes. false for a REAL, which compares with an INTEGER by value.
func appendSortKey(dst []byte, v Value, desc bool) ([]byte, bool) {
	start := len(dst)
	switch v.Typ {
	case Null:
		dst = append(dst, 0)
	case Int:
		// A negative one by its complement's length, longer first: tags 1
		// to 9, then 10 to 18 for zero and up.
		u, tag := uint64(v.I), byte(10)
		if v.I < 0 {
			u, tag = ^u, 9
		}
		n := (bits.Len64(u) + 7) / 8
		if v.I < 0 {
			tag -= byte(n)
		} else {
			tag += byte(n)
		}
		dst = append(dst, tag)
		for i := n - 1; i >= 0; i-- {
			dst = append(dst, byte(uint64(v.I)>>(8*i)))
		}
	case Text, Blob:
		tag := byte(32)
		if v.Typ == Blob {
			tag = 33
		}
		dst = append(dst, tag)
		for _, b := range v.S {
			if b == 0 {
				dst = append(dst, 0, 0xff)
			} else {
				dst = append(dst, b)
			}
		}
		dst = append(dst, 0, 0)
	default:
		return dst, false
	}
	if desc {
		for i := start; i < len(dst); i++ {
			dst[i] = ^dst[i]
		}
	}
	return dst, true
}

// binaryCollation reports whether collatedTextCompareEnc compares under
// coll as bytes.Compare does.
func binaryCollation(coll string) bool {
	return !asciiEqualFold(coll, "NOCASE") && !asciiEqualFold(coll, "RTRIM")
}

// sortBySortKeys sorts perm, n rows of nk key columns read by at, by the
// keys appendSortKey builds, ties in perm's index order; false, with perm
// untouched, where a value has no such key.
func sortBySortKeys(perm []int, nk int, at func(i, k int) Value, desc func(k int) bool, stop *sortStop) bool {
	n := len(perm)
	// Each row's first sixteen key bytes, compared as two integers, decide
	// most comparisons without reading the key. Only a longer key is kept
	// whole: one of sixteen bytes or fewer is a prefix of no other row's, so
	// another row with the same sixteen bytes has the same key.
	var arena, kb []byte
	ends := make([]int, n)
	recs := make([]sortKeyRec, n)
	for i := range n {
		kb = kb[:0]
		for k := range nk {
			var ok bool
			if kb, ok = appendSortKey(kb, at(i, k), desc(k)); !ok {
				return false
			}
		}
		var pre [16]byte
		copy(pre[:], kb)
		recs[i] = sortKeyRec{binary.BigEndian.Uint64(pre[:8]), binary.BigEndian.Uint64(pre[8:]), i}
		if len(kb) > 16 {
			arena = append(arena, kb...)
		}
		ends[i] = len(arena)
	}
	key := func(i int) []byte {
		if i == 0 {
			return arena[:ends[0]]
		}
		return arena[ends[i-1]:ends[i]]
	}
	full := func(a, b sortKeyRec) int {
		if stop.now() {
			return 0
		}
		if a.hi != b.hi {
			return cmp.Compare(a.hi, b.hi)
		}
		if a.lo != b.lo {
			return cmp.Compare(a.lo, b.lo)
		}
		if ka, kb := key(a.i), key(b.i); len(ka) > 0 && len(kb) > 0 {
			if c := bytes.Compare(ka, kb); c != 0 {
				return c
			}
		}
		return a.i - b.i
	}
	if n < sortKeyRadixMin {
		slices.SortFunc(recs, full)
	} else {
		// Sorted on the sixteen bytes first, then each run they leave tied
		// on the whole key: by index alone where those are all of it.
		recs = radixSortKeyRecs(recs, stop)
		for lo := 0; lo < n; {
			hi := lo + 1
			for hi < n && recs[hi].hi == recs[lo].hi && recs[hi].lo == recs[lo].lo {
				hi++
			}
			if hi-lo > 1 {
				if len(key(recs[lo].i)) == 0 {
					slices.SortFunc(recs[lo:hi], func(a, b sortKeyRec) int { return a.i - b.i })
				} else {
					slices.SortFunc(recs[lo:hi], full)
				}
			}
			lo = hi
		}
	}
	for j, r := range recs {
		perm[j] = r.i
	}
	return true
}

// sortKeyRec is a row's first sixteen sort key bytes and its index.
type sortKeyRec struct {
	hi, lo uint64
	i      int
}

// sortKeyRadixMin is the fewest rows sortBySortKeys sorts by radix.
const sortKeyRadixMin = 512

// radixSortKeyRecs sorts recs on (hi, lo), a byte at a time from the last,
// passing over every byte all of them share; rows equal on both keep their
// order.
func radixSortKeyRecs(recs []sortKeyRec, stop *sortStop) []sortKeyRec {
	andLo, orLo, andHi, orHi := ^uint64(0), uint64(0), ^uint64(0), uint64(0)
	for _, r := range recs {
		andLo &= r.lo
		orLo |= r.lo
		andHi &= r.hi
		orHi |= r.hi
	}
	var tmp []sortKeyRec
	for b := range 16 {
		shift := uint(8 * (b % 8))
		if b < 8 && (andLo^orLo)>>shift&0xff == 0 || b >= 8 && (andHi^orHi)>>shift&0xff == 0 {
			continue
		}
		if stop.now() {
			return recs
		}
		var pos [256]int
		if b < 8 {
			for _, r := range recs {
				pos[byte(r.lo>>shift)]++
			}
		} else {
			for _, r := range recs {
				pos[byte(r.hi>>shift)]++
			}
		}
		at := 0
		for d, k := range pos {
			pos[d] = at
			at += k
		}
		if tmp == nil {
			tmp = make([]sortKeyRec, len(recs))
		}
		if b < 8 {
			for _, r := range recs {
				d := byte(r.lo >> shift)
				tmp[pos[d]] = r
				pos[d]++
			}
		} else {
			for _, r := range recs {
				d := byte(r.hi >> shift)
				tmp[pos[d]] = r
				pos[d]++
			}
		}
		recs, tmp = tmp, recs
	}
	return recs
}
