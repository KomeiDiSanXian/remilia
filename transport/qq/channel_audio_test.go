package qq

// channel_audio_test.go 锁定 #871：频道音频控制与上麦/下麦请求映射和校验。

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func TestQQChannelAudio871(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1700000000, 0).UTC()
	a, reqs := newQQGroupAdapter830(t, now, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	})

	t.Run("ControlStates", func(t *testing.T) {
		cases := []struct {
			control transport.ChannelAudioControl
			want    map[string]any
		}{
			{transport.ChannelAudioControl{Status: transport.AudioStatusStart, AudioURL: " https://e/a.mp3 ", Text: " 歌名 "}, map[string]any{
				"status": float64(0), "audio_url": "https://e/a.mp3", "text": "歌名",
			}},
			{transport.ChannelAudioControl{Status: transport.AudioStatusStart, AudioURL: "https://e/b.mp3"}, map[string]any{
				"status": float64(0), "audio_url": "https://e/b.mp3",
			}},
			{transport.ChannelAudioControl{Status: transport.AudioStatusPause, AudioURL: "ignored", Text: "ignored"}, map[string]any{"status": float64(1)}},
			{transport.ChannelAudioControl{Status: transport.AudioStatusResume}, map[string]any{"status": float64(2)}},
			{transport.ChannelAudioControl{Status: transport.AudioStatusStop}, map[string]any{"status": float64(3)}},
		}
		for i, tc := range cases {
			if err := a.ControlChannelAudio(ctx, "c/1", tc.control); err != nil {
				t.Fatalf("case %d ControlChannelAudio: %v", i, err)
			}
			got := qqRequests830(reqs)
			last := got[len(got)-1]
			if last.Method != http.MethodPost || last.Path != "/channels/c/1/audio" {
				t.Fatalf("case %d request = %+v", i, last)
			}
			var body map[string]any
			if err := jsonx.Unmarshal(last.Body, &body); err != nil {
				t.Fatalf("case %d decode body %s: %v", i, last.Body, err)
			}
			if len(body) != len(tc.want) {
				t.Fatalf("case %d body = %+v, want %+v", i, body, tc.want)
			}
			for k, v := range tc.want {
				if body[k] != v {
					t.Fatalf("case %d body[%s] = %v, want %v", i, k, body[k], v)
				}
			}
		}
	})

	t.Run("JoinAndLeaveMic", func(t *testing.T) {
		before := len(qqRequests830(reqs))
		if err := a.JoinChannelMic(ctx, "c/2"); err != nil {
			t.Fatalf("JoinChannelMic: %v", err)
		}
		if err := a.LeaveChannelMic(ctx, "c/3"); err != nil {
			t.Fatalf("LeaveChannelMic: %v", err)
		}
		got := qqRequests830(reqs)[before:]
		if len(got) != 2 {
			t.Fatalf("mic requests = %d, want 2", len(got))
		}
		if got[0].Method != http.MethodPut || got[0].Path != "/channels/c/2/mic" ||
			string(got[0].Body) != `{}` {
			t.Fatalf("join request = %+v body=%s", got[0], got[0].Body)
		}
		if got[1].Method != http.MethodDelete || got[1].Path != "/channels/c/3/mic" ||
			string(got[1].Body) != `{}` {
			t.Fatalf("leave request = %+v body=%s", got[1], got[1].Body)
		}
	})

	t.Run("ValidationNoRequest", func(t *testing.T) {
		before := len(qqRequests830(reqs))
		for _, tc := range []struct {
			name string
			call func() error
		}{
			{"audio-empty-channel", func() error {
				return a.ControlChannelAudio(ctx, " ", transport.ChannelAudioControl{Status: 0, AudioURL: "https://e/a.mp3"})
			}},
			{"audio-bad-status-low", func() error {
				return a.ControlChannelAudio(ctx, "c1", transport.ChannelAudioControl{Status: -1, AudioURL: "https://e/a.mp3"})
			}},
			{"audio-bad-status-high", func() error {
				return a.ControlChannelAudio(ctx, "c1", transport.ChannelAudioControl{Status: 4, AudioURL: "https://e/a.mp3"})
			}},
			{"audio-start-missing-url", func() error {
				return a.ControlChannelAudio(ctx, "c1", transport.ChannelAudioControl{Status: transport.AudioStatusStart, AudioURL: "  "})
			}},
			{"join-empty-channel", func() error { return a.JoinChannelMic(ctx, "") }},
			{"leave-empty-channel", func() error { return a.LeaveChannelMic(ctx, " ") }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if err := tc.call(); err == nil {
					t.Fatalf("%s should fail", tc.name)
				}
			})
		}
		if after := len(qqRequests830(reqs)); after != before {
			t.Fatalf("validation sent %d requests", after-before)
		}
	})

	t.Run("ErrorsAndCancel", func(t *testing.T) {
		errAdapter, _ := newQQGroupAdapter830(t, now, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"err_code":40011028,"message":"denied"}`))
		})
		for _, err := range []error{
			errAdapter.ControlChannelAudio(ctx, "c1", transport.ChannelAudioControl{Status: transport.AudioStatusStart, AudioURL: "https://e/a.mp3"}),
			errAdapter.JoinChannelMic(ctx, "c1"),
			errAdapter.LeaveChannelMic(ctx, "c1"),
		} {
			if err == nil || !strings.Contains(err.Error(), "40011028") {
				t.Fatalf("business err = %v", err)
			}
		}
		httpAdapter, _ := newQQGroupAdapter830(t, now, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("boom"))
		})
		if err := httpAdapter.JoinChannelMic(ctx, "c1"); err == nil || !strings.Contains(err.Error(), "500") {
			t.Fatalf("http err = %v", err)
		}

		started := make(chan struct{})
		release := make(chan struct{})
		cancelAdapter, _ := newQQGroupAdapter830(t, now, func(w http.ResponseWriter, r *http.Request) {
			close(started)
			select {
			case <-r.Context().Done():
			case <-release:
			}
		})
		cctx, cancel := context.WithCancel(ctx)
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- cancelAdapter.LeaveChannelMic(cctx, "c1") }()
		<-started
		cancel()
		select {
		case err := <-done:
			close(release)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("cancel err = %v", err)
			}
		case <-time.After(5 * time.Second):
			close(release)
			t.Fatal("LeaveChannelMic did not abort after cancel")
		}
	})
}
