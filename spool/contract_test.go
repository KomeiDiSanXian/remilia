package spool_test

import (
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/spool/spooltest"
)

func TestMemorySpoolContract(t *testing.T) {
	spooltest.Run(t, spooltest.Options{
		New:                          func(*testing.T) spool.Spool { return spool.NewMemory() },
		UnknownCommitReturnsNotFound: true,
	})
}
