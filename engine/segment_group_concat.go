package engine

import (
	"strconv"
)

// segGroupCat is a group_concat the block-at-a-time GROUP BY fills: its
// argument, a column, and its separator, one text for every row. bufs is each
// group's text, by the group's place in the table, nil where every argument
// was NULL.
type segGroupCat struct {
	argReg, sepReg int // the aggregate's rowRegs
	arg            int // index into the plan's argCols
	sep            string
	bufs           [][]byte
}

// segGroupCatOf is it as a segGroupCat. The separator is read from its
// register, which the scan body does not write: one a column fills declines.
func (m *vdbe) segGroupCatOf(it *aggItem, argOf map[int]int) (segGroupCat, bool) {
	c := segGroupCat{argReg: it.rowRegs[aggExprArg], sepReg: it.rowRegs[aggExprSep], sep: ","}
	var ok bool
	if c.arg, ok = argOf[c.argReg-1]; !ok {
		return c, false
	}
	if it.sepExpr == nil {
		return c, true
	}
	if _, isCol := argOf[c.sepReg-1]; isCol || c.sepReg <= 0 || c.sepReg > len(m.regs) {
		return c, false
	}
	sv, err := coerceUTF16BlobValue("group_concat", m.regs[c.sepReg-1], m.encoding())
	if err != nil {
		return c, false
	}
	c.sep = valueToText(sv)
	return c, true
}

// segGroupCats concatenates every cat's argument over the rows of segs that
// pass w, each into its group's text, in the order the scan reads them: the
// segments' own, or pk's. keys is each segment's group keys; ints(si, a)
// argument a's block where it is clean INTEGERs, else value reads it. false
// declines, with nothing written but the cats' own buffers.
func (m *vdbe) segGroupCats(cats []segGroupCat, segs []*segment, keys [][]int64, ints func(si, a int) []int64,
	value func(si, a, r int) (Value, bool), argCols []int, groups *segGroupTable, w segWhere, pk *segGroupPK) bool {
	live := make([][]uint8, len(segs))
	for si, s := range segs {
		var ok bool
		if live[si], ok = w.live(s); !ok {
			return false
		}
	}
	// The PRIMARY KEY order's rows, and which of segs each of its segments is.
	var ord []uint64
	segOf := make([]int, len(segs))
	if pk != nil {
		o := pk.get()
		if o == nil {
			return false
		}
		ord = o.ord
		for si, k := range pk.at {
			if k >= 0 {
				segOf[k] = si
			}
		}
	}
	enc := m.encoding()
	for ci := range cats {
		c := &cats[ci]
		c.bufs = make([][]byte, len(groups.accs))
		// The widest an INTEGER argument prints, so a group's text is
		// allocated once.
		width := 0
		blocks := make([][]int64, len(segs))
		for si, s := range segs {
			blocks[si] = ints(si, c.arg)
			if z, ok := s.intZones(argCols[c.arg]); ok {
				width = max(width, len(strconv.FormatInt(z.min, 10)), len(strconv.FormatInt(z.max, 10)))
			}
		}
		step := func(si, r int) bool {
			if live[si] != nil && live[si][r] == 0 {
				return true
			}
			gi := groups.find(keys[si][r])
			buf := c.bufs[gi]
			if col := blocks[si]; col != nil {
				switch {
				case buf == nil:
					buf = make([]byte, 0, min(int(groups.accs[gi].n)*(width+len(c.sep)), segCatPresizeMax)+segIntTextMax)
				case len(c.sep) == 1:
					buf = append(buf, c.sep[0])
				default:
					buf = append(buf, c.sep...)
				}
				c.bufs[gi] = segAppendInt(buf, col[r])
				return true
			}
			v, ok := value(si, c.arg, r)
			if !ok {
				return false
			}
			if v.Typ == Null {
				return true
			}
			if buf == nil {
				buf = []byte{}
			} else {
				buf = append(buf, c.sep...)
			}
			if v.Typ == Text {
				c.bufs[gi] = append(buf, v.S...)
				return true
			}
			v, err := coerceUTF16BlobValue("group_concat", v, enc)
			if err != nil {
				return false
			}
			c.bufs[gi] = append(buf, valueToText(v)...)
			return true
		}
		if pk == nil {
			for si, s := range segs {
				if m.interrupted() {
					return false
				}
				for r := range s.nRows {
					if !step(si, r) {
						return false
					}
				}
			}
			continue
		}
		for i := range ord {
			if i&0xffff == 0xffff && m.interrupted() {
				return false
			}
			e := ord[i]
			if pk.rev {
				e = ord[len(ord)-1-i]
			}
			if !step(segOf[e>>32], int(uint32(e))) {
				return false
			}
		}
	}
	return true
}

// live is which of s's rows pass w, a byte a row: nil for every row. false
// where a column cannot be filtered exactly.
func (w segWhere) live(s *segment) ([]uint8, bool) {
	if w.empty() {
		return nil, true
	}
	if !w.filterable(s) {
		return nil, false
	}
	live := make([]uint8, s.nRows)
	for i := range live {
		live[i] = 1
	}
	for lo := 0; lo < s.nRows; lo += segFilterBatch {
		if !w.apply(s, lo, live[lo:min(lo+segFilterBatch, s.nRows)]) {
			return nil, false
		}
	}
	return live, true
}

// segCatPresizeMax is the most a group's text is allocated ahead of its rows.
const segCatPresizeMax = 1 << 26

// segIntTextMax is the most bytes an INTEGER prints as.
const segIntTextMax = 20

// segAppendInt is strconv.AppendInt in base 10, writing the digits in place
// where b has the room: a few bytes a call are not worth a memmove.
func segAppendInt(b []byte, v int64) []byte {
	if v < 0 || cap(b)-len(b) < segIntTextMax {
		return strconv.AppendInt(b, v, 10)
	}
	u, n := uint64(v), 1
	for x := u; x >= 10; x /= 10 {
		n++
	}
	b = b[:len(b)+n]
	for i := len(b) - 1; n > 0; i, n = i-1, n-1 {
		b[i] = byte('0' + u%10)
		u /= 10
	}
	return b
}
