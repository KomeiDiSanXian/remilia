package cyclex

import "fixture.example/archlint/cycley"

// Marker keeps the package non-empty; it imports cycley to form a new group cycle.
func Marker() string { return cycley.Marker() }
