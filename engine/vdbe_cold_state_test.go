package engine

import "testing"

// A machine keeps its cold state's allocation across statements, but returning
// it to a pool or a session's slot clears what the run left there, as the
// scrub clears the rest of the run.
func TestPutMachineClearsColdState(t *testing.T) {
	prog := &Program{NReg: 2}
	for _, viaSpare := range []bool{false, true} {
		var spare *vdbe
		m := prog.getMachine()
		m.compareAffinity(Value{Typ: Int, I: 7}, affText)
		cold := m.cold
		if cold == nil || !cold.cmpText[0].ok {
			t.Fatal("compareAffinity kept no memo")
		}
		if viaSpare {
			prog.putMachineTo(m, &spare)
		} else {
			prog.putMachine(m)
		}
		if cold.cmpText[0].ok || cold.cmpText[0].text.Typ != 0 || cold.cmpTextNext != 0 {
			t.Fatalf("spare=%v: cold state survived putMachine: %+v", viaSpare, cold.cmpText[0])
		}
		if m.coldUsed {
			t.Fatalf("spare=%v: coldUsed survived putMachine", viaSpare)
		}
	}
}
