// SPDX-License-Identifier: AGPL-3.0-or-later

package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ZephyrexDev/ai-gateway-go/internal/config"
	"github.com/ZephyrexDev/ai-gateway-go/internal/pool"
	"github.com/ZephyrexDev/ai-gateway-go/internal/usage"
)

// AudioBridge serves the OpenAI audio surface (/v1/audio/speech, /transcriptions,
// /translations) in front of a speech server that has its own API: whisper.cpp, Piper,
// Coqui TTS, xtts-api-server or the Wyoming protocol. OpenAI-compatible servers
// (Speaches and the like) need no bridge: they are kind "audio" with the default API.
type AudioBridge struct {
	BaseProvider
	api      string
	pool     *pool.Pool
	client   *http.Client
	voice    string
	language string
	conv     *audioConverter
	// wyomingDial opens a Wyoming connection (replaced in tests).
	wyomingDial func(ctx context.Context, addr string) (wyomingConn, error)
}

var bridgeSpeech = map[string]bool{"piper": true, "coqui": true, "xtts": true, "wyoming": true}
var bridgeSTT = map[string]bool{"whisper_cpp": true, "wyoming": true}

// NewAudioBridge builds the bridge named by m.AudioAPI.
func NewAudioBridge(name string, m config.ModelConfig, httpClient *http.Client, tracker *usage.Tracker) (*AudioBridge, error) {
	api := strings.TrimSpace(m.AudioAPI)
	if !bridgeSpeech[api] && !bridgeSTT[api] {
		return nil, fmt.Errorf("unsupported audio_api %q (openai, whisper_cpp, piper, coqui, xtts, wyoming)", m.AudioAPI)
	}
	p, err := pool.New(m.Spec)
	if err != nil {
		return nil, fmt.Errorf("audio pool: %w", err)
	}
	for _, st := range p.Status() {
		scheme := "http"
		if api == "wyoming" {
			scheme = "tcp"
		}
		if u, perr := url.Parse(st.URL); perr != nil || !schemeOK(scheme, u.Scheme) || u.Host == "" {
			return nil, fmt.Errorf("audio_api %s upstream %q must be a %s:// URL", api, st.URL, scheme)
		}
	}
	c := httpClient
	if c == nil {
		timeout := defaultUpstreamTimeout
		if m.TimeoutSec > 0 {
			timeout = time.Duration(m.TimeoutSec * float64(time.Second))
		}
		c = newStreamingClient(timeout)
	}
	return &AudioBridge{
		BaseProvider: BaseProvider{
			Model:   ModelInfo{ID: name, Object: "model", OwnedBy: "ai-gateway", Kind: "audio"},
			Tracker: tracker,
		},
		api:         api,
		pool:        p,
		client:      c,
		voice:       m.Voice,
		language:    m.Language,
		conv:        newAudioConverter(m.FFmpeg),
		wyomingDial: dialWyoming,
	}, nil
}

// PoolStatus exposes the bridge's upstream pool.
func (b *AudioBridge) PoolStatus() []pool.UpstreamStatus { return b.pool.Status() }

// errUnsupported marks a request the bridge cannot serve (a 400, never retried).
type errUnsupported struct{ msg string }

func (e errUnsupported) Error() string { return e.msg }

// statusError carries an upstream's own non-retryable answer.
type statusError struct {
	code int
	body []byte
	ct   string
}

func (e statusError) Error() string {
	return fmt.Sprintf("upstream answered %d: %s", e.code, truncate(string(e.body), 300))
}

