package cbdc

import "testing"

func TestSwapBaseIDDeterministic(t *testing.T) {
	a := swapBaseID("ref-abc")
	b := swapBaseID("ref-abc")
	if a != b {
		t.Fatalf("same reference must derive the same ID: %d != %d", a, b)
	}
	if swapBaseID("ref-other") == a {
		t.Fatalf("different references must derive different IDs")
	}
	if a<<1>>1 != a {
		t.Fatalf("top bit must stay clear for the leg flag: %d", a)
	}
}
