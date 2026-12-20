package alpha

import "fixture.example/cycles/beta"

// Marker keeps the package non-empty and imports beta to form a 3-node group cycle.
func Marker() string { return beta.Marker() }