// run admits an upstream from the pool and calls fn on it, failing over on transport
// errors and 5xx answers, and writes either fn's result or the last failure.
func (b *AudioBridge) run(w http.ResponseWriter, r *http.Request, kind string, fn func(ctx context.Context, upstream string) ([]byte, string, error)) {
	start := time.Now()
	tried := make(map[*pool.Upstream]struct{})
	var lastErr error
	lastStatus := http.StatusBadGateway
	var lastURL string
	for range b.pool.MaxAttempts() {
		u, done, err := b.pool.AdmitContext(r.Context(), tried)
		if err != nil {
			if errors.Is(err, pool.ErrBusy) {
				b.RecordUsage(r.Context(), kind, lastURL, http.StatusServiceUnavailable, start, 0, 0, 0, 0)
				WriteBusy(w, err.Error())
				return
			}
			break
		}
		tried[u] = struct{}{}
		lastURL = u.URL
		body, ct, err := fn(r.Context(), u.URL)
		done()
		if err == nil {
			b.pool.RecordSuccess(u)
			billable := b.RecordUsage(r.Context(), kind, u.URL, http.StatusOK, start, 0, 0, 0, 0)
			SetGatewayHeaders(w, b.Model.ID, u.URL, 0, billable)
			w.Header().Set("Content-Type", ct)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(body)
			return
		}
		if r.Context().Err() != nil {
			return
		}
		var unsup errUnsupported
		if errors.As(err, &unsup) {
			b.RecordUsage(r.Context(), kind, u.URL, http.StatusBadRequest, start, 0, 0, 0, 0)
			WriteError(w, http.StatusBadRequest, unsup.msg)
			return
		}
		var se statusError
		if errors.As(err, &se) && se.code < 500 {
			b.pool.RecordSuccess(u)
			b.RecordUsage(r.Context(), kind, u.URL, se.code, start, 0, 0, 0, 0)
			if se.ct != "" {
				w.Header().Set("Content-Type", se.ct)
			}
			w.WriteHeader(se.code)
			_, _ = w.Write(se.body)
			return
		}
		b.pool.RecordFailure(u)
		lastErr = err
		if errors.As(err, &se) {
			lastStatus = se.code
		} else {
			lastStatus = http.StatusBadGateway
		}
	}
	msg := "all upstreams failed"
	if lastErr != nil {
		msg = lastErr.Error()
	}
	b.RecordUsage(r.Context(), kind, lastURL, lastStatus, start, 0, 0, 0, 0)
	WriteError(w, lastStatus, msg)
}

// speechRequest is the OpenAI /v1/audio/speech body.
type speechRequest struct {
	Model          string  `json:"model"`
	Input          string  `json:"input"`
	Voice          string  `json:"voice"`
	ResponseFormat string  `json:"response_format"`
	Speed          float64 `json:"speed"`
	Language       string  `json:"language"`
}

// HandleAudioSpeech synthesizes speech through the bridged server and returns it in the
// requested response_format (mp3 when none is named, as OpenAI does).
func (b *AudioBridge) HandleAudioSpeech(w http.ResponseWriter, r *http.Request, rawBody []byte) {
	if !bridgeSpeech[b.api] {
		WriteError(w, http.StatusBadRequest, fmt.Sprintf("model %q (%s) does not support /v1/audio/speech", b.Model.ID, b.api))
		return
	}
	var req speechRequest
	if err := json.Unmarshal(rawBody, &req); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	if strings.TrimSpace(req.Input) == "" {
		WriteError(w, http.StatusBadRequest, "missing required field \"input\"")
		return
	}
	format := strings.ToLower(strings.TrimSpace(req.ResponseFormat))
	if format == "" {
		format = "mp3"
	}
	if !b.conv.canProduce(format) {
		WriteError(w, http.StatusBadRequest, fmt.Sprintf("response_format %q needs ffmpeg on the gateway host; this one serves %s", format, strings.Join(b.conv.producible(), ", ")))
		return
	}
	if req.Voice == "" {
		req.Voice = b.voice
	}
	if req.Language == "" {
		req.Language = b.language
	}
	b.run(w, r, "audio_speech", func(ctx context.Context, upstream string) ([]byte, string, error) {
		wav, err := b.synthesize(ctx, upstream, req)
		if err != nil {
			return nil, "", err
		}
		out, ct, err := b.conv.fromWAV(ctx, wav, format)
		if err != nil {
			return nil, "", errUnsupported{err.Error()}
		}
		return out, ct, nil
	})
}

