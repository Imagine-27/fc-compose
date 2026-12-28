package fccompose

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// MaxNamedSiblings is how many caller-named sibling microVMs one CI slot can carry: service
// ids 0..7, which map to guest addresses 172.16.<slot>.10 through .17.
const MaxNamedSiblings = 8

// Zero-spin sibling guest idle modes (#21): every idle sibling microVM must park in KVM HLT/WFI
// without periodic block-mining timers or sub-50ms polling loops.
const (
	IdleModeOnTxAutomine     = "on-tx-automine"
	IdleModeWakeableLongPoll = "wakeable-long-poll"
	IdleModeEventDriven      = "event-driven"
	IdleModeOneShotHalt      = "oneshot-halt"

	// MinZeroSpinPollFloor is the minimum allowed non-zero idle poll sleep for any sibling service (#21).
	MinZeroSpinPollFloor = 50 * time.Millisecond
)

// SiblingServiceProfile codifies the zero-spin idle discipline and startup defaults for a sibling microVM (#21).
type SiblingServiceProfile struct {
	Name               string   `json:"name"`
	DefaultPort        int64    `json:"default_port"`
	IdleMode           string   `json:"idle_mode"`
	ZeroPeriodicTimers bool     `json:"zero_periodic_timers"`
	QuietKernelLog     bool     `json:"quiet_kernel_log"`
	LongPollWaitSecs   int      `json:"long_poll_wait_secs,omitempty"`
	MinPollFloorMillis int      `json:"min_poll_floor_ms"`
	RecommendedArgs    []string `json:"recommended_args,omitempty"`
	ForbiddenSpinFlags []string `json:"forbidden_spin_flags,omitempty"`
	Env                []string `json:"env,omitempty"`
}

// DefaultSiblingProfile returns the zero-spin idle configuration for built-in and caller-named sibling services (#21).
func DefaultSiblingProfile(name string) SiblingServiceProfile {
	norm := strings.ToLower(strings.TrimSpace(name))
	switch {
	case norm == "chain-node" || norm == "anvil" || strings.HasPrefix(norm, "anvil-") || strings.HasPrefix(norm, "evm") || strings.HasPrefix(norm, "reth") || strings.HasPrefix(norm, "geth"):
		return SiblingServiceProfile{
			Name:               norm,
			DefaultPort:        8545,
			IdleMode:           IdleModeOnTxAutomine,
			ZeroPeriodicTimers: true,
			QuietKernelLog:     true,
			MinPollFloorMillis: 0,
			RecommendedArgs:    []string{"--host", "0.0.0.0", "--port", "8545", "--silent"},
			ForbiddenSpinFlags: []string{"--block-time", "-b", "--blockTime", "--dev.period"},
			Env: []string{
				"FC_IDLE_MODE=" + IdleModeOnTxAutomine,
				"FC_CHAIN_AUTOMINE=on-tx",
				"FC_CHAIN_BLOCK_TIME=0",
			},
		}
	case norm == "sqs" || norm == "queue" || norm == "worker" || norm == "pubsub" || norm == "mq" || strings.Contains(norm, "queue") || strings.Contains(norm, "sqs"):
		return SiblingServiceProfile{
			Name:               norm,
			DefaultPort:        9324,
			IdleMode:           IdleModeWakeableLongPoll,
			ZeroPeriodicTimers: true,
			QuietKernelLog:     true,
			LongPollWaitSecs:   20,
			MinPollFloorMillis: 250,
			RecommendedArgs:    []string{"--wait-time-seconds", "20", "--idle-poll-ms", "250"},
			ForbiddenSpinFlags: []string{"--busy-poll", "--spin-poll"},
			Env: []string{
				"FC_IDLE_MODE=" + IdleModeWakeableLongPoll,
				"FC_QUEUE_LONG_POLL_SECS=20",
				"FC_MIN_POLL_MS=250",
			},
		}
	case norm == "migrate":
		return SiblingServiceProfile{
			Name:               norm,
			DefaultPort:        0,
			IdleMode:           IdleModeOneShotHalt,
			ZeroPeriodicTimers: true,
			QuietKernelLog:     true,
			MinPollFloorMillis: 0,
			Env:                []string{"FC_IDLE_MODE=" + IdleModeOneShotHalt},
		}
	default:
		port := int64(0)
		if strings.HasPrefix(norm, "postgres") {
			port = 55432
		} else if strings.HasPrefix(norm, "valkey") || strings.HasPrefix(norm, "redis") {
			port = 6379
		}
		return SiblingServiceProfile{
			Name:               norm,
			DefaultPort:        port,
			IdleMode:           IdleModeEventDriven,
			ZeroPeriodicTimers: true,
			QuietKernelLog:     norm != "gh-runner",
			MinPollFloorMillis: 250,
			ForbiddenSpinFlags: []string{"--busy-poll", "--spin-poll"},
			Env: []string{
				"FC_IDLE_MODE=" + IdleModeEventDriven,
				"FC_MIN_POLL_MS=250",
			},
		}
	}
}

