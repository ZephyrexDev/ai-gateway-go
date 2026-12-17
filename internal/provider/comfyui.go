// SPDX-License-Identifier: AGPL-3.0-or-later

package provider

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/JamesonRGrieve/ai-gateway-go/internal/config"
)

const (
	comfyPollInterval = 1 * time.Second
	comfyGenTimeout   = 10 * time.Minute
)

// ComfyUI translates OpenAI /v1/images/generations into ComfyUI workflow
// submissions, polling /history/<id> and fetching output images via /view.
type ComfyUI struct {
	BaseProvider
	comfyURL   string
	checkpoint string
	bindings   map[string][]string
	defaults   map[string]any
	graph      map[string]any
	client     *http.Client
	pollEvery  time.Duration
	genTimeout time.Duration
}

// NewComfyUI loads the workflow template and builds a ComfyUI image provider.
func NewComfyUI(name string, m config.ModelConfig, baseDir, workflowsDir string, httpClient *http.Client) (*ComfyUI, error) {
	if strings.TrimSpace(m.ComfyUIURL) == "" {
		return nil, fmt.Errorf("comfyui model %q requires comfyui_url", name)
	}
	if strings.TrimSpace(m.Workflow) == "" {
		return nil, fmt.Errorf("comfyui model %q requires workflow", name)
	}
	wfPath := m.Workflow
	if !filepath.IsAbs(wfPath) {
		dir := workflowsDir
		if dir == "" {
			dir = filepath.Join(baseDir, "workflows")
		} else if !filepath.IsAbs(dir) {
			dir = filepath.Join(baseDir, dir)
		}
		wfPath = filepath.Join(dir, wfPath)
	}
	raw, err := os.ReadFile(wfPath)
	if err != nil {
		return nil, fmt.Errorf("workflow %s: %w", wfPath, err)
	}
	var graph map[string]any
	if err := json.Unmarshal(raw, &graph); err != nil {
		return nil, fmt.Errorf("workflow %s parse: %w", wfPath, err)
	}
	c := httpClient
	if c == nil {
		timeout := 60 * time.Second
		if m.TimeoutSec > 0 {
			timeout = time.Duration(m.TimeoutSec * float64(time.Second))
		}
		c = &http.Client{Timeout: timeout}
	}
	return &ComfyUI{
		BaseProvider: BaseProvider{
			Model: ModelInfo{ID: name, Object: "model", OwnedBy: "comfyui", Kind: "comfyui"},
		},
		comfyURL:   strings.TrimRight(m.ComfyUIURL, "/"),
		checkpoint: m.Checkpoint,
		bindings:   m.Bindings,
		defaults:   m.Defaults,
		graph:      graph,
		client:     c,
		pollEvery:  comfyPollInterval,
		genTimeout: comfyGenTimeout,
	}, nil
}

func deepCopyMap(v map[string]any) map[string]any {
	b, _ := json.Marshal(v)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return out
}

func setBinding(graph map[string]any, binding []string, value any) {
	if len(binding) != 2 {
		return
	}
	node, ok := graph[binding[0]].(map[string]any)
	if !ok {
		return
	}
	inputs, ok := node["inputs"].(map[string]any)
	if !ok {
		return
	}
	inputs[binding[1]] = value
}

func parseImageSize(size string) (int, int) {
	if size == "" || size == "auto" {
		return 1024, 1024
	}
	parts := strings.SplitN(strings.ToLower(size), "x", 2)
	if len(parts) == 2 {
		w, e1 := strconv.Atoi(strings.TrimSpace(parts[0]))
		h, e2 := strconv.Atoi(strings.TrimSpace(parts[1]))
		if e1 == nil && e2 == nil && w > 0 && h > 0 {
			return w, h
		}
	}
	return 1024, 1024
}

func randomSeed() int64 {
	n, err := rand.Int(rand.Reader, big.NewInt(1<<48))
	if err != nil {
		return time.Now().UnixNano() & ((1 << 48) - 1)
	}
	return n.Int64()
}

func (c *ComfyUI) buildGraph(prompt, negative string, width, height int, seed int64) map[string]any {
	g := deepCopyMap(c.graph)
	if bd, ok := c.bindings["positive"]; ok {
		setBinding(g, bd, prompt)
	}
	if bd, ok := c.bindings["negative"]; ok {
		neg := negative
		if neg == "" {
			if dn, ok := c.defaults["negative"].(string); ok {
				neg = dn
			}
		}
		setBinding(g, bd, neg)
	}
	if bd, ok := c.bindings["checkpoint"]; ok && c.checkpoint != "" {
		setBinding(g, bd, c.checkpoint)
	}
	if bd, ok := c.bindings["seed"]; ok {
		setBinding(g, bd, seed)
	}
	if bd, ok := c.bindings["width"]; ok {
		setBinding(g, bd, width)
	}
	if bd, ok := c.bindings["height"]; ok {
		setBinding(g, bd, height)
	}
	for _, key := range []string{"steps", "cfg", "sampler", "scheduler", "denoise"} {
		if bd, ok := c.bindings[key]; ok {
			if dv, ok := c.defaults[key]; ok {
				setBinding(g, bd, dv)
			}
		}
	}
	return g
}