// synthesize returns WAV audio for req from the bridged server.
func (b *AudioBridge) synthesize(ctx context.Context, upstream string, req speechRequest) ([]byte, error) {
	switch b.api {
	case "piper":
		body := map[string]any{"text": req.Input}
		if req.Voice != "" {
			body["voice"] = req.Voice
		}
		if req.Speed > 0 {
			body["length_scale"] = 1 / req.Speed
		}
		return b.httpAudio(ctx, http.MethodPost, strings.TrimSuffix(upstream, "/")+"/", body)
	case "coqui":
		q := url.Values{"text": {req.Input}}
		if req.Voice != "" {
			q.Set("speaker_id", req.Voice)
		}
		if req.Language != "" {
			q.Set("language_id", req.Language)
		}
		return b.httpAudio(ctx, http.MethodGet, strings.TrimSuffix(upstream, "/")+"/api/tts?"+q.Encode(), nil)
	case "xtts":
		body := map[string]any{"text": req.Input, "speaker_wav": req.Voice, "language": req.Language}
		if req.Language == "" {
			body["language"] = "en"
		}
		return b.httpAudio(ctx, http.MethodPost, strings.TrimSuffix(upstream, "/")+"/tts_to_audio/", body)
	case "wyoming":
		return b.wyomingSynthesize(ctx, upstream, req)
	}
	return nil, errUnsupported{fmt.Sprintf("audio_api %s does not synthesize speech", b.api)}
}

// httpAudio calls a speech server that answers with WAV audio.
func (b *AudioBridge) httpAudio(ctx context.Context, method, target string, body any) ([]byte, error) {
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("encode speech request: %w", err)
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, rdr)
	if err != nil {
		return nil, fmt.Errorf("build speech request: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := b.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("speech upstream %s: %w", target, err)
	}
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read speech from %s: %w", target, err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, statusError{code: resp.StatusCode, body: out, ct: resp.Header.Get("Content-Type")}
	}
	if _, perr := parseWAV(out); perr != nil {
		return nil, fmt.Errorf("upstream %s did not return WAV audio: %w", target, perr)
	}
	return out, nil
}

// sttRequest is the parsed OpenAI transcription/translation form.
type sttRequest struct {
	File           []byte
	FileName       string
	Language       string
	Prompt         string
	ResponseFormat string
	Temperature    string
}

func parseSTTForm(rawBody []byte, contentType string) (sttRequest, error) {
	var out sttRequest
	_, params, err := mime.ParseMediaType(contentType)
	if err != nil || params["boundary"] == "" {
		return out, errUnsupported{"expected multipart/form-data with a boundary"}
	}
	mr := multipart.NewReader(bytes.NewReader(rawBody), params["boundary"])
	for {
		part, perr := mr.NextPart()
		if perr == io.EOF {
			break
		}
		if perr != nil {
			return out, errUnsupported{"invalid multipart body: " + perr.Error()}
		}
		val, rerr := io.ReadAll(part)
		if rerr != nil {
			return out, errUnsupported{"invalid multipart body: " + rerr.Error()}
		}
		switch part.FormName() {
		case "file":
			out.File, out.FileName = val, part.FileName()
		case "language":
			out.Language = strings.TrimSpace(string(val))
		case "prompt":
			out.Prompt = string(val)
		case "response_format":
			out.ResponseFormat = strings.ToLower(strings.TrimSpace(string(val)))
		case "temperature":
			out.Temperature = strings.TrimSpace(string(val))
		}
	}
	if len(out.File) == 0 {
		return out, errUnsupported{"missing required form field \"file\""}
	}
	if out.ResponseFormat == "" {
		out.ResponseFormat = "json"
	}
	return out, nil
}

