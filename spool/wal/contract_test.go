package wal

import (
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/spool/spooltest"
)

func TestWALSpoolContract(t *testing.T) {
	spooltest.Run(t, spooltest.Options{
		New: func(t *testing.T) spool.Spool {
			t.Helper()
			w, err := Open(t.TempDir())
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			t.Cleanup(func() { _ = w.Close() })
			return w
		},
		UnknownCommitReturnsNotFound: true,
	})
}
