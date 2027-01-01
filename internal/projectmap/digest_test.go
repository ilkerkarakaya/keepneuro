package projectmap

import "testing"

// A cell without a value keeps its place, otherwise a maximum reads as a
// minimum. Frames of drawn tables are left out.
func TestQuoteLine(t *testing.T) {
	for in, want := range map[string]string{
		"| IQ | VEN = 0 V |  | 3 | 15 | uA |":      "IQ ; VEN = 0 V ; – ; 3 ; 15 ; uA",
		"│  48V IN ──┬── (D1) ───┤  12 V  │":       "48V IN ; (D1) ; 12 V",
		"- **Input**: [5](a) V < 6 V":              "**Input**: (5)(a) V ‹ 6 V",
		"The output is 5 V – 6 V and needs a fuse": "The output is 5 V – 6 V and needs a fuse",
	} {
		if got := quoteLine(in, 500); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}