// ValidateZeroSpinSiblingArgs rejects periodic block-mining timers (--block-time) and sub-50ms busy-poll loops (#21).
func ValidateZeroSpinSiblingArgs(serviceName string, args []string, pollInterval time.Duration) error {
	if pollInterval > 0 && pollInterval < MinZeroSpinPollFloor {
		return fmt.Errorf("fccompose: sibling %s poll interval %s violates >= %s zero-spin floor", serviceName, pollInterval, MinZeroSpinPollFloor)
	}
	prof := DefaultSiblingProfile(serviceName)
	for i := 0; i < len(args); i++ {
		tok := strings.TrimSpace(args[i])
		if tok == "" {
			continue
		}
		flagName, flagVal, hasEq := strings.Cut(tok, "=")
		for _, forbidden := range prof.ForbiddenSpinFlags {
			if flagName == forbidden {
				// --dev.period=0 explicitly disables periodic mining in geth; any periodic block timer is refused.
				if flagName == "--dev.period" {
					val := flagVal
					if !hasEq && i+1 < len(args) {
						val = strings.TrimSpace(args[i+1])
					}
					if val == "0" {
						continue
					}
				}
				return fmt.Errorf("fccompose: sibling %s argument %q violates zero-spin %s policy (periodic timers forbidden)", serviceName, tok, prof.IdleMode)
			}
		}
	}
	return nil
}

// RenderZeroSpinServiceScript generates an /etc/fc-service/start POSIX shell launcher enforcing zero-spin idle behavior (#21).
func RenderZeroSpinServiceScript(serviceName string, port int64) (string, error) {
	norm := strings.TrimSpace(serviceName)
	if !imageNameRe.MatchString(norm) || norm == "gh-runner" {
		return "", fmt.Errorf("fccompose: invalid sibling service name %q", serviceName)
	}
	prof := DefaultSiblingProfile(norm)
	if port == 0 {
		port = prof.DefaultPort
	}
	if port != 0 && !PortValid(port) {
		return "", fmt.Errorf("fccompose: invalid port %d for sibling %s", port, norm)
	}

	var b strings.Builder
	b.WriteString("#!/bin/sh\nset -eu\n")
	fmt.Fprintf(&b, "# Zero-spin sibling launcher for %s (mode=%s, #21)\n", norm, prof.IdleMode)
	for _, kv := range prof.Env {
		fmt.Fprintf(&b, "export %s\n", kv)
	}
	fmt.Fprintf(&b, "PORT=\"${FC_PORT:-%d}\"\n", port)

	switch prof.IdleMode {
	case IdleModeOnTxAutomine:
		// Anvil / EVM dev node: mine strictly on incoming transactions (never pass --block-time / -b).
		b.WriteString("exec anvil --host 0.0.0.0 --port \"$PORT\" --silent --no-rate-limit\n")
	case IdleModeWakeableLongPoll:
		// Queue / SQS emulator: wakeable epoll/condvar long-polling (WaitTimeSeconds=20, zero sub-50ms spin).
		b.WriteString("exec fc-queue-emulator --listen \"0.0.0.0:$PORT\" --wait-time-seconds 20 --min-poll-ms 250\n")
	default:
		switch {
		case strings.HasPrefix(norm, "postgres"):
			// Ephemeral test Postgres: relax bgwriter/wal_writer timers and disable autovacuum spin when idle.
			b.WriteString("exec postgres -D /scratch/pgdata -p \"$PORT\" -c listen_addresses='*' -c fsync=off -c synchronous_commit=off -c full_page_writes=off -c autovacuum=off -c bgwriter_delay=10000ms -c wal_writer_delay=10000ms\n")
		case strings.HasPrefix(norm, "valkey") || strings.HasPrefix(norm, "redis"):
			// Valkey / Redis: clamp server cron hz=1 (1 wakeup/sec instead of 10..100 Hz) and disable RDB timers.
			b.WriteString("exec valkey-server --bind 0.0.0.0 --port \"$PORT\" --hz 1 --dynamic-hz no --save \"\" --appendonly no\n")
		default:
			fmt.Fprintf(&b, "exec /usr/local/bin/%s --listen \"0.0.0.0:$PORT\"\n", norm)
		}
	}
	return b.String(), nil
}

