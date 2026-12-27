// Package guestwire holds the two messages the host and the guest init exchange over
// virtio-vsock. It is the only package the guest init shares with the host engine: the guest
// init is built into every golden image, so anything it imports decides the images' SHA-256.
package guestwire

// JITRunnerPayload is the exact ephemeral payload injected into the guest over virtio-vsock port 10443 (#2).
type JITRunnerPayload struct {
	Slot             int64    `json:"slot"`
	JobID            int64    `json:"job_id"`
	Repo             string   `json:"repo"`
	RunnerName       string   `json:"runner_name"`
	Labels           []string `json:"labels"`
	EncodedJITConfig string   `json:"encoded_jit_config"`
	ExecCommand      string   `json:"exec_command,omitempty"`
	Ephemeral        bool     `json:"ephemeral"`
	// StopAfterSec, when not 0, is how long after the guest's kernel started the guest interrupts
	// the runner, as Ctrl-C does. The runner then ends the job at GitHub itself; a microVM that the
	// host stops from outside leaves GitHub waiting for a runner that is gone.
	StopAfterSec int64 `json:"stop_after_sec,omitempty"`
}

// GuestJITExecutionProof is returned in RAM over virtio-vsock port 10443 by the ephemeral gh-runner microVM (#2, #3).
type GuestJITExecutionProof struct {
	Slot               int64    `json:"slot"`
	JobID              int64    `json:"job_id"`
	Repo               string   `json:"repo"`
	RunnerName         string   `json:"runner_name"`
	Labels             []string `json:"labels"`
	GuestIP            string   `json:"guest_ip"`
	GuestCID           int64    `json:"guest_cid"`
	VsockPort          uint32   `json:"vsock_port"`
	Ephemeral          bool     `json:"ephemeral"`
	TokenOnDisk        bool     `json:"token_on_disk"`
	SiblingsVerified   []string `json:"siblings_verified"`
	AllSiblingsHealthy bool     `json:"all_siblings_healthy"`
}