// HandleAudioMultipart transcribes (or translates to English) through the bridged server.
func (b *AudioBridge) HandleAudioMultipart(w http.ResponseWriter, r *http.Request, kind, path string, rawBody []byte, contentType string) {
	if !bridgeSTT[b.api] {
		WriteError(w, http.StatusBadRequest, fmt.Sprintf("model %q (%s) does not support %s", b.Model.ID, b.api, path))
		return
	}
	translate := strings.HasSuffix(path, "/translations")
	req, err := parseSTTForm(rawBody, contentType)
	if err != nil {
		WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Language == "" {
		req.Language = b.language
	}
	b.run(w, r, kind, func(ctx context.Context, upstream string) ([]byte, string, error) {
		switch b.api {
		case "whisper_cpp":
			return b.whisperCpp(ctx, upstream, req, translate)
		case "wyoming":
			if translate {
				return nil, "", errUnsupported{"audio_api wyoming does not translate; use /v1/audio/transcriptions"}
			}
			text, lang, err := b.wyomingTranscribe(ctx, upstream, req)
			if err != nil {
				return nil, "", err
			}
			return formatTranscript(text, lang, req.ResponseFormat)
		}
		return nil, "", errUnsupported{fmt.Sprintf("audio_api %s does not transcribe", b.api)}
	})
}

// whisperCpp forwards to whisper.cpp's POST /inference, which takes the same form
// fields and answers in the same response formats.
func (b *AudioBridge) whisperCpp(ctx context.Context, upstream string, req sttRequest, translate bool) ([]byte, string, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	name := req.FileName
	if name == "" {
		name = "audio.wav"
	}
	fw, err := mw.CreateFormFile("file", name)
	if err != nil {
		return nil, "", fmt.Errorf("build whisper.cpp form: %w", err)
	}
	_, _ = fw.Write(req.File)
	fields := map[string]string{"response_format": req.ResponseFormat, "temperature": req.Temperature, "language": req.Language, "prompt": req.Prompt}
	if translate {
		fields["translate"] = "true"
	}
	for k, v := range fields {
		if v != "" {
			_ = mw.WriteField(k, v)
		}
	}
	if err := mw.Close(); err != nil {
		return nil, "", fmt.Errorf("build whisper.cpp form: %w", err)
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(upstream, "/")+"/inference", &buf)
	if err != nil {
		return nil, "", fmt.Errorf("build whisper.cpp request: %w", err)
	}
	hreq.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := b.client.Do(hreq)
	if err != nil {
		return nil, "", fmt.Errorf("whisper.cpp upstream %s: %w", upstream, err)
	}
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, "", fmt.Errorf("read whisper.cpp answer: %w", err)
	}
	ct := resp.Header.Get("Content-Type")
	if resp.StatusCode != http.StatusOK {
		return nil, "", statusError{code: resp.StatusCode, body: out, ct: ct}
	}
	if ct == "" {
		ct = "application/json"
	}
	return out, ct, nil
}

// formatTranscript renders text in an OpenAI response_format a plain transcript can fill.
func formatTranscript(text, lang, format string) ([]byte, string, error) {
	switch format {
	case "json":
		b, _ := json.Marshal(map[string]any{"text": text})
		return b, "application/json", nil
	case "verbose_json":
		m := map[string]any{"task": "transcribe", "text": text}
		if lang != "" {
			m["language"] = lang
		}
		b, _ := json.Marshal(m)
		return b, "application/json", nil
	case "text":
		return []byte(text + "\n"), "text/plain; charset=utf-8", nil
	}
	return nil, "", errUnsupported{fmt.Sprintf("response_format %q needs timestamps, which this upstream does not give; use json, verbose_json or text", format)}
}

// pcm16 returns 16-bit PCM for audio: WAV is read as is, anything else goes through ffmpeg.
func (b *AudioBridge) pcm16(ctx context.Context, audio []byte) (wavInfo, error) {
	if info, err := parseWAV(audio); err == nil && info.Bits == 16 {
		return info, nil
	}
	if !b.conv.available() {
		return wavInfo{}, errUnsupported{"this upstream reads 16-bit PCM: send WAV audio, or install ffmpeg on the gateway host for other formats"}
	}
	wav, err := b.conv.toWAV16k(ctx, audio)
	if err != nil {
		return wavInfo{}, errUnsupported{"could not decode the audio: " + err.Error()}
	}
	return parseWAV(wav)
}

// schemeOK reports whether an upstream URL's scheme fits the bridge: tcp for Wyoming,
// http or https for the HTTP servers.
func schemeOK(want, got string) bool {
	if want == "http" {
		return got == "http" || got == "https"
	}
	return got == want
}
