# fc-compose

**Zero-YAML MicroVM Compose for AWS Firecracker — Native Rust (`#![forbid(unsafe_code)]`, `#![no_std]` kernel crates) & Pure Go, Zero External Dependencies, Mathematically Acyclic Boot & Teardown DAG.**

> **Zero third-party dependencies in either language:** Use the **Rust workspace** (`rust/`, zero external Cargo crates, `#[cfg(kani)]` AWS Kani proof harnesses) **or** the **pure Go CLI** (`go >= 1.24`, zero external Go modules) — both share the exact same verified invariants. Zero Docker, zero Kubernetes, zero YAML.

AWS Firecracker is intentionally a single-microVM VMM. Multi-service local orchestration normally forces teams into Kubernetes, `containerd`, or fragile whitespace-sensitive YAML files.

`fc-compose` gives you Docker Compose ergonomics for **AWS Firecracker microVMs** — with a **compiled, cycle-free dependency DAG**, **deterministic reverse-DAG teardown**, **binary kernel header & SHA-256 verification** (ARM64 `ARM\x64` Image + amd64 `Xen` PVH ELF), and **dual-host execution** across native Linux KVM (`firecracker`) and macOS Apple Silicon (`qemu-system-aarch64` with modern VirtIO-MMIO port forwarding).

## Why Zero YAML?

- **No indentation bugs, ever.** Service layers, `depends_on` edges, port bounds, and teardown order are compiled Go predicates — a circular dependency or port collision is impossible.
- **Zero external dependencies.** Pure Go standard library (`go.mod` has zero external `require` lines). Clone and run `make test` or `make plan` in one second.
- **Dual-host execution.** Launches native `firecracker --no-api --config-file ...` on Linux KVM, and boots the exact same Firecracker ARM64/amd64 kernel images locally on macOS Apple Silicon with VirtIO-MMIO networking.
- **Zero cloud lock-in.** Enforces a local-only `ZeroCloudSafe` guard so local dev stacks never accidentally touch live cloud resources.
- **Zero-Linux & Linux kernel ready.** Works with standard Firecracker `vmlinux` / ARM64 `Image` kernels as well as bare-metal Zero-Linux microkernels (e.g., `sgyal-os`).

## Quickstart

```bash
# 1. Initialize a clean zero-YAML workspace & inspect the verified 5-layer DAG
make init
make plan

# 2. Verify Firecracker kernel binary headers (ARM64 ARM\x64 or amd64 Xen PVH) + SHA-256 manifest
make prepare KERNEL_DIR=/path/to/firecracker-kernels

# 3. Single-VM or full multi-microVM topological cluster boot (layer health gates + reverse-DAG teardown)
make up KERNEL_DIR=/path/to/firecracker-kernels
make cluster-up KERNEL_DIR=/path/to/firecracker-kernels
make cluster-status
make cluster-down

# 4. Run full race-detector test suite (pure Go stdlib)
make test
```

## Example `fc-compose plan` Output

```text
=== Zero-YAML MicroVM Compose DAG (Verified Acyclic) ===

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

## Formal Verification (Optional Audit Trail — Zero Extra Toolchain Required)

The core lifecycle and DAG invariants (`pkg/fccompose/lifecycle.go` and `pkg/fccompose/topology.go`) are committed as standard, dependency-free Go code. For automated-reasoning and security audits, their original formal specifications (`lifecycle.{mli,ml}` and `topology.{mli,ml}`) are checked in alongside them with full Gospel contracts covering:

- `vm_config_valid` — vCPU (`1..8`), RAM (`128..4096 MiB`), and vsock guest CID (`>= 3`) bounds.
- `kernel_header_valid` — ARM64 Linux Image magic (`ARM\x64` at `+0x38`) or amd64 `XEN_ELFNOTE_PHYS32_ENTRY` PVH note.
- `transition_allowed` — strict microVM lifecycle state transitions (`Stopped -> Starting -> Running -> Stopping -> Stopped`, `Failed -> Stopped`).
- `zero_cloud_safe` & `can_start_services` — offline local isolation and strict dependency boot gating.
- `service_layer`, `dep_required`, `edge_strictly_acyclic`, `teardown_precedes`, `port_valid`, `can_boot_in_layer` — mathematical acyclicity (`layer(dep) < layer(svc)`), unprivileged port bounds, and exact reverse teardown ordering.

## License

Apache License 2.0 — see [LICENSE](LICENSE).

Built by Justin Grant (Seattle Amazon.com & AWS EC2 alumni).
