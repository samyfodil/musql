package engine

import (
	"fmt"
	"reflect"
	"sync"
)

// leanScrubLeak is the first field a lean run left set (leanRun), which
// TestMain reports: the scrub would carry it into the next run.
var (
	leanScrubMu   sync.Mutex
	leanScrubLeak string
)

func init() {
	leanRunCheck = func(m *vdbe) {
		if f := nonZeroField(reflect.ValueOf(&m.vdbeRun).Elem()); f != "" {
			noteLeanLeak("vdbeRun." + f)
		}
		for _, c := range m.cursors {
			if c == nil {
				continue
			}
			// A shell keeps its list buffers emptied (keepListBuffers).
			cc := *c
			ps := &cc.pointSrc
			ps.listSegs, ps.listRows, ps.listKeys, ps.listPerm, ps.listHits = nil, nil, nil, nil, nil
			if !cc.scrubbed {
				noteLeanLeak("a cursor shell not marked scrubbed")
			}
			cc.scrubbed = false
			if f := nonZeroField(reflect.ValueOf(&cc).Elem()); f != "" {
				noteLeanLeak("vdbeCursor." + f)
			}
		}
	}
}

func nonZeroField(v reflect.Value) string {
	for i := range v.NumField() {
		if !v.Field(i).IsZero() {
			return v.Type().Field(i).Name
		}
	}
	return ""
}

func noteLeanLeak(what string) {
	leanScrubMu.Lock()
	if leanScrubLeak == "" {
		leanScrubLeak = fmt.Sprintf("a lean run left %s set", what)
	}
	leanScrubMu.Unlock()
}
