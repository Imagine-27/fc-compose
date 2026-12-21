package fccompose

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// VerifyGitHubWebhookSignature checks GitHub's X-Hub-Signature-256 HMAC-SHA256 header in constant time (#2).
func VerifyGitHubWebhookSignature(secret string, payload []byte, sigHeader string) bool {
	if secret == "" || !strings.HasPrefix(sigHeader, "sha256=") {
		return false
	}
	gotHex := strings.TrimPrefix(sigHeader, "sha256=")
	got, err := hex.DecodeString(gotHex)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(payload)
	want := mac.Sum(nil)
	return hmac.Equal(got, want)
}

// GitHubWorkflowJobEvent models GitHub's workflow_job webhook payload (#2).
type GitHubWorkflowJobEvent struct {
	Action      string `json:"action"` // "queued", "in_progress", "completed"
	WorkflowJob struct {
		ID         int64    `json:"id"`
		RunID      int64    `json:"run_id"`
		Name       string   `json:"name"`
		Status     string   `json:"status"`
		Conclusion string   `json:"conclusion"`
		Labels     []string `json:"labels"`
	} `json:"workflow_job"`
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
}

// JITRunnerPayload is delivered exclusively in memory over virtio-vsock to the runner microVM (#2, #5).
type JITRunnerPayload struct {
	Slot             int64    `json:"slot"`
	JobID            int64    `json:"job_id"`
	Repo             string   `json:"repo"`
	RunnerName       string   `json:"runner_name"`
	Labels           []string `json:"labels"`
	EncodedJITConfig string   `json:"encoded_jit_config"`
	ExecCommand      string   `json:"exec_command,omitempty"`
	Ephemeral        bool     `json:"ephemeral"`
}

// JITConfigMinter requests a single-use GitHub Actions --jitconfig token for one queued job.
type JITConfigMinter interface {
	MintJITConfig(ctx context.Context, repo string, runnerName string, labels []string) (string, error)
}

// GitHubRESTJITMinter calls POST /repos/{owner}/{repo}/actions/runners/generate-jitconfig using pure Go stdlib.
type GitHubRESTJITMinter struct {
	BaseURL       string
	Token         string
	RunnerGroupID int64
	WorkFolder    string
	Client        *http.Client
}

