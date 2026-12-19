package pkgmgr

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestDownloadHTTPSContextCanceledWhenResponseArrives verifies #524: a canceled
// context must win even when the transport delivers an empty 2xx response after
// cancellation; no destination file may remain.
func TestDownloadHTTPSContextCanceledWhenResponseArrives(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		close(started)
		<-req.Context().Done()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader("")),
			Request:    req,
		}, nil
	})}
	tr, err := newTransport(Config{}, transportOptions{Client: client})
	if err != nil {
		t.Fatalf("newTransport: %v", err)
	}
	dest := filepath.Join(t.TempDir(), "artifact.wasm")
	source := SourceConfig{Name: "test", Type: "https", URL: "https://example.invalid/index.json"}
	result := make(chan error, 1)
	go func() {
		_, _, dlErr := tr.downloadHTTPS(ctx, source, source.URL, dest, 1024)
		result <- dlErr
	}()
	<-started
	cancel()
	select {
	case dlErr := <-result:
		if !errors.Is(dlErr, context.Canceled) {
			t.Fatalf("downloadHTTPS error = %v, want context.Canceled", dlErr)
		}
	case <-t.Context().Done():
		t.Fatal("downloadHTTPS did not return")
	}
	if _, statErr := os.Stat(dest); !os.IsNotExist(statErr) {
		t.Fatalf("canceled download left destination file: %v", statErr)
	}
}
