package qq

// channel_audio.go 实现频道音频控制与上麦/下麦接口（#871）。

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// ControlChannelAudio 实现 transport.ChannelAudioManager（#871）。
func (a *Adapter) ControlChannelAudio(ctx context.Context, channelID string, control transport.ChannelAudioControl) error {
	if strings.TrimSpace(channelID) == "" {
		return errors.New("qq: channel id is required")
	}
	body := map[string]any{"status": control.Status}
	switch control.Status {
	case transport.AudioStatusStart:
		audioURL := strings.TrimSpace(control.AudioURL)
		if audioURL == "" {
			return errors.New("qq: audio_url is required when starting channel audio")
		}
		body["audio_url"] = audioURL
		if text := strings.TrimSpace(control.Text); text != "" {
			body["text"] = text
		}
	case transport.AudioStatusPause, transport.AudioStatusResume, transport.AudioStatusStop:
	default:
		return fmt.Errorf("qq: unsupported channel audio status %d", control.Status)
	}
	_, err := a.doJSON(ctx, http.MethodPost,
		"/channels/"+url.PathEscape(channelID)+"/audio", body)
	return err
}

// JoinChannelMic 实现 transport.ChannelAudioManager（#871）。
func (a *Adapter) JoinChannelMic(ctx context.Context, channelID string) error {
	if strings.TrimSpace(channelID) == "" {
		return errors.New("qq: channel id is required")
	}
	_, err := a.doJSON(ctx, http.MethodPut,
		"/channels/"+url.PathEscape(channelID)+"/mic", map[string]any{})
	return err
}

// LeaveChannelMic 实现 transport.ChannelAudioManager（#871）。
func (a *Adapter) LeaveChannelMic(ctx context.Context, channelID string) error {
	if strings.TrimSpace(channelID) == "" {
		return errors.New("qq: channel id is required")
	}
	_, err := a.doJSON(ctx, http.MethodDelete,
		"/channels/"+url.PathEscape(channelID)+"/mic", map[string]any{})
	return err
}

var _ transport.ChannelAudioManager = (*Adapter)(nil)
