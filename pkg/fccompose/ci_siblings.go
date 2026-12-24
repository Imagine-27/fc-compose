package fccompose

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
)

// MaxNamedSiblings is how many caller-named sibling microVMs one CI slot can carry: service
// ids 0..7, which map to guest addresses 172.16.<slot>.10 through .17.
const MaxNamedSiblings = 8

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
