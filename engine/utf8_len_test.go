package engine

import (
	"math/rand"
	"testing"
)

// TestSQLiteUTF8Len: the word-at-a-time count is the count of sqliteUTF8Skip
// steps, malformed sequences included.
func TestSQLiteUTF8Len(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	alphabet := []byte{'a', 'z', 0x7f, 0x80, 0xbf, 0xc0, 0xc3, 0xe2, 0xf0, 0xff}
	for range 20000 {
		s := make([]byte, rng.Intn(40))
		for i := range s {
			if rng.Intn(3) == 0 {
				s[i] = alphabet[rng.Intn(len(alphabet))]
			} else {
				s[i] = 'a' + byte(rng.Intn(26))
			}
		}
		want := 0
		for i := 0; i < len(s); want++ {
			i += sqliteUTF8Skip(s[i:])
		}
		if got := sqliteUTF8Len(s); got != want {
			t.Fatalf("sqliteUTF8Len(%x) = %d, want %d", s, got, want)
		}
	}
}