// ParsePorts reads a comma-separated list of TCP ports. An empty string is an empty list.
func ParsePorts(csv string) ([]int, error) {
	var out []int
	for _, f := range strings.Split(csv, ",") {
		if f = strings.TrimSpace(f); f == "" {
			continue
		}
		p, err := strconv.Atoi(f)
		if err != nil || p < 1 || p > 65535 {
			return nil, fmt.Errorf("fccompose: invalid TCP port %q", f)
		}
		out = append(out, p)
	}
	return out, nil
}

var imageNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// ParseSiblings reads a comma-separated list of sibling microVMs the caller wants beside the
// runner: "name:port", "name:port:mem_mib" or "name:port:mem_mib:id". The name is also the
// golden image base name (<name>.ext4). A sibling with id N is at 172.16.<slot>.<10+N>; without
// an id, siblings take 0, 1, 2... in the order given. mem_mib 0 keeps the default. Readiness is
// a TCP connect to the port.
func ParseSiblings(csv string) ([]ServiceSpec, error) {
	var out []ServiceSpec
	seenName := map[string]bool{}
	seenPort := map[int64]string{}
	seenID := map[int64]string{}
	for _, raw := range strings.Split(csv, ",") {
		entry := strings.TrimSpace(raw)
		if entry == "" {
			continue
		}
		parts := strings.Split(entry, ":")
		if len(parts) < 2 || len(parts) > 4 {
			return nil, fmt.Errorf("fccompose: sibling %q is not name:port[:mem_mib[:id]]", entry)
		}
		name := parts[0]
		if !imageNameRe.MatchString(name) || name == "gh-runner" {
			return nil, fmt.Errorf("fccompose: invalid sibling name %q", name)
		}
		if seenName[name] {
			return nil, fmt.Errorf("fccompose: sibling %q listed twice", name)
		}
		port, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil || !PortValid(port) {
			return nil, fmt.Errorf("fccompose: invalid port %q for sibling %s", parts[1], name)
		}
		if prev, dup := seenPort[port]; dup {
			return nil, fmt.Errorf("fccompose: port collision on :%d between %s and %s", port, prev, name)
		}
		var mem int64
		if len(parts) >= 3 && parts[2] != "" && parts[2] != "0" {
			mem, err = strconv.ParseInt(parts[2], 10, 64)
			if err != nil || mem < 64 || mem > 16384 {
				return nil, fmt.Errorf("fccompose: invalid mem_mib %q for sibling %s (64..16384, or 0 for the default)", parts[2], name)
			}
		}
		id := int64(len(out))
		if len(parts) == 4 {
			id, err = strconv.ParseInt(parts[3], 10, 64)
			if err != nil || id < 0 || id >= MaxNamedSiblings {
				return nil, fmt.Errorf("fccompose: invalid id %q for sibling %s (0..%d)", parts[3], name, MaxNamedSiblings-1)
			}
		}
		if id >= MaxNamedSiblings {
			return nil, fmt.Errorf("fccompose: more than %d siblings requested", MaxNamedSiblings)
		}
		if prev, dup := seenID[id]; dup {
			return nil, fmt.Errorf("fccompose: siblings %s and %s both resolve to id %d", prev, name, id)
		}
		seenID[id] = name
		seenName[name] = true
		seenPort[port] = name
		out = append(out, ServiceSpec{
			ID:        id,
			Name:      name,
			Layer:     ServiceLayer(id),
			Port:      port,
			URL:       fmt.Sprintf("tcp://172.16.<slot>.%d:%d", 10+id, port),
			HealthURL: "tcp://",
			Image:     name,
			MemMiB:    mem,
			IdleMode:  DefaultSiblingProfile(name).IdleMode,
		})
	}
	return out, nil
}

