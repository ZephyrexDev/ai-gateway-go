// SPDX-License-Identifier: AGPL-3.0-or-later

package provider

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
)

// wavInfo is a parsed PCM WAV file.
type wavInfo struct {
	Rate     int
	Channels int
	Bits     int
	PCM      []byte
}

// parseWAV reads a RIFF/WAVE file holding integer PCM.
func parseWAV(b []byte) (wavInfo, error) {
	var out wavInfo
	if len(b) < 12 || string(b[0:4]) != "RIFF" || string(b[8:12]) != "WAVE" {
		return out, errors.New("not a RIFF/WAVE file")
	}
	haveFmt := false
	for off := 12; off+8 <= len(b); {
		id := string(b[off : off+4])
		size := int(binary.LittleEndian.Uint32(b[off+4 : off+8]))
		body := off + 8
		end := body + size
		if end > len(b) {
			if id == "data" { // streamed WAVs often carry a placeholder size
				end = len(b)
			} else {
				return out, fmt.Errorf("chunk %q runs past the file", id)
			}
		}
		switch id {
		case "fmt ":
			if size < 16 {
				return out, errors.New("short fmt chunk")
			}
			format := binary.LittleEndian.Uint16(b[body:])
			if format != 1 && format != 0xFFFE {
				return out, fmt.Errorf("WAV format %d is not integer PCM", format)
			}
			out.Channels = int(binary.LittleEndian.Uint16(b[body+2:]))
			out.Rate = int(binary.LittleEndian.Uint32(b[body+4:]))
			out.Bits = int(binary.LittleEndian.Uint16(b[body+14:]))
			haveFmt = true
		case "data":
			if !haveFmt {
				return out, errors.New("data chunk before fmt chunk")
			}
			out.PCM = b[body:end]
			if out.Channels <= 0 || out.Rate <= 0 || out.Bits <= 0 {
				return out, errors.New("invalid fmt chunk")
			}
			return out, nil
		}
		off = end + size%2
	}
	return out, errors.New("no data chunk")
}

// buildWAV wraps PCM in a WAV header.
func buildWAV(pcm []byte, rate, channels, bits int) []byte {
	var buf bytes.Buffer
	blockAlign := channels * bits / 8
	buf.WriteString("RIFF")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(36+len(pcm)))
	buf.WriteString("WAVEfmt ")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(16))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(channels))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(rate))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(rate*blockAlign))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(blockAlign))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(bits))
	buf.WriteString("data")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(len(pcm)))
	buf.Write(pcm)
	return buf.Bytes()
}

// The OpenAI speech response formats: ffmpeg output arguments and content type.
var speechFormats = map[string]struct {
	args []string
	ct   string
}{
	"mp3":  {[]string{"-f", "mp3", "-c:a", "libmp3lame", "-q:a", "4"}, "audio/mpeg"},
	"opus": {[]string{"-f", "ogg", "-c:a", "libopus"}, "audio/ogg"},
	"aac":  {[]string{"-f", "adts", "-c:a", "aac"}, "audio/aac"},
	"flac": {[]string{"-f", "flac"}, "audio/flac"},
	"wav":  {nil, "audio/wav"},
	"pcm":  {[]string{"-f", "s16le", "-ar", "24000", "-ac", "1"}, "audio/pcm"},
}

// audioConverter turns WAV into the requested format, with ffmpeg where Go alone cannot.
type audioConverter struct {
	bin      string
	once     sync.Once
	resolved string
	// run executes ffmpeg (replaced in tests).
	run func(ctx context.Context, bin string, args []string, in []byte) ([]byte, error)
}

func newAudioConverter(bin string) *audioConverter {
	if strings.TrimSpace(bin) == "" {
		bin = "ffmpeg"
	}
	return &audioConverter{bin: bin, run: runFFmpeg}
}

func (c *audioConverter) available() bool {
	c.once.Do(func() {
		if p, err := exec.LookPath(c.bin); err == nil {
			c.resolved = p
		}
	})
	return c.resolved != ""
}

// canProduce reports whether format can be served: wav always, pcm from 24 kHz mono
// 16-bit WAV without ffmpeg (checked per response), the rest only with ffmpeg.
func (c *audioConverter) canProduce(format string) bool {
	if _, ok := speechFormats[format]; !ok {
		return false
	}
	return format == "wav" || format == "pcm" || c.available()
}

func (c *audioConverter) producible() []string {
	if c.available() {
		return []string{"mp3", "opus", "aac", "flac", "wav", "pcm"}
	}
	return []string{"wav", "pcm"}
}

// fromWAV converts WAV audio to format.
func (c *audioConverter) fromWAV(ctx context.Context, wav []byte, format string) ([]byte, string, error) {
	f, ok := speechFormats[format]
	if !ok {
		return nil, "", fmt.Errorf("unknown response_format %q", format)
	}
	if format == "wav" {
		return wav, f.ct, nil
	}
	if format == "pcm" && !c.available() {
		info, err := parseWAV(wav)
		if err != nil {
			return nil, "", err
		}
		if info.Rate != 24000 || info.Channels != 1 || info.Bits != 16 {
			return nil, "", fmt.Errorf("response_format pcm is 24 kHz mono 16-bit; this voice gives %d Hz, %d channel(s), %d-bit: ask for wav, or install ffmpeg on the gateway host", info.Rate, info.Channels, info.Bits)
		}
		return info.PCM, f.ct, nil
	}
	if !c.available() {
		return nil, "", fmt.Errorf("response_format %q needs ffmpeg on the gateway host", format)
	}
	args := append([]string{"-hide_banner", "-loglevel", "error", "-i", "pipe:0"}, f.args...)
	out, err := c.run(ctx, c.resolved, append(args, "pipe:1"), wav)
	if err != nil {
		return nil, "", err
	}
	return out, f.ct, nil
}

// toWAV16k decodes any audio ffmpeg reads into 16 kHz mono 16-bit WAV.
func (c *audioConverter) toWAV16k(ctx context.Context, audio []byte) ([]byte, error) {
	if !c.available() {
		return nil, errors.New("ffmpeg is not installed")
	}
	return c.run(ctx, c.resolved, []string{"-hide_banner", "-loglevel", "error", "-i", "pipe:0", "-ar", "16000", "-ac", "1", "-c:a", "pcm_s16le", "-f", "wav", "pipe:1"}, audio)
}

func runFFmpeg(ctx context.Context, bin string, args []string, in []byte) ([]byte, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stdin = bytes.NewReader(in)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("ffmpeg: %w: %s", err, truncate(strings.TrimSpace(stderr.String()), 300))
	}
	return stdout.Bytes(), nil
}
