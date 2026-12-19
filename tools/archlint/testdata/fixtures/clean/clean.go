package clean

import "fmt"

// Marker keeps the clean fixture package compiled.
func Marker() string { return fmt.Sprint("ok") }
