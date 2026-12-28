// SPDX-License-Identifier: AGPL-3.0-or-later

package provider

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"time"
)

// The Wyoming protocol (github.com/OHF-Voice/wyoming): newline-terminated JSON event
// headers, each optionally followed by data_length bytes of JSON data and
// payload_length bytes of binary payload (raw PCM for audio-chunk).

type wyomingEvent struct {
	Type    string         `json:"type"`
	Data    map[string]any `json:"data,omitempty"`
	Payload []byte         `json:"-"`
}

type wyomingConn interface {
	WriteEvent(ev wyomingEvent) error
	ReadEvent() (wyomingEvent, error)
	Close() error
}

type wyomingStream struct {
	c net.Conn
	r *bufio.Reader
}

func dialWyoming(ctx context.Context, upstream string) (wyomingConn, error) {
	u, err := url.Parse(upstream)
	if err != nil {
		return nil, fmt.Errorf("wyoming upstream %q: %w", upstream, err)
	}
	var d net.Dialer
	c, err := d.DialContext(ctx, "tcp", u.Host)
	if err != nil {
		return nil, fmt.Errorf("wyoming dial %s: %w", u.Host, err)
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = c.SetDeadline(dl)
	} else {
		_ = c.SetDeadline(time.Now().Add(defaultUpstreamTimeout))
	}
	return newWyomingStream(c), nil
}

func newWyomingStream(c net.Conn) *wyomingStream {
	return &wyomingStream{c: c, r: bufio.NewReaderSize(c, 64<<10)}
}

func (s *wyomingStream) Close() error {
	if err := s.c.Close(); err != nil {
		return fmt.Errorf("wyoming close: %w", err)
	}
	return nil
}

func (s *wyomingStream) WriteEvent(ev wyomingEvent) error {
	hdr := map[string]any{"type": ev.Type, "version": "1.5.4"}
	var data []byte
	if len(ev.Data) > 0 {
		var err error
		if data, err = json.Marshal(ev.Data); err != nil {
			return fmt.Errorf("wyoming encode data: %w", err)
		}
		hdr["data_length"] = len(data)
	}
	if len(ev.Payload) > 0 {
		hdr["payload_length"] = len(ev.Payload)
	}
	line, err := json.Marshal(hdr)
	if err != nil {
		return fmt.Errorf("wyoming encode header: %w", err)
	}
	buf := make([]byte, 0, len(line)+1+len(data)+len(ev.Payload))
	buf = append(append(append(append(buf, line...), '\n'), data...), ev.Payload...)
	if _, err := s.c.Write(buf); err != nil {
		return fmt.Errorf("wyoming write %s: %w", ev.Type, err)
	}
	return nil
}

func (s *wyomingStream) ReadEvent() (wyomingEvent, error) {
	line, err := s.r.ReadBytes('\n')
	if err != nil {
		return wyomingEvent{}, fmt.Errorf("wyoming read: %w", err)
	}
	var hdr struct {
		Type          string         `json:"type"`
		Data          map[string]any `json:"data"`
		DataLength    int            `json:"data_length"`
		PayloadLength int            `json:"payload_length"`
	}
	if err := json.Unmarshal(line, &hdr); err != nil {
		return wyomingEvent{}, fmt.Errorf("wyoming: bad event header: %w", err)
	}
	const maxPart = 64 << 20
	if hdr.DataLength < 0 || hdr.DataLength > maxPart || hdr.PayloadLength < 0 || hdr.PayloadLength > maxPart {
		return wyomingEvent{}, errors.New("wyoming: event too large")
	}
	ev := wyomingEvent{Type: hdr.Type, Data: hdr.Data}
	if hdr.DataLength > 0 {
		raw := make([]byte, hdr.DataLength)
		if _, err := io.ReadFull(s.r, raw); err != nil {
			return wyomingEvent{}, fmt.Errorf("wyoming read data: %w", err)
		}
		extra := map[string]any{}
		if err := json.Unmarshal(raw, &extra); err != nil {
			return wyomingEvent{}, fmt.Errorf("wyoming: bad event data: %w", err)
		}
		if ev.Data == nil {
			ev.Data = extra
		} else {
			for k, v := range extra {
				ev.Data[k] = v
			}
		}
	}
	if hdr.PayloadLength > 0 {
		ev.Payload = make([]byte, hdr.PayloadLength)
		if _, err := io.ReadFull(s.r, ev.Payload); err != nil {
			return wyomingEvent{}, fmt.Errorf("wyoming read payload: %w", err)
		}
	}
	return ev, nil
}

