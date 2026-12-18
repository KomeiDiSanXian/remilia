package state_test

import (
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/statetest"
)

// 修复 #276：memory 后端与 file/sqlite/redis 共享同一套后端一致性用例。
func memoryStore(_ *testing.T) state.Store { return state.NewMemory() }

func memoryStoreWithClock(_ *testing.T, now func() time.Time) state.Store {
	return state.NewMemoryWithClock(now)
}

func TestStateNilValueParity(t *testing.T) { statetest.NilValueParity(t, memoryStore) }

func TestStateListOrderParity(t *testing.T) { statetest.ListOrderParity(t, memoryStore) }

func TestStateContextCancellation(t *testing.T) { statetest.ContextCancellation(t, memoryStore) }

func TestStateConformance(t *testing.T) {
	statetest.RunSuite(t, statetest.Suite{New: memoryStore, NewClocked: memoryStoreWithClock})
}