// NamedSiblingTopology is the runner plus the siblings the caller named. runnerImage picks the
// runner's golden rootfs (<runnerImage>.ext4); empty keeps gh-runner.ext4.
func NamedSiblingTopology(siblings []ServiceSpec, runnerImage string) ([]ServiceSpec, error) {
	if len(siblings) > MaxNamedSiblings {
		return nil, fmt.Errorf("fccompose: more than %d siblings requested", MaxNamedSiblings)
	}
	img := strings.TrimSpace(runnerImage)
	if img == "" {
		img = "gh-runner"
	}
	if !imageNameRe.MatchString(img) {
		return nil, fmt.Errorf("fccompose: invalid runner image name %q", runnerImage)
	}
	specs := append([]ServiceSpec(nil), siblings...)
	specs = append(specs, ServiceSpec{
		ID:    ServiceIDGHRunner,
		Name:  "gh-runner",
		Layer: ServiceLayer(ServiceIDGHRunner),
		Image: img,
	})
	if err := ValidateTopology(specs); err != nil {
		return nil, err
	}
	return specs, nil
}

// siblingAddrs is the fc.svc kernel argument for the runner: every sibling with a port, as
// name@ip:port, so the guest can check them and hand their addresses to the job.
func siblingAddrs(plan CISlotPlan) string {
	var parts []string
	for _, n := range plan.Nodes {
		if n.IsRunner || n.Port == 0 || n.HealthScheme != "tcp" {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s@%s:%d", n.Name, n.GuestIP, n.Port))
	}
	return strings.Join(parts, ",")
}

var readyUptimeRe = regexp.MustCompile(`FC_SERVICE_READY service=(\S+) .*uptime_ms=(\d+)(?: init_ms=(\d+))?`)

// SiblingTiming is when a sibling's service port first accepted a connection, read from its
// console. UptimeMS is time since the guest kernel started (it does not include the VMM's own
// start-up). InitMS is the uptime when the guest init launched the service, so kernel boot is
// separated from service start; it is -1 when the guest did not report it.
type SiblingTiming struct {
	UptimeMS int64 `json:"guest_uptime_ms"`
	InitMS   int64 `json:"init_ms"`
}

// ServiceStartMS is how long the service took to accept after the guest init launched it,
// or -1 when the guest did not report when that was.
func (t SiblingTiming) ServiceStartMS() int64 {
	if t.InitMS < 0 || t.UptimeMS < t.InitMS {
		return -1
	}
	return t.UptimeMS - t.InitMS
}

// SiblingReadyMillis reads each sibling's readiness timing from its console log.
func SiblingReadyMillis(plan CISlotPlan) map[string]SiblingTiming {
	out := map[string]SiblingTiming{}
	for _, n := range plan.Nodes {
		if n.IsRunner {
			continue
		}
		raw, err := os.ReadFile(nodeLogPath(n))
		if err != nil {
			continue
		}
		if m := readyUptimeRe.FindSubmatch(raw); m != nil && string(m[1]) == n.Name {
			t := SiblingTiming{InitMS: -1}
			t.UptimeMS, _ = strconv.ParseInt(string(m[2]), 10, 64)
			if len(m[3]) > 0 {
				t.InitMS, _ = strconv.ParseInt(string(m[3]), 10, 64)
			}
			out[n.Name] = t
		}
	}
	return out
}
