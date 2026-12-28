package fccompose

import (
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
)

// ServiceSpec describes one node in the Zero-YAML MicroVM Compose DAG.
type ServiceSpec struct {
	ID        int64    `json:"id"`
	Name      string   `json:"name"`
	Layer     int64    `json:"layer"`
	Port      int64    `json:"port"`
	URL       string   `json:"url"`
	HealthURL string   `json:"health_url,omitempty"`
	DependsOn []string `json:"depends_on"`
	// Image is the golden rootfs base name (<Image>.ext4 in the golden dir); empty means Name.
	Image string `json:"image,omitempty"`
	// MemMiB is the guest memory for this microVM; 0 keeps the engine default for its role.
	MemMiB int64 `json:"mem_mib,omitempty"`
	// IdleMode records the zero-spin guest idle discipline (on-tx-automine, wakeable-long-poll, event-driven, oneshot-halt).
	IdleMode string `json:"idle_mode,omitempty"`
}

// DefaultTopology returns the canonical 11-service Zero-YAML MicroVM Compose DAG.
func DefaultTopology() []ServiceSpec {
	apiPort := int64(3937)
	if raw := os.Getenv("FC_API_PORT"); raw != "" {
		if p, err := strconv.ParseInt(raw, 10, 64); err == nil && PortValid(p) {
			apiPort = p
		}
	}
	specs := []ServiceSpec{
		{ID: 0, Name: "microvm-kernel", Port: 8443, URL: "http://127.0.0.1:8443/", HealthURL: "http://127.0.0.1:8443/"},
		{ID: 1, Name: "postgres", Port: 55432, URL: "postgres://postgres@127.0.0.1:55432/app?sslmode=disable"},
		{ID: 2, Name: "chain-node", Port: 8545, URL: "http://127.0.0.1:8545/"},
		{ID: 3, Name: "migrate", Port: 0, URL: "(one-shot SQL migrations)"},
		{ID: 4, Name: "api", Port: apiPort, URL: fmt.Sprintf("http://127.0.0.1:%d/", apiPort), HealthURL: fmt.Sprintf("http://127.0.0.1:%d/health", apiPort)},
		{ID: 5, Name: "worker", Port: 0, URL: "(background job worker)"},
		{ID: 6, Name: "notary", Port: 8090, URL: "http://127.0.0.1:8090/", HealthURL: "http://127.0.0.1:8090/health"},
		{ID: 7, Name: "explorer", Port: 5100, URL: "http://127.0.0.1:5100/"},
		{ID: 8, Name: "web-app", Port: 8080, URL: "http://127.0.0.1:8080/", HealthURL: "http://127.0.0.1:8080/"},
		{ID: 9, Name: "admin-console", Port: 8081, URL: "http://127.0.0.1:8081/", HealthURL: "http://127.0.0.1:8081/"},
		{ID: 10, Name: "edge-gateway", Port: 8085, URL: "http://127.0.0.1:8085/"},
	}
	byID := make(map[int64]string, len(specs))
	for _, s := range specs {
		byID[s.ID] = s.Name
	}
	for i := range specs {
		specs[i].Layer = ServiceLayer(specs[i].ID)
		specs[i].IdleMode = DefaultSiblingProfile(specs[i].Name).IdleMode
		var deps []string
		for _, other := range specs {
			if DepRequired(specs[i].ID, other.ID) {
				deps = append(deps, byID[other.ID])
			}
		}
		specs[i].DependsOn = deps
	}
	return specs
}

// ValidateTopology checks every node and edge against the lifted OCaml DAG predicates and port uniqueness.
func ValidateTopology(specs []ServiceSpec) error {
	ports := make(map[int64]string, len(specs))
	for _, s := range specs {
		if ServiceLayer(s.ID) < 0 {
			return fmt.Errorf("fccompose: unknown service id %d (%s)", s.ID, s.Name)
		}
		if s.Port != 0 {
			if !PortValid(s.Port) {
				return fmt.Errorf("fccompose: invalid port %d for service %s", s.Port, s.Name)
			}
			if prev, dup := ports[s.Port]; dup {
				return fmt.Errorf("fccompose: port collision on :%d between %s and %s", s.Port, prev, s.Name)
			}
			ports[s.Port] = s.Name
		}
		for _, dep := range specs {
			if !EdgeStrictlyAcyclic(s.ID, dep.ID) {
				return fmt.Errorf("fccompose: cyclic edge detected %s -> %s", s.Name, dep.Name)
			}
		}
	}
	return nil
}

// BootOrder sorts specs in strict topological boot order (Layer 0 -> Layer 4).
func BootOrder(specs []ServiceSpec) []ServiceSpec {
	out := append([]ServiceSpec(nil), specs...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].Layer != out[j].Layer {
			return out[i].Layer < out[j].Layer
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// TeardownOrder sorts specs in exact reverse topological order (Layer 4 -> Layer 0).
func TeardownOrder(specs []ServiceSpec) []ServiceSpec {
	out := append([]ServiceSpec(nil), specs...)
	sort.Slice(out, func(i, j int) bool {
		if TeardownPrecedes(out[i].ID, out[j].ID) {
			return true
		}
		if TeardownPrecedes(out[j].ID, out[i].ID) {
			return false
		}
		return out[i].ID > out[j].ID
	})
	return out
}

// FormatBootPlan renders the Zero-YAML MicroVM Compose DAG as a human-readable boot & teardown plan.
func FormatBootPlan(specs []ServiceSpec) string {
	var b strings.Builder
	b.WriteString("\n=== Zero-YAML MicroVM Compose DAG (OCaml-Verified Acyclic) ===\n")
	curLayer := int64(-1)
	for _, s := range BootOrder(specs) {
		if s.Layer != curLayer {
			curLayer = s.Layer
			fmt.Fprintf(&b, "\n[Layer %d]\n", curLayer)
		}
		deps := "none (root)"
		if len(s.DependsOn) > 0 {
			deps = strings.Join(s.DependsOn, ", ")
		}
		fmt.Fprintf(&b, "  • %-16s  %-56s  depends_on=[%s]\n", s.Name, s.URL, deps)
	}
	var td []string
	for _, s := range TeardownOrder(specs) {
		td = append(td, s.Name)
	}
	fmt.Fprintf(&b, "\nTeardown Order (reverse DAG): %s\n\n", strings.Join(td, " -> "))
	return b.String()
}
