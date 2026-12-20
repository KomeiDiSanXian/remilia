package beta

import "fixture.example/cycles/gamma"

// Marker keeps the package non-empty and imports gamma to form a 3-node group cycle.
func Marker() string { return gamma.Marker() }
