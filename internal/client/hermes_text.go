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
	"strconv"
	"strings"
	"time"

	"github.com/oujinhaoai/lantai/internal/contract/digest"
)

//go:embed hermes_text.py
var hermesTextBridge []byte

// HermesTextConfig selects a trusted local Python and a separately prepared
// Hermes source copy. It is an operator configuration, never a task parameter.
// This first adapter only supports a loopback OpenAI-compatible model endpoint.
type HermesTextConfig struct {
	Python         string `json:"python"`
	Source         string `json:"source"`
	Model          string `json:"model"`
	ProviderURL    string `json:"provider_url"`
	SyntheticProbe bool   `json:"synthetic_probe,omitempty"`
}

const HermesSyntheticBrief = "Write one sentence about a fictional paper boat floating on a quiet pond."

const hermesSyntheticModel = "gpt-6.2-sol"

type HermesTextBackend struct {
	config   HermesTextConfig
	identity digest.Digest
}

func NewHermesTextBackend(ctx context.Context, cfg HermesTextConfig) (*HermesTextBackend, error) {
	if !filepath.IsAbs(cfg.Python) || !filepath.IsAbs(cfg.Source) || cfg.Model == "" || len(cfg.Model) > 128 || strings.ContainsAny(cfg.Model, "\r\n\x00") {
		return nil, runnerInvalid("explicit Python, Hermes source copy and model required")
	}
	if cfg.SyntheticProbe && cfg.Model != hermesSyntheticModel {
		return nil, runnerInvalid("synthetic probe requires gpt-6.2-sol")
	}
	u, err := url.Parse(cfg.ProviderURL)
	if err != nil || u.Scheme != "http" || u.User != nil || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" || u.EscapedPath() != "/v1" || u.Port() == "" {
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
	raw, _ := json.Marshal([]string{string(digest.Of(hermesTextBridge)), entryHash, pythonHash, cfg.Model, cfg.ProviderURL, strconv.FormatBool(cfg.SyntheticProbe)})
	return &HermesTextBackend{config: cfg, identity: digest.Of(raw)}, nil
}

func (h *HermesTextBackend) Identity() digest.Digest { return h.identity }

func (h *HermesTextBackend) checkPlan(c *Client, p TextProductionPlan) error {
	if h.config.SyntheticProbe {
		ip := net.ParseIP(c.base.Hostname())
		if ip == nil || !ip.IsLoopback() || p.Brief != HermesSyntheticBrief || p.MaxCalls != 1 || p.AutoResume || p.MaxBytes > 4096 || p.WallTimeMS > 60_000 {
			return runnerInvalid("synthetic probe requires a literal loopback Lantai instance, the fixed brief, one call, at most 4096 bytes/60 seconds and no auto-resume")
		}
	}
	return nil
}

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
	if h.config.SyntheticProbe && (brief != HermesSyntheticBrief || maxBytes > 4096) {
		return TextProductionResult{Stopped: true}, runnerInvalid("synthetic probe brief or byte limit changed")
	}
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
	// Give the isolated child its own deadline as well. A Go context cannot
	// terminate the child if the runner process itself is killed.
	timeout := 10 * time.Minute
	if deadline, ok := ctx.Deadline(); ok {
		timeout = min(timeout, time.Until(deadline))
	}
	if timeout <= 0 || ctx.Err() != nil {
		return TextProductionResult{Stopped: true}, context.DeadlineExceeded
	}
	input, _ := json.Marshal(map[string]any{"brief": brief, "max_bytes": maxBytes, "timeout_ms": max(1, timeout.Milliseconds())})
	cmd := exec.CommandContext(ctx, h.config.Python, "-I", "-B", script, h.config.Source, h.config.Model, h.config.ProviderURL, strconv.FormatBool(h.config.SyntheticProbe))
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
		Text        string                `json:"text"`
		Observation *TextModelObservation `json:"model_observation"`
	}
	decoder := json.NewDecoder(bytes.NewReader(output.buf.Bytes()))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&out); err != nil || decoder.Decode(new(any)) != io.EOF || int64(len(out.Text)) > maxBytes || strings.TrimSpace(out.Text) == "" {
		return TextProductionResult{}, runnerInvalid("Hermes result was not a single bounded text document")
	}
	obs := out.Observation
	if obs == nil || obs.EndpointAttempts != 1 || obs.RequestedModel != h.config.Model ||
		(h.config.SyntheticProbe && (obs.RequestedEffort != "xhigh" || obs.RequestedTier != "default")) {
		return TextProductionResult{}, runnerInvalid("Hermes request did not match the expected wire observation")
	}
	return TextProductionResult{Text: out.Text, Stopped: true, Observation: obs}, nil
}
