package conformance

// issue904_lifecycle_test.go 提供 #904 的跨适配器 Source 生命周期契约证据：
// Milky/Satori 在 Connect 前 Recv 必须返回 typed not-connected 错误而非 panic，
// Close 后 Recv/Connect 返回 typed closed 错误。

import (
	"context"
	"errors"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/milky"
	"github.com/KomeiDiSanXian/remilia/v2/transport/satori"
)

func TestMilkySatoriRecvBeforeConnectLifecycleContract904(t *testing.T) {
	cases := []struct {
		name            string
		newSource       func() (transport.Source, error)
		errNotConnected error
		errClosed       error
	}{
		{
			name: "milky",
			newSource: func() (transport.Source, error) {
				return milky.New(milky.Config{Account: account("milky"), BaseURL: "http://127.0.0.1:1"})
			},
			errNotConnected: milky.ErrNotConnected,
			errClosed:       milky.ErrClosed,
		},
		{
			name: "satori",
			newSource: func() (transport.Source, error) {
				return satori.New(satori.Config{Account: account("satori"), ServerURL: "http://127.0.0.1:1"})
			},
			errNotConnected: satori.ErrNotConnected,
			errClosed:       satori.ErrClosed,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src, err := tc.newSource()
			if err != nil {
				t.Fatalf("new source: %v", err)
			}
			if _, err := src.Recv(context.Background()); !errors.Is(err, tc.errNotConnected) {
				t.Fatalf("Recv before Connect err = %v, want %v", err, tc.errNotConnected)
			}
			if err := src.Close(context.Background()); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if _, err := src.Recv(context.Background()); !errors.Is(err, tc.errClosed) {
				t.Fatalf("Recv after Close err = %v, want %v", err, tc.errClosed)
			}
			if err := src.Connect(context.Background()); !errors.Is(err, tc.errClosed) {
				t.Fatalf("Connect after Close err = %v, want %v", err, tc.errClosed)
			}
		})
	}
}
