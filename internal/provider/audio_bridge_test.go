// SPDX-License-Identifier: AGPL-3.0-or-later

package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ZephyrexDev/ai-gateway-go/internal/config"
	"github.com/ZephyrexDev/ai-gateway-go/internal/pool"
)

var testPCM = []byte{1, 0, 2, 0, 3, 0, 4, 0}

func testWAV(rate int) []byte { return buildWAV(testPCM, rate, 1, 16) }

func newBridge(t *testing.T, api string, upstreams ...string) *AudioBridge {
	t.Helper()
	b, err := NewAudioBridge("speech/test", config.ModelConfig{Kind: "audio", AudioAPI: api, Spec: pool.Spec{Upstreams: upstreams}, FFmpeg: "no-such-ffmpeg-binary"}, nil, nil)
	if err != nil {
		t.Fatalf("NewAudioBridge: %v", err)
	}
	return b
}

// stubFFmpeg makes b's converter report ffmpeg present and record what it was asked.
func stubFFmpeg(b *AudioBridge, out []byte, got *[]string) {
	b.conv.once.Do(func() {})
	b.conv.resolved = "ffmpeg-stub"
	b.conv.run = func(_ context.Context, _ string, args []string, _ []byte) ([]byte, error) {
		*got = args
		return out, nil
	}
}

func speech(t *testing.T, b *AudioBridge, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	b.HandleAudioSpeech(rec, httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/v1/audio/speech", strings.NewReader(body)), []byte(body))
	return rec
}

func sttForm(t *testing.T, file []byte, fields map[string]string) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("file", "a.wav")
	_, _ = fw.Write(file)
	for k, v := range fields {
		_ = mw.WriteField(k, v)
	}
	_ = mw.Close()
	return buf.Bytes(), mw.FormDataContentType()
}

func stt(t *testing.T, b *AudioBridge, path string, body []byte, ct string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	r := httptest.NewRequestWithContext(context.Background(), http.MethodPost, path, bytes.NewReader(body))
	b.HandleAudioMultipart(rec, r, "audio_transcription", path, body, ct)
	return rec
}

func TestWAVRoundTripAndStreamedSize(t *testing.T) {
	info, err := parseWAV(testWAV(22050))
	if err != nil || info.Rate != 22050 || info.Channels != 1 || info.Bits != 16 || !bytes.Equal(info.PCM, testPCM) {
		t.Fatalf("round trip: %+v %v", info, err)
	}
	streamed := testWAV(16000)
	copy(streamed[40:44], []byte{0xff, 0xff, 0xff, 0xff}) // ffmpeg's piped WAV has no data size
	if info, err := parseWAV(streamed); err != nil || !bytes.Equal(info.PCM, testPCM) {
		t.Fatalf("streamed: %+v %v", info, err)
	}
	if _, err := parseWAV([]byte("ID3 not a wav")); err == nil {
		t.Fatal("non-WAV accepted")
	}
}

func TestNewAudioBridgeRefusesBadConfig(t *testing.T) {
	cases := []config.ModelConfig{
		{Kind: "audio", AudioAPI: "festival", Spec: pool.Spec{Upstream: "http://x"}},
		{Kind: "audio", AudioAPI: "wyoming", Spec: pool.Spec{Upstream: "http://x:10300"}},
		{Kind: "audio", AudioAPI: "piper", Spec: pool.Spec{Upstream: "tcp://x:10200"}},
	}
	for _, m := range cases {
		if _, err := NewAudioBridge("m", m, nil, nil); err == nil {
			t.Errorf("%s with %s accepted", m.AudioAPI, m.Upstream)
		}
	}
}

