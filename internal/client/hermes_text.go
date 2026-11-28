package client

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/oujinhaoai/lantai/internal/contract/digest"
)

//go:embed hermes_text.py
var hermesTextBridge []byte

// HermesTextConfig selects a trusted local Python and a separately prepared
// Hermes source copy. It is an operator configuration, never a task parameter.
// This first adapter only supports a loopback OpenAI-compatible model endpoint.
type HermesTextConfig struct {
	Python      string `json:"python"`
	Source      string `json:"source"`
	Model       string `json:"model"`
	ProviderURL string `json:"provider_url"`
}

type HermesTextBackend struct {
	config   HermesTextConfig
	identity digest.Digest
}

func NewHermesTextBackend(ctx context.Context, cfg HermesTextConfig) (*HermesTextBackend, error) {
	if !filepath.IsAbs(cfg.Python) || !filepath.IsAbs(cfg.Source) || cfg.Model == "" || len(cfg.Model) > 128 || strings.ContainsAny(cfg.Model, "\r\n\x00") {
		return nil, runnerInvalid("explicit Python, Hermes source copy and model required")
	}
	u, err := url.Parse(cfg.ProviderURL)
	if err != nil || u.Scheme != "http" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "/v1" || u.Port() == "" {
		return nil, runnerInvalid("Hermes adapter requires a fixed loopback HTTP /v1 model endpoint")
	}
	ip := net.ParseIP(u.Hostname())
	if ip == nil || !ip.IsLoopback() {
		return nil, runnerInvalid("Hermes model endpoint must be a literal loopback address")
	}
	// Refuse a project dotenv rather than loading an installed profile's secrets.
	if _, e := os.Lstat(filepath.Join(cfg.Source, ".env")); !errors.Is(e, os.ErrNotExist) {
		return nil, runnerInvalid("Hermes source copy must not contain .env")
	}
	st, e := os.Lstat(filepath.Join(cfg.Source, "run_agent.py"))
	if e != nil || !st.Mode().IsRegular() {
		return nil, runnerInvalid("missing regular Hermes run_agent.py")
	}
	entryHash, _, e := HashFile(ctx, filepath.Join(cfg.Source, "run_agent.py"))
	if e != nil {
		return nil, e
	}
	pythonHash, _, e := HashFile(ctx, cfg.Python)
	if e != nil {
		return nil, e
	}
	// This is an adapter entry fingerprint, not whole-package attestation.
	raw, _ := json.Marshal([]string{string(digest.Of(hermesTextBridge)), entryHash, pythonHash, cfg.Model, cfg.ProviderURL})
	return &HermesTextBackend{config: cfg, identity: digest.Of(raw)}, nil
}

func (h *HermesTextBackend) Identity() digest.Digest { return h.identity }

type boundedTextOutput struct {
	buf bytes.Buffer
	max int
}

func (b *boundedTextOutput) Write(p []byte) (int, error) {
	if len(p) > b.max-b.buf.Len() {
		return 0, errors.New("client: Hermes output exceeds limit")
	}
	return b.buf.Write(p)
}

func (h *HermesTextBackend) GenerateText(ctx context.Context, brief string, maxBytes int64) (TextProductionResult, error) {
	// Recheck the fingerprint before every call; a changed entry cannot silently
	// run under the old plan. The source copy and Python remain trusted local code.
	current, err := NewHermesTextBackend(ctx, h.config)
	if err != nil || current.identity != h.identity {
		return TextProductionResult{Stopped: true}, runnerInvalid("Hermes adapter entry changed")
	}
	scratch, err := os.MkdirTemp("", "lantai-hermes-text-")
	if err != nil {
		return TextProductionResult{Stopped: true}, err
	}
	defer os.RemoveAll(scratch)
	home, profile := filepath.Join(scratch, "home"), filepath.Join(scratch, "profile")
	for _, dir := range []string{home, profile} {
		if err = os.Mkdir(dir, 0700); err != nil {
			return TextProductionResult{Stopped: true}, err
		}
	}
	script := filepath.Join(scratch, "bridge.py")
	if err = os.WriteFile(script, hermesTextBridge, 0600); err != nil {
		return TextProductionResult{Stopped: true}, err
	}
	input, _ := json.Marshal(map[string]any{"brief": brief, "max_bytes": maxBytes})
	cmd := exec.CommandContext(ctx, h.config.Python, "-I", "-B", script, h.config.Source, h.config.Model, h.config.ProviderURL)
	cmd.Dir = scratch
	// No inherited Lantai credentials, provider keys, proxies or Hermes profile.
	cmd.Env = []string{"HOME=" + home, "HERMES_HOME=" + profile, "TMPDIR=" + scratch, "LANG=en_US.UTF-8"}
	cmd.Stdin = bytes.NewReader(input)
	output := &boundedTextOutput{max: int(maxBytes)*6 + 1024}
	cmd.Stdout = output
	cmd.Stderr = io.Discard
	if err = cmd.Run(); err != nil {
		// A process error does not prove the model request had no effect.
		return TextProductionResult{}, fmt.Errorf("client: Hermes completion unconfirmed: %w", err)
	}
	var out struct {
		Text string `json:"text"`
	}
	decoder := json.NewDecoder(bytes.NewReader(output.buf.Bytes()))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&out); err != nil || decoder.Decode(new(any)) != io.EOF || int64(len(out.Text)) > maxBytes || strings.TrimSpace(out.Text) == "" {
		return TextProductionResult{}, runnerInvalid("Hermes result was not a single bounded text document")
	}
	return TextProductionResult{Text: out.Text, Stopped: true}, nil
}