func (m GitHubRESTJITMinter) MintJITConfig(ctx context.Context, repo string, runnerName string, labels []string) (string, error) {
	if strings.TrimSpace(m.Token) == "" {
		return "", errors.New("fccompose: GitHub API token is required to mint JIT runner config")
	}
	parts := strings.Split(strings.TrimSpace(repo), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", fmt.Errorf("fccompose: invalid owner/repo %q", repo)
	}
	base := strings.TrimRight(m.BaseURL, "/")
	if base == "" {
		base = "https://api.github.com"
	}
	groupID := m.RunnerGroupID
	if groupID <= 0 {
		groupID = 1
	}
	work := m.WorkFolder
	if work == "" {
		work = "_work"
	}
	reqBody, _ := json.Marshal(map[string]any{
		"name":            runnerName,
		"runner_group_id": groupID,
		"labels":          labels,
		"work_folder":     work,
	})
	url := fmt.Sprintf("%s/repos/%s/%s/actions/runners/generate-jitconfig", base, parts[0], parts[1])
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(reqBody))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+m.Token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")

	client := m.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("fccompose: generate-jitconfig HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var parsed struct {
		EncodedJITConfig string `json:"encoded_jit_config"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", err
	}
	if strings.TrimSpace(parsed.EncodedJITConfig) == "" {
		return "", errors.New("fccompose: generate-jitconfig returned empty encoded_jit_config")
	}
	return parsed.EncodedJITConfig, nil
}

// VsockJITInjector delivers the ephemeral JIT payload over Firecracker's host-side virtio-vsock UDS (#2).
type VsockJITInjector interface {
	InjectJIT(ctx context.Context, vsockUDSPath string, guestPort uint32, payload JITRunnerPayload) error
}

// UnixVsockInjector speaks Firecracker's host-initiated virtio-vsock CONNECT protocol over a Unix domain socket.
type UnixVsockInjector struct{}

func (UnixVsockInjector) InjectJIT(ctx context.Context, vsockUDSPath string, guestPort uint32, payload JITRunnerPayload) error {
	if !JitDeliverySafe(true, payload.Ephemeral, true, false) {
		return errors.New("fccompose: JitDeliverySafe refused JIT token delivery")
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", vsockUDSPath)
	if err != nil {
		return fmt.Errorf("fccompose: dial vsock %s: %w", vsockUDSPath, err)
	}
	defer func() { _ = conn.Close() }()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	}
	if _, err := fmt.Fprintf(conn, "CONNECT %d\n", guestPort); err != nil {
		return fmt.Errorf("fccompose: vsock CONNECT %d: %w", guestPort, err)
	}
	buf := make([]byte, 64)
	n, err := conn.Read(buf)
	if err != nil || !strings.HasPrefix(string(buf[:n]), "OK ") {
		return fmt.Errorf("fccompose: vsock handshake rejected (%q, err=%v)", string(buf[:n]), err)
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = conn.Write(append(raw, '\n'))
	return err
}

// SlotLifecycleBackend boots and tears down the microVM DAG for one allocated CI job slot.
type SlotLifecycleBackend interface {
	BootSlot(ctx context.Context, plan CISlotPlan, payload JITRunnerPayload) error
	TeardownSlot(ctx context.Context, plan CISlotPlan) error
}

// CIDaemonConfig configures the zero-dependency GitHub webhook + ephemeral JIT runner daemon (#2, #4).
type CIDaemonConfig struct {
	WebhookSecret  string
	AcceptedLabels map[string]bool
	MaxSlots       int64
	MinIdleSecs    int64
	GoldenDir      string
	WorkDir        string
	Specs          []ServiceSpec
}

// CIDaemon orchestrates workflow_job webhooks, isolated fcbr<slot> allocation, JIT minting, and idle drain.
type CIDaemon struct {
	Cfg       CIDaemonConfig
	Allocator *SlotAllocator
	Minter    JITConfigMinter
	Backend   SlotLifecycleBackend
	Now       func() time.Time

	mu    sync.Mutex
	plans map[int64]CISlotPlan
}

// NewCIDaemon validates bounds and initializes a CIDaemon.
func NewCIDaemon(cfg CIDaemonConfig, minter JITConfigMinter, backend SlotLifecycleBackend) (*CIDaemon, error) {
	if strings.TrimSpace(cfg.WebhookSecret) == "" {
		return nil, errors.New("fccompose: webhook secret is required")
	}
	maxSlots := cfg.MaxSlots
	if maxSlots == 0 {
		maxSlots = 16
	}
	minIdle := cfg.MinIdleSecs
	if minIdle == 0 {
		minIdle = 300
	}
	if minIdle < 30 {
		return nil, fmt.Errorf("fccompose: min_idle_secs %d must be >= 30", minIdle)
	}
	alloc, err := NewSlotAllocator(maxSlots)
	if err != nil {
		return nil, err
	}
	cfg.MaxSlots = maxSlots
	cfg.MinIdleSecs = minIdle
	return &CIDaemon{
		Cfg:       cfg,
		Allocator: alloc,
		Minter:    minter,
		Backend:   backend,
		Now:       func() time.Time { return time.Now().UTC() },
		plans:     make(map[int64]CISlotPlan),
	}, nil
}

func (d *CIDaemon) matchesLabels(jobLabels []string) bool {
	if len(d.Cfg.AcceptedLabels) == 0 {
		return len(jobLabels) > 0
	}
	for _, l := range jobLabels {
		if d.Cfg.AcceptedLabels[l] {
			return true
		}
	}
	return false
}

// ShouldShutdownIdle evaluates the Gospel/Kani-proved IdleDrainSafe predicate (#4, #5).
func (d *CIDaemon) ShouldShutdownIdle() (bool, int64, int64, int64) {
	active, starting, idleSecs := d.Allocator.Counts(d.Now())
	ok := IdleDrainSafe(active, starting, idleSecs, d.Cfg.MinIdleSecs)
	return ok, active, starting, idleSecs
}

// Handler returns the pure-stdlib HTTP handler for /health and /webhook/github.
func (d *CIDaemon) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		drainReady, active, starting, idleSecs := d.ShouldShutdownIdle()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":           "ok",
			"active_slots":     active,
			"starting_slots":   starting,
			"max_slots":        d.Cfg.MaxSlots,
			"idle_secs":        idleSecs,
			"min_idle_secs":    d.Cfg.MinIdleSecs,
			"idle_drain_ready": drainReady,
		})
	})
	mux.HandleFunc("/webhook/github", d.handleGitHubWebhook)
	return mux
}

func (d *CIDaemon) handleGitHubWebhook(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
	if err != nil {
		http.Error(w, "read body failed", http.StatusBadRequest)
		return
	}
	sigVerified := VerifyGitHubWebhookSignature(d.Cfg.WebhookSecret, body, r.Header.Get("X-Hub-Signature-256"))
	if !sigVerified {
		http.Error(w, "invalid webhook signature", http.StatusUnauthorized)
		return
	}
	eventType := r.Header.Get("X-GitHub-Event")
	if eventType == "ping" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"pong":true}`))
		return
	}
	if eventType != "workflow_job" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"ignored_event":true}`))
		return
	}
	var ev GitHubWorkflowJobEvent
	if err := json.Unmarshal(body, &ev); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if !d.matchesLabels(ev.WorkflowJob.Labels) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"ignored_labels":true}`))
		return
	}

	switch ev.Action {
	case "queued":
		if !JitDeliverySafe(sigVerified, true, true, false) {
			http.Error(w, "JIT delivery safety check failed", http.StatusInternalServerError)
			return
		}
		slot, err := d.Allocator.Acquire(ev.WorkflowJob.ID, ev.Repository.FullName, d.Now())
		if err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		plan, err := BuildCISlotPlan(
			slot,
			ev.WorkflowJob.ID,
			ev.WorkflowJob.RunID,
			ev.Repository.FullName,
			ev.WorkflowJob.Labels,
			d.Cfg.GoldenDir,
			d.Cfg.WorkDir,
			d.Cfg.Specs,
		)
		if err != nil {
			d.Allocator.Release(ev.WorkflowJob.ID, d.Now())
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		runnerName := fmt.Sprintf("fc-graviton-s%02d-job-%d", slot, ev.WorkflowJob.ID)
		jitToken, err := d.Minter.MintJITConfig(r.Context(), ev.Repository.FullName, runnerName, ev.WorkflowJob.Labels)
		if err != nil {
			d.Allocator.Release(ev.WorkflowJob.ID, d.Now())
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		payload := JITRunnerPayload{
			Slot:             slot,
			JobID:            ev.WorkflowJob.ID,
			Repo:             ev.Repository.FullName,
			RunnerName:       runnerName,
			Labels:           ev.WorkflowJob.Labels,
			EncodedJITConfig: jitToken,
			Ephemeral:        true,
		}
		if d.Backend != nil {
			if err := d.Backend.BootSlot(r.Context(), plan, payload); err != nil {
				d.Allocator.Release(ev.WorkflowJob.ID, d.Now())
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}
		_ = d.Allocator.MarkRunning(slot)
		d.mu.Lock()
		d.plans[ev.WorkflowJob.ID] = plan
		d.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":      "booted",
			"slot":        slot,
			"bridge":      plan.BridgeName,
			"subnet":      plan.SubnetCIDR,
			"runner_name": runnerName,
			"nodes":       len(plan.Nodes),
		})

	case "completed":
		d.mu.Lock()
		plan, hadPlan := d.plans[ev.WorkflowJob.ID]
		delete(d.plans, ev.WorkflowJob.ID)
		d.mu.Unlock()
		if hadPlan && d.Backend != nil {
			_ = d.Backend.TeardownSlot(r.Context(), plan)
		}
		if hadPlan {
			_ = WipeSlotEphemeralArtifacts(plan)
		}
		slot, released := d.Allocator.Release(ev.WorkflowJob.ID, d.Now())
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":   "torn_down",
			"slot":     slot,
			"released": released,
		})

	default:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"noop"}`))
	}
}