func TestRegistryBuildsBridgeOnlyForNonOpenAIAudio(t *testing.T) {
	cfg := &config.GatewayConfig{Models: map[string]config.ModelConfig{
		"speaches/kokoro": {Kind: "audio", Spec: pool.Spec{Upstream: "http://s"}},
		"piper/amy":       {Kind: "audio", AudioAPI: "piper", Spec: pool.Spec{Upstream: "http://p"}},
	}}
	reg, err := BuildRegistry(cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if p, _ := reg.Get("speaches/kokoro"); p == nil {
		t.Fatal("no speaches model")
	} else if _, ok := p.(*OpenAICompat); !ok {
		t.Errorf("default audio is %T, want *OpenAICompat", p)
	}
	if p, _ := reg.Get("piper/amy"); p == nil {
		t.Fatal("no piper model")
	} else if _, ok := p.(*AudioBridge); !ok {
		t.Errorf("piper is %T, want *AudioBridge", p)
	}
}

func TestPiperSpeechWAVAndMP3(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/" {
			t.Errorf("piper got %s %s", r.Method, r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write(testWAV(22050))
	}))
	defer srv.Close()
	b := newBridge(t, "piper", srv.URL)
	b.voice = "en_US-amy-medium"

	rec := speech(t, b, `{"model":"speech/test","input":"hello","response_format":"wav","speed":2}`)
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "audio/wav" || !bytes.Equal(rec.Body.Bytes(), testWAV(22050)) {
		t.Fatalf("wav: %d %s", rec.Code, rec.Body.String())
	}
	if got["text"] != "hello" || got["voice"] != "en_US-amy-medium" || got["length_scale"] != 0.5 {
		t.Errorf("piper body: %v", got)
	}

	if rec := speech(t, b, `{"model":"speech/test","input":"hello"}`); rec.Code != 400 || !strings.Contains(rec.Body.String(), "needs ffmpeg") {
		t.Errorf("mp3 without ffmpeg: %d %s", rec.Code, rec.Body.String())
	}
	var args []string
	stubFFmpeg(b, []byte("MP3DATA"), &args)
	rec = speech(t, b, `{"model":"speech/test","input":"hello"}`)
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "audio/mpeg" || rec.Body.String() != "MP3DATA" {
		t.Fatalf("mp3: %d %q", rec.Code, rec.Body.String())
	}
	if !strings.Contains(strings.Join(args, " "), "-f mp3") {
		t.Errorf("ffmpeg args: %v", args)
	}
}

func TestPCMWithoutFFmpegNeeds24kMono(t *testing.T) {
	rate := 24000
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(testWAV(rate)) }))
	defer srv.Close()
	b := newBridge(t, "piper", srv.URL)
	if rec := speech(t, b, `{"input":"x","response_format":"pcm"}`); rec.Code != 200 || !bytes.Equal(rec.Body.Bytes(), testPCM) {
		t.Fatalf("pcm 24k: %d %q", rec.Code, rec.Body.String())
	}
	rate = 22050
	if rec := speech(t, b, `{"input":"x","response_format":"pcm"}`); rec.Code != 400 || !strings.Contains(rec.Body.String(), "24 kHz") {
		t.Fatalf("pcm 22k: %d %s", rec.Code, rec.Body.String())
	}
}

func TestCoquiAndXTTSSpeech(t *testing.T) {
	var coquiQuery string
	coqui := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/tts" {
			t.Errorf("coqui got %s %s", r.Method, r.URL.Path)
		}
		coquiQuery = r.URL.RawQuery
		_, _ = w.Write(testWAV(22050))
	}))
	defer coqui.Close()
	if rec := speech(t, newBridge(t, "coqui", coqui.URL), `{"input":"hi there","voice":"p225","language":"en","response_format":"wav"}`); rec.Code != 200 {
		t.Fatalf("coqui: %d %s", rec.Code, rec.Body.String())
	}
	if coquiQuery != "language_id=en&speaker_id=p225&text=hi+there" {
		t.Errorf("coqui query: %s", coquiQuery)
	}

	var xbody map[string]any
	xtts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/tts_to_audio/" {
			t.Errorf("xtts got %s %s", r.Method, r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&xbody)
		_, _ = w.Write(testWAV(24000))
	}))
	defer xtts.Close()
	if rec := speech(t, newBridge(t, "xtts", xtts.URL), `{"input":"hi","voice":"female","response_format":"wav"}`); rec.Code != 200 {
		t.Fatalf("xtts: %d %s", rec.Code, rec.Body.String())
	}
	if xbody["text"] != "hi" || xbody["speaker_wav"] != "female" || xbody["language"] != "en" {
		t.Errorf("xtts body: %v", xbody)
	}
}

