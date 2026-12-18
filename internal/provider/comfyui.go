// SPDX-License-Identifier: AGPL-3.0-or-later

package provider

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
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
	"github.com/JamesonRGrieve/ai-gateway-go/internal/pool"
	"github.com/JamesonRGrieve/ai-gateway-go/internal/usage"
)

const (
	comfyPollInterval = 1 * time.Second
	comfyGenTimeout   = 10 * time.Minute
)

// ComfyUI translates OpenAI /v1/images/generations into ComfyUI workflow
// submissions across a tiered Pool (single or multi-GPU ComfyUI nodes).
type ComfyUI struct {
	BaseProvider
	pool       *pool.Pool
	checkpoint string
	bindings   map[string][]string
	defaults   map[string]any
	graph      map[string]any
	client     *http.Client
	pollEvery  time.Duration
	genTimeout time.Duration
}

// NewComfyUI loads the workflow template and builds a pooled ComfyUI image provider.
func NewComfyUI(name string, m config.ModelConfig, baseDir, workflowsDir string, httpClient *http.Client, tracker *usage.Tracker) (*ComfyUI, error) {
	spec := m.Spec
	if spec.Upstream == "" && len(spec.Upstreams) == 0 && len(spec.Tiers) == 0 {
		if strings.TrimSpace(m.ComfyUIURL) == "" {
			return nil, fmt.Errorf("comfyui model %q requires comfyui_url or upstream(s)/tiers", name)
		}
		spec.Upstream = m.ComfyUIURL
	}
	p, err := pool.New(spec)
	if err != nil {
		return nil, fmt.Errorf("comfyui pool: %w", err)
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
			Model:   ModelInfo{ID: name, Object: "model", OwnedBy: "comfyui", Kind: "comfyui"},
			Tracker: tracker,
		},
		pool:       p,
		checkpoint: m.Checkpoint,
		bindings:   m.Bindings,
		defaults:   m.Defaults,
		graph:      graph,
		client:     c,
		pollEvery:  comfyPollInterval,
		genTimeout: comfyGenTimeout,
	}, nil
}

// PoolStatus returns live upstream ComfyUI node status.
func (c *ComfyUI) PoolStatus() []pool.UpstreamStatus { return c.pool.Status() }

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

func (c *ComfyUI) comfyDo(ctx context.Context, baseURL, method, path string, body any, out any) error {
	var rdr io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, baseURL+path, rdr)
	if err != nil {
		return fmt.Errorf("build comfyui request: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("comfyui %s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return fmt.Errorf("comfyui %s %s -> %d: %s", method, path, resp.StatusCode, truncate(string(data), 300))
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("decode comfyui %s response: %w", path, err)
		}
	}
	return nil
}

func (c *ComfyUI) comfyView(ctx context.Context, baseURL, filename, subfolder, ftype string) ([]byte, error) {
	q := url.Values{"filename": {filename}, "subfolder": {subfolder}, "type": {ftype}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/view?"+q.Encode(), nil)
	if err != nil {
		return nil, fmt.Errorf("build comfyui /view request: %w", err)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("comfyui /view request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("comfyui /view -> %d", resp.StatusCode)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read comfyui /view body: %w", err)
	}
	return data, nil
}

func (c *ComfyUI) waitForOutputs(ctx context.Context, baseURL, promptID string) (map[string]any, error) {
	deadline := time.Now().Add(c.genTimeout)
	for time.Now().Before(deadline) {
		var hist map[string]struct {
			Outputs map[string]any `json:"outputs"`
		}
		if err := c.comfyDo(ctx, baseURL, http.MethodGet, "/history/"+promptID, nil, &hist); err != nil {
			return nil, err
		}
		if h, ok := hist[promptID]; ok && len(h.Outputs) > 0 {
			return h.Outputs, nil
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("comfyui poll cancelled: %w", ctx.Err())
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

func (c *ComfyUI) runOne(ctx context.Context, g map[string]any) ([][]byte, string, error) {
	tried := make(map[*pool.Upstream]struct{})
	maxAttempts := c.pool.MaxAttempts()
	var lastErr error
	var lastURL string

	for range maxAttempts {
		u, done, err := c.pool.AdmitContext(ctx, tried)
		if err != nil {
			return nil, lastURL, fmt.Errorf("comfyui admit: %w", err)
		}
		tried[u] = struct{}{}
		lastURL = u.URL

		var sub struct {
			PromptID string `json:"prompt_id"`
		}
		if err := c.comfyDo(ctx, u.URL, http.MethodPost, "/prompt", map[string]any{"prompt": g}, &sub); err != nil {
			done()
			if ctx.Err() != nil {
				return nil, u.URL, err
			}
			c.pool.RecordFailure(u)
			lastErr = err
			continue
		}
		outputs, err := c.waitForOutputs(ctx, u.URL, sub.PromptID)
		if err != nil {
			done()
			if ctx.Err() != nil {
				return nil, u.URL, err
			}
			c.pool.RecordFailure(u)
			lastErr = err
			continue
		}
		var imgs [][]byte
		var viewErr error
		for _, node := range outputs {
			nm, _ := node.(map[string]any)
			arr, _ := nm["images"].([]any)
			for _, iv := range arr {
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
				data, err := c.comfyView(ctx, u.URL, fn, sf, tp)
				if err != nil {
					viewErr = err
					break
				}
				imgs = append(imgs, data)
			}
			if viewErr != nil {
				break
			}
		}
		done()
		if viewErr != nil {
			c.pool.RecordFailure(u)
			lastErr = viewErr
			continue
		}
		c.pool.RecordSuccess(u)
		return imgs, u.URL, nil
	}
	return nil, lastURL, lastErr
}

// HandleImages serves POST /v1/images/generations for this ComfyUI workflow model.
func (c *ComfyUI) HandleImages(w http.ResponseWriter, r *http.Request, rawBody []byte) {
	start := time.Now()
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
	var lastURL string
	for i := range req.N {
		s := randomSeed()
		if req.Seed != nil {
			s = (*req.Seed + int64(i)) & ((1 << 48) - 1)
		}
		g := c.buildGraph(req.Prompt, req.Negative, width, height, s)
		batch, upURL, err := c.runOne(r.Context(), g)
		lastURL = upURL
		if err != nil {
			if errors.Is(err, pool.ErrBusy) {
				c.RecordUsage(r.Context(), "images", lastURL, http.StatusServiceUnavailable, start, 0, 0, 0, 0)
				WriteBusy(w, err.Error())
				return
			}
			if r.Context().Err() != nil {
				return
			}
			slog.Error("comfyui generation failed", "model", c.Model.ID, "err", err)
			c.RecordUsage(r.Context(), "images", lastURL, http.StatusBadGateway, start, 0, 0, 0, 0)
			WriteError(w, http.StatusBadGateway, fmt.Sprintf("generation failed: %v", err))
			return
		}
		images = append(images, batch...)
	}
	c.RecordUsage(r.Context(), "images", lastURL, http.StatusOK, start, 0, 0, 0, int64(len(images)))
	data := make([]map[string]any, 0, len(images))
	for _, img := range images {
		data = append(data, map[string]any{"b64_json": base64.StdEncoding.EncodeToString(img)})
	}
	WriteJSON(w, http.StatusOK, map[string]any{"created": time.Now().Unix(), "data": data})
}
