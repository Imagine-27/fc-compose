package fccompose

import (
	"strings"
	"testing"
)

func TestZeroYAMLTopology(t *testing.T) {
	specs := DefaultTopology()
	if len(specs) != 11 {
		t.Fatalf("expected 11 services, got %d", len(specs))
	}
	if err := ValidateTopology(specs); err != nil {
		t.Fatalf("ValidateTopology: %v", err)
	}
	for a := int64(0); a <= 10; a++ {
		for b := int64(0); b <= 10; b++ {
			if !EdgeStrictlyAcyclic(a, b) {
				t.Fatalf("cyclic edge (%d -> %d)", a, b)
			}
		}
	}
	if ServiceLayer(-1) != -1 || !CanBootInLayer(0, -1) || CanBootInLayer(4, 1) || !CanBootInLayer(8, 3) {
		t.Fatal("unexpected layer/boot guard result")
	}
	boot := BootOrder(specs)
	for i := 1; i < len(boot); i++ {
		if boot[i].Layer < boot[i-1].Layer {
			t.Fatal("boot order violated")
		}
	}
	td := TeardownOrder(specs)
	if td[len(td)-1].Name != "microvm-kernel" {
		t.Fatalf("expected microvm-kernel last in teardown, got %s", td[len(td)-1].Name)
	}
	plan := FormatBootPlan(specs)
	for _, want := range []string{"Zero-YAML MicroVM Compose DAG", "[Layer 0]", "[Layer 4]", "microvm-kernel", "web-app", "admin-console", "Teardown Order"} {
		if !strings.Contains(plan, want) {
			t.Fatalf("missing %q in plan:\n%s", want, plan)
		}
	}
	if err := ValidateTopology([]ServiceSpec{{ID: 99, Name: "bad", Port: 9000}}); err == nil {
		t.Fatal("expected unknown service id error")
	}
	if err := ValidateTopology([]ServiceSpec{{ID: 0, Name: "microvm-kernel", Port: 80}}); err == nil {
		t.Fatal("expected invalid port error")
	}
	if err := ValidateTopology([]ServiceSpec{{ID: 8, Name: "a", Port: 8080}, {ID: 9, Name: "b", Port: 8080}}); err == nil {
		t.Fatal("expected port collision error")
	}
	t.Setenv("FC_API_PORT", "4040")
	if DefaultTopology()[4].Port != 4040 {
		t.Fatal("expected FC_API_PORT override")
	}
}