func TestSpeechFailsOverAndPassesClientErrors(t *testing.T) {
	var badHits atomic.Int32
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		badHits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer bad.Close()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(testWAV(22050)) }))
	defer good.Close()
	b := newBridge(t, "piper", bad.URL, good.URL)
	for range 3 {
		if rec := speech(t, b, `{"input":"x","response_format":"wav"}`); rec.Code != 200 {
			t.Fatalf("failover: %d %s", rec.Code, rec.Body.String())
		}
	}
	if badHits.Load() == 0 {
		t.Log("the pool never picked the failing upstream first")
	}

	notFound := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"detail":"voice not found"}`))
	}))
	defer notFound.Close()
	if rec := speech(t, newBridge(t, "piper", notFound.URL), `{"input":"x","response_format":"wav"}`); rec.Code != 404 || !strings.Contains(rec.Body.String(), "voice not found") {
		t.Fatalf("404 passthrough: %d %s", rec.Code, rec.Body.String())
	}
}

func TestBridgeRefusesWhatItsAPICannotDo(t *testing.T) {
	if rec := speech(t, newBridge(t, "whisper_cpp", "http://127.0.0.1:1"), `{"input":"x"}`); rec.Code != 400 {
		t.Errorf("whisper_cpp speech: %d", rec.Code)
	}
	body, ct := sttForm(t, testWAV(16000), nil)
	if rec := stt(t, newBridge(t, "piper", "http://127.0.0.1:1"), "/v1/audio/transcriptions", body, ct); rec.Code != 400 {
		t.Errorf("piper transcription: %d", rec.Code)
	}
	if rec := speech(t, newBridge(t, "piper", "http://127.0.0.1:1"), `{"input":"x","response_format":"ogg"}`); rec.Code != 400 {
		t.Errorf("unknown format: %d", rec.Code)
	}
	if rec := speech(t, newBridge(t, "piper", "http://127.0.0.1:1"), `{"input":""}`); rec.Code != 400 {
		t.Errorf("empty input: %d", rec.Code)
	}
}

func TestWhisperCppTranscribeAndTranslate(t *testing.T) {
	var fields map[string]string
	var fileLen int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/inference" {
			t.Errorf("whisper.cpp got %s", r.URL.Path)
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Fatal(err)
		}
		fields = map[string]string{}
		for k, v := range r.MultipartForm.Value {
			fields[k] = v[0]
		}
		f, _, _ := r.FormFile("file")
		raw, _ := io.ReadAll(f)
		fileLen = len(raw)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"text":" hello world"}`))
	}))
	defer srv.Close()
	b := newBridge(t, "whisper_cpp", srv.URL)
	body, ct := sttForm(t, testWAV(16000), map[string]string{"model": "speech/test", "language": "en", "temperature": "0.2"})
	rec := stt(t, b, "/v1/audio/transcriptions", body, ct)
	if rec.Code != 200 || rec.Body.String() != `{"text":" hello world"}` {
		t.Fatalf("transcribe: %d %s", rec.Code, rec.Body.String())
	}
	if fields["language"] != "en" || fields["temperature"] != "0.2" || fields["response_format"] != "json" || fields["translate"] != "" || fileLen != len(testWAV(16000)) {
		t.Errorf("transcribe fields: %v (file %d)", fields, fileLen)
	}
	if rec := stt(t, b, "/v1/audio/translations", body, ct); rec.Code != 200 || fields["translate"] != "true" {
		t.Errorf("translate: %d %v", rec.Code, fields)
	}
}

