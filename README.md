# fc-compose

**Zero-YAML MicroVM Compose for AWS Firecracker — Formally Verified in OCaml + Gospel, Compiled to Go.**

AWS Firecracker is a single-microVM VMM by design. Multi-service orchestration usually forces you into Kubernetes, `containerd`, or fragile whitespace-sensitive YAML files.

`fc-compose` gives you Docker Compose ergonomics for **Firecracker microVMs** — with **zero YAML**, **compile-time acyclicity proofs**, **deterministic reverse-DAG teardown**, and **native support for Zero-Linux microkernels** (such as `sgyal-os`) as well as standard Firecracker `vmlinux` / ARM64 `Image` kernels.

## Why Zero YAML?

- **No indentation bugs, ever.** Topology layers, `depends_on` edges, port bounds, and teardown order are encoded in pure typed OCaml (`pkg/fccompose/topology.{mli,ml}`) and verified with **100% Gospel specifications (`0 unspecified`)** before being lifted cleanly to Go.
- **Proven cycle-free at compile time.** Every dependency edge satisfies `service_layer(dep) < service_layer(svc)` — a circular dependency or port collision cannot slip into production.
- **Dual-host execution.** Runs native `firecracker --no-api --config-file ...` on Linux KVM (`x86_64` PVH ELF or `arm64` Image), and boots the exact same Firecracker ARM64/amd64 kernel images locally on macOS Apple Silicon via `qemu-system-aarch64` / `qemu-system-x86_64` with modern VirtIO-MMIO port forwarding.
- **Zero cloud lock-in.** Enforces a compile-time `ZeroCloudSafe` invariant so local dev stacks never accidentally call live cloud APIs.

## Quickstart

```bash
# 1. Inspect the OCaml-verified 5-layer boot & reverse teardown DAG (zero YAML)
make plan

# 2. Verify Firecracker kernel binary headers (ARM64 ARM\x64 magic or amd64 Xen PVH note) + SHA-256 manifest
make prepare KERNEL_DIR=/path/to/firecracker-kernels

# 3. Boot, inspect endpoints, tail serial logs, and cleanly tear down
make up KERNEL_DIR=/path/to/firecracker-kernels
make status
make logs
make down

# 4. Run full race-detector test suite (>= 90% coverage)
make test
```

## Example `fc-compose plan` Output

```text
=== Zero-YAML MicroVM Compose DAG (OCaml-Verified Acyclic) ===

[Layer 0]
  • microvm-kernel    http://127.0.0.1:8443/                                    depends_on=[none (root)]

[Layer 1]
  • postgres          postgres://postgres@127.0.0.1:55432/app?sslmode=disable   depends_on=[microvm-kernel]
  • chain-node        http://127.0.0.1:8545/                                    depends_on=[microvm-kernel]

[Layer 2]
  • migrate           (one-shot SQL migrations)                                 depends_on=[postgres]

[Layer 3]
  • api               http://127.0.0.1:3937/                                    depends_on=[migrate]
  • worker            (background job worker)                                   depends_on=[migrate]
  • notary            http://127.0.0.1:8090/                                    depends_on=[migrate]
  • explorer          http://127.0.0.1:5100/                                    depends_on=[chain-node]

[Layer 4]
  • web-app           http://127.0.0.1:8080/                                    depends_on=[api]
  • admin-console     http://127.0.0.1:8081/                                    depends_on=[api]
  • edge-gateway      http://127.0.0.1:8085/                                    depends_on=[api]

Teardown Order (reverse DAG): edge-gateway -> admin-console -> web-app -> explorer -> notary -> worker -> api -> migrate -> chain-node -> postgres -> microvm-kernel
```

## Formal Verification Surface

All 11 core invariants in `pkg/fccompose/lifecycle.{mli,ml}` and `pkg/fccompose/topology.{mli,ml}` carry full Gospel specifications:

- `vm_config_valid` — enforces vCPU (`1..8`), RAM (`128..4096 MiB`), and vsock guest CID (`>= 3`).
- `kernel_header_valid` — enforces ARM64 Linux Image magic (`ARM\x64` at `+0x38`) or amd64 `XEN_ELFNOTE_PHYS32_ENTRY` PVH note.
- `transition_allowed` — enforces strict microVM lifecycle state transitions (`Stopped -> Starting -> Running -> Stopping -> Stopped`, `Failed -> Stopped`).
- `zero_cloud_safe` & `can_start_services` — enforces offline local isolation and strict dependency boot gating.
- `service_layer`, `dep_required`, `edge_strictly_acyclic`, `teardown_precedes`, `port_valid`, `can_boot_in_layer` — prove acyclicity, unprivileged port bounds, and exact reverse teardown ordering.

## License

Apache License 2.0 — see [LICENSE](LICENSE).
