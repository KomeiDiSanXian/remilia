package gamma

import "fixture.example/cycles/alpha"

// Marker keeps the package non-empty and imports alpha to form a 3-node group cycle.
func Marker() string { return alpha.Marker() }