// fakeWyoming serves one connection per call with handle.
func fakeWyoming(t *testing.T, handle func(s *wyomingStream)) string {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				s := newWyomingStream(c)
				defer func() { _ = s.Close() }()
				handle(s)
			}()
		}
	}()
	return "tcp://" + ln.Addr().String()
}

func TestWyomingSynthesize(t *testing.T) {
	gotText := make(chan wyomingEvent, 1)
	addr := fakeWyoming(t, func(s *wyomingStream) {
		ev, err := s.ReadEvent()
		if err != nil {
			return
		}
		gotText <- ev
		f := map[string]any{"rate": 22050, "width": 2, "channels": 1}
		_ = s.WriteEvent(wyomingEvent{Type: "audio-start", Data: f})
		_ = s.WriteEvent(wyomingEvent{Type: "audio-chunk", Data: f, Payload: testPCM[:4]})
		_ = s.WriteEvent(wyomingEvent{Type: "audio-chunk", Data: f, Payload: testPCM[4:]})
		_ = s.WriteEvent(wyomingEvent{Type: "audio-stop"})
	})
	b := newBridge(t, "wyoming", addr)
	rec := speech(t, b, `{"input":"good morning","voice":"en_GB-alan-low","response_format":"wav"}`)
	if rec.Code != 200 || !bytes.Equal(rec.Body.Bytes(), testWAV(22050)) {
		t.Fatalf("synthesize: %d %q", rec.Code, rec.Body.String())
	}
	ev := <-gotText
	voice, _ := ev.Data["voice"].(map[string]any)
	if ev.Type != "synthesize" || ev.Data["text"] != "good morning" || voice["name"] != "en_GB-alan-low" {
		t.Errorf("synthesize event: %+v", ev)
	}
}

func TestWyomingTranscribe(t *testing.T) {
	type got struct {
		types []string
		pcm   []byte
		lang  any
	}
	seen := make(chan got, 1)
	addr := fakeWyoming(t, func(s *wyomingStream) {
		var g got
		for {
			ev, err := s.ReadEvent()
			if err != nil {
				return
			}
			g.types = append(g.types, ev.Type)
			switch ev.Type {
			case "transcribe":
				g.lang = ev.Data["language"]
			case "audio-chunk":
				g.pcm = append(g.pcm, ev.Payload...)
			case "audio-stop":
				select {
				case seen <- g:
				default:
				}
				_ = s.WriteEvent(wyomingEvent{Type: "transcript", Data: map[string]any{"text": "turn on the lights"}})
				return
			}
		}
	})
	b := newBridge(t, "wyoming", addr)
	body, ct := sttForm(t, testWAV(16000), map[string]string{"language": "en", "response_format": "verbose_json"})
	rec := stt(t, b, "/v1/audio/transcriptions", body, ct)
	if rec.Code != 200 || rec.Body.String() != `{"language":"en","task":"transcribe","text":"turn on the lights"}` {
		t.Fatalf("transcribe: %d %s", rec.Code, rec.Body.String())
	}
	g := <-seen
	if strings.Join(g.types, ",") != "transcribe,audio-start,audio-chunk,audio-stop" || !bytes.Equal(g.pcm, testPCM) || g.lang != "en" {
		t.Errorf("events: %+v", g)
	}

	if rec := stt(t, b, "/v1/audio/translations", body, ct); rec.Code != 400 {
		t.Errorf("wyoming translation: %d", rec.Code)
	}
	mp3, mct := sttForm(t, []byte("ID3 mp3 bytes"), nil)
	if rec := stt(t, b, "/v1/audio/transcriptions", mp3, mct); rec.Code != 400 || !strings.Contains(rec.Body.String(), "WAV") {
		t.Errorf("mp3 without ffmpeg: %d %s", rec.Code, rec.Body.String())
	}
	srt, sct := sttForm(t, testWAV(16000), map[string]string{"response_format": "srt"})
	if rec := stt(t, b, "/v1/audio/transcriptions", srt, sct); rec.Code != 400 {
		t.Errorf("srt: %d", rec.Code)
	}
}
