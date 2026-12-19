package cycley

import "fixture.example/archlint/cyclex"

// Marker keeps the package non-empty; it imports cyclex to form a new group cycle.
func Marker() string { return cyclex.Marker() }