func intData(d map[string]any, k string, def int) int {
	if v, ok := d[k].(float64); ok && v > 0 {
		return int(v)
	}
	return def
}

// wyomingSynthesize asks a Wyoming TTS server (piper) for req.Input and returns WAV.
func (b *AudioBridge) wyomingSynthesize(ctx context.Context, upstream string, req speechRequest) ([]byte, error) {
	c, err := b.wyomingDial(ctx, upstream)
	if err != nil {
		return nil, err
	}
	defer func() { _ = c.Close() }()
	data := map[string]any{"text": req.Input}
	if req.Voice != "" {
		data["voice"] = map[string]any{"name": req.Voice}
	}
	if err := c.WriteEvent(wyomingEvent{Type: "synthesize", Data: data}); err != nil {
		return nil, fmt.Errorf("wyoming synthesize: %w", err)
	}
	rate, width, channels := 0, 0, 0
	var pcm []byte
	for {
		ev, err := c.ReadEvent()
		if err != nil {
			return nil, fmt.Errorf("wyoming synthesize: %w", err)
		}
		switch ev.Type {
		case "audio-start", "audio-chunk":
			r, w, ch := intData(ev.Data, "rate", rate), intData(ev.Data, "width", width), intData(ev.Data, "channels", channels)
			if rate != 0 && (r != rate || w != width || ch != channels) {
				return nil, errors.New("wyoming synthesize: the audio format changed mid-stream")
			}
			rate, width, channels = r, w, ch
			pcm = append(pcm, ev.Payload...)
		case "audio-stop":
			if rate == 0 || width == 0 || channels == 0 {
				return nil, errors.New("wyoming synthesize: no audio format was given")
			}
			return buildWAV(pcm, rate, channels, width*8), nil
		case "error":
			return nil, statusError{code: 422, body: mustJSON(map[string]any{"error": map[string]any{"message": fmt.Sprint(ev.Data["text"]), "type": "upstream_error"}}), ct: "application/json"}
		}
	}
}

// wyomingTranscribe streams the audio to a Wyoming STT server (faster-whisper) and
// returns its transcript.
func (b *AudioBridge) wyomingTranscribe(ctx context.Context, upstream string, req sttRequest) (string, string, error) {
	info, err := b.pcm16(ctx, req.File)
	if err != nil {
		return "", "", err
	}
	c, err := b.wyomingDial(ctx, upstream)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = c.Close() }()
	td := map[string]any{}
	if req.Language != "" {
		td["language"] = req.Language
	}
	format := map[string]any{"rate": info.Rate, "width": 2, "channels": info.Channels}
	if err := c.WriteEvent(wyomingEvent{Type: "transcribe", Data: td}); err != nil {
		return "", "", fmt.Errorf("wyoming transcribe: %w", err)
	}
	if err := c.WriteEvent(wyomingEvent{Type: "audio-start", Data: format}); err != nil {
		return "", "", fmt.Errorf("wyoming transcribe: %w", err)
	}
	chunk := 2 * info.Channels * 1024
	for off := 0; off < len(info.PCM); off += chunk {
		end := min(off+chunk, len(info.PCM))
		if err := c.WriteEvent(wyomingEvent{Type: "audio-chunk", Data: format, Payload: info.PCM[off:end]}); err != nil {
			return "", "", fmt.Errorf("wyoming transcribe: %w", err)
		}
	}
	if err := c.WriteEvent(wyomingEvent{Type: "audio-stop"}); err != nil {
		return "", "", fmt.Errorf("wyoming transcribe: %w", err)
	}
	for {
		ev, err := c.ReadEvent()
		if err != nil {
			return "", "", fmt.Errorf("wyoming transcribe: %w", err)
		}
		switch ev.Type {
		case "transcript":
			text, _ := ev.Data["text"].(string)
			lang, _ := ev.Data["language"].(string)
			if lang == "" {
				lang = req.Language
			}
			return text, lang, nil
		case "error":
			return "", "", statusError{code: 422, body: mustJSON(map[string]any{"error": map[string]any{"message": fmt.Sprint(ev.Data["text"]), "type": "upstream_error"}}), ct: "application/json"}
		}
	}
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}
