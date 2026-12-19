package workflow

import (
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func newMemoryTestStore(_ *testing.T) state.Store {
	return state.NewMemory()
}