func (c *ComfyUI) comfyDo(ctx context.Context, method, path string, body any, out any) error {
	var rdr io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.comfyURL+path, rdr)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return fmt.Errorf("comfyui %s %s -> %d: %s", method, path, resp.StatusCode, truncate(string(data), 300))
	}
	if out != nil {
		return json.Unmarshal(data, out)
	}
	return nil
}

func (c *ComfyUI) comfyView(ctx context.Context, filename, subfolder, ftype string) ([]byte, error) {
	q := url.Values{"filename": {filename}, "subfolder": {subfolder}, "type": {ftype}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.comfyURL+"/view?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("comfyui /view -> %d", resp.StatusCode)
	}
	return io.ReadAll(resp.Body)
}

func (c *ComfyUI) waitForOutputs(ctx context.Context, promptID string) (map[string]any, error) {
	deadline := time.Now().Add(c.genTimeout)
	for time.Now().Before(deadline) {
		var hist map[string]struct {
			Outputs map[string]any `json:"outputs"`
		}
		if err := c.comfyDo(ctx, http.MethodGet, "/history/"+promptID, nil, &hist); err != nil {
			return nil, err
		}
		if h, ok := hist[promptID]; ok && len(h.Outputs) > 0 {
			return h.Outputs, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(c.pollEvery):
		}
	}
	return nil, fmt.Errorf("comfyui did not finish prompt %s within %s", promptID, c.genTimeout)
}

type imageGenRequest struct {
	Model          string `json:"model"`
	Prompt         string `json:"prompt"`
	Negative       string `json:"negative_prompt"`
	N              int    `json:"n"`
	Size           string `json:"size"`
	Seed           *int64 `json:"seed"`
	ResponseFormat string `json:"response_format"`
}

// HandleImages serves POST /v1/images/generations for this ComfyUI workflow model.
func (c *ComfyUI) HandleImages(w http.ResponseWriter, r *http.Request, rawBody []byte) {
	var req imageGenRequest
	if err := json.Unmarshal(rawBody, &req); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if req.Prompt == "" {
		WriteError(w, http.StatusBadRequest, "'prompt' is required")
		return
	}
	if req.N <= 0 {
		req.N = 1
	}
	width, height := parseImageSize(req.Size)
	var images [][]byte
	for i := range req.N {
		s := randomSeed()
		if req.Seed != nil {
			s = (*req.Seed + int64(i)) & ((1 << 48) - 1)
		}
		g := c.buildGraph(req.Prompt, req.Negative, width, height, s)
		var sub struct {
			PromptID string `json:"prompt_id"`
		}
		if err := c.comfyDo(r.Context(), http.MethodPost, "/prompt", map[string]any{"prompt": g}, &sub); err != nil {
			slog.Error("comfyui submit failed", "model", c.Model.ID, "err", err)
			WriteError(w, http.StatusBadGateway, fmt.Sprintf("generation failed: %v", err))
			return
		}
		outputs, err := c.waitForOutputs(r.Context(), sub.PromptID)
		if err != nil {
			if r.Context().Err() != nil {
				return
			}
			slog.Error("comfyui poll failed", "model", c.Model.ID, "err", err)
			WriteError(w, http.StatusBadGateway, fmt.Sprintf("generation failed: %v", err))
			return
		}
		for _, node := range outputs {
			nm, _ := node.(map[string]any)
			imgs, _ := nm["images"].([]any)
			for _, iv := range imgs {
				im, _ := iv.(map[string]any)
				if t, _ := im["type"].(string); t == "temp" {
					continue
				}
				fn, _ := im["filename"].(string)
				sf, _ := im["subfolder"].(string)
				tp, _ := im["type"].(string)
				if tp == "" {
					tp = "output"
				}
				data, err := c.comfyView(r.Context(), fn, sf, tp)
				if err != nil {
					WriteError(w, http.StatusBadGateway, fmt.Sprintf("generation failed: %v", err))
					return
				}
				images = append(images, data)
			}
		}
	}
	data := make([]map[string]any, 0, len(images))
	for _, img := range images {
		data = append(data, map[string]any{"b64_json": base64.StdEncoding.EncodeToString(img)})
	}
	WriteJSON(w, http.StatusOK, map[string]any{"created": time.Now().Unix(), "data": data})
}
