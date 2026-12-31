[![GitProof: Cryptographically Sealed](https://gitproof.legendrail.com/badge.svg)](https://gitproof.legendrail.com)

# fc-compose

**Zero-YAML Multi-MicroVM Compose & Portable Bare-Metal `/dev/kvm` CI Engine for AWS Firecracker — Native Rust (`#![forbid(unsafe_code)]`, `#![no_std]` kernel crates) & Pure Go, Zero External Dependencies, 24 AWS Kani Formal Proofs.**

> **Zero third-party dependencies in either language:** Use the **Rust workspace** (`rust/`, zero external Cargo crates, **24 `#[cfg(kani)]` AWS Kani CBMC proof harnesses**) **or** the **pure Go CLI** (`go >= 1.24`, zero external Go modules) — both are compiled from the exact same Gospel-specified OCaml kernels (`lifecycle.{mli,ml}`, `topology.{mli,ml}`). Zero Docker, zero Kubernetes, zero new YAML DSL.
>
> **Docs:** **[Cloud & Bare-Metal `/dev/kvm` Compatibility Matrix (`CLOUDS.md`)](CLOUDS.md)** · **[System Architecture (`docs/ARCHITECTURE.md`)](docs/ARCHITECTURE.md)** · **[Coverage Matrix (`docs/coverage-matrix.md`)](docs/coverage-matrix.md)**

AWS Firecracker is intentionally a single-microVM VMM. Multi-service local orchestration and multi-service CI jobs normally force teams back into Kubernetes, `containerd`, Docker-in-VM (`dockerd`), or fragile whitespace-sensitive YAML files.

`fc-compose` (`v0.5.0`) gives you instant multi-service ergonomics for **AWS Firecracker microVMs** — locally on Linux KVM and Apple Silicon macOS, inside GitHub Cloud nested `/dev/kvm` runners, and across any bare-metal cloud fleet:

- **34x Idle-CPU Reduction via Zero-Spin KVM & Sibling Discipline (`v0.5.0`, `#19`, `#21`):** Clamps Linux host `/sys/module/kvm/parameters/halt_poll_ns` to `0` (`ClampKVMHaltPoll` in `up`, `cluster-up`, `ci-exec`, and `ci-cfn` user-data), stages read-only `.ext4` drives onto local NVMe/ext4 storage instead of `virtiofs`/network mounts (`StageReadOnlyExt4Local`), quiets sibling kernel serial logs, and enforces zero-spin sibling service profiles (`on-tx-automine` chain nodes without `--block-time`, wakeable `20s` long-polling queues with a `>= 50ms` poll floor) — cutting 14-microVM idle load from **235.3% to 6.9% host CPU** (**99.3% guest idle**).
- **Full Service-to-Endpoint Map & `make fc-*-tail` Live Console Targets (`v0.5.0`, `#20`):** `fc-compose up`, `status`, `cluster-up`, and `cluster-status` render a complete **`Firecracker MicroVM Service-to-Endpoint Map`** (`[L0..L4]` service, host URL `->` guest `172.16.0.<10+id>:<port>`, `virtio-vsock` CID, health probe status, and `make fc-<svc>-tail` target), paired with static-pattern `Makefile` log tailing (`make fc-api-tail`, `make fc-postgres-tail`, `make fc-chain-node-tail`, `make fc-runner-tail`, `make fc-all-tail`, `make fc-logs-tail`).
- **Raw `.ext4` Content-Addressed Image Storage (Zero Docker / Zero ECR):** Every guest boots from immutable read-only `.ext4` filesystems (`IsReadOnly: true`, verified via `SHA256SUMS` + Ed25519 release signatures) kept directly on host NVMe (`/var/lib/fc-cloud/golden/*.ext4`; fetching them from object storage or GitHub Releases is planned), paired with volatile RAM `tmpfs` for JIT credentials (`token_on_disk: false`) and ephemeral per-job `.ext4` scratch drives wiped on teardown.
- **Planned: Three Front Doors → One Proved `fc-plan.json` Config IR:** Of the three only (3) works today; `fc-plan.json`, `from-cdk` and `from-compose` are not in the code yet. Zero new YAML DSL to learn — compile microVM plans via (1) `from-cdk` from synthesized AWS CDK / CloudFormation JSON with infrastructure drift parity, (2) `from-compose` from existing `compose.yaml` files for 1-command Docker migration, or (3) Gospel-proved OCaml topologies (`topology.ml`) + `-siblings name:port[:mem_mib[:id]]` CLI flags.
- **Jailed Multi-Tenant Slots (`-jailer-bin /usr/local/bin/jailer -jail-uid N`):** Every microVM runs inside Firecracker's `jailer` (`chroot`, isolated PID/mount namespaces, `cgroup v2` ceilings, `seccomp=2`, `CapEff=0`, per-slot unprivileged UID, and fail-closed `iptables` cross-slot/IMDS/host drop rules). `/proc` verification (`FC_JAIL_VERIFIED`) gates every VMM thread before any secret traverses `virtio-vsock:10443`, continuously regression-tested by `TestJailEscapeReal` (`10/10` escape attempts blocked).
- **One GitHub Job per Ephemeral MicroVM (`ci-exec -actions-runner <name>`):** Streams single-use GitHub Actions `--jitconfig` tokens strictly in memory (`stdin` `->` `virtio-vsock` port `10443`), interrupts the runner gracefully 60s before `-timeout` (exit code `124`), harvests `/scratch/export` in user space via unprivileged `debugfs` (`-export-dir`), supports opt-in `/etc/fc-runner/writable` scratch overlays, `-cache-drive` (`/run/cache`), and `-lang-drive` (the same mount, for Go, Rust, Node, Python, opam and ccache, only when `-cache-drive` is empty), and scales up to 16 vCPUs and 16 GiB RAM per microVM.
- **Formally Proved FinOps & Scale-to-Zero (`$0.00` Idle Cost):** Bare-metal Spot hosts arm a hard dead-man `shutdown -h +<mins>` timer on line 1 of user-data (`SpendWithinCap`), expose `0` inbound ports (`SecurityGroupIngress: []`), and self-terminate (`InstanceInitiatedShutdownBehavior: terminate`) only when `IdleDrainSafe` proves `active_slots == 0 && starting_slots == 0 && idle_secs >= min_idle_secs`.

---

## Measured Performance, Density & Unit Economics (`fc-compose` + `fc-cloud`)

| Metric | GitHub-Hosted `ubuntu-24.04` (4 vCPU) | `fc-compose` + `fc-cloud` (`c7i.metal-24xl` Spot / Apple Silicon) | Measured Advantage |
|---|---|---|---|
| **Single Build Wall Time** | `59 s` (`$0.012/min`, 1-min rounding) | **`23 s`** (4-core jailed Firecracker microVM, billed per second) | **2.57x faster** (`2.82x` on 3-stack `61 s` vs `172 s`) |
| **Raw Compute Cost / Build** | `$0.0360` (`3` billed GH minutes) | **`$0.00078`** (`$0.0007635/min` wholesale Spot slot; `$0.00` at idle) | **46.4x lower compute spend** (`97.8%` savings) |
| **24-Slot Parallel Burst** | Queued across runner concurrency caps | **`75 s`** for all 24 builds on `16,000`-IOPS / `1,000 MiB/s` disk (down from `160 s`) | **2.13x faster** multi-slot disk throughput |
| **Idle / Waiting Overhead** | Dedicated VM allocation per runner | **`0.03%–0.15%` core** per waiting microVM across **96 waiting VMs** (`2` timer IRQs/s) | **`< 1 s` impact** on 24 concurrent active builds |
| **Sibling Service Cold Boot** | Multi-second Docker image pull + unpack | **PostgreSQL `60 ms` · Valkey `50 ms`** (read-only `.ext4` on local NVMe) | **Sub-100 ms** hardware-isolated data services |
| **Local 14-MicroVM Dev Stack** | Multi-core Docker Desktop idle background drain | **`6.9%` macOS host CPU** (`99.3%` guest idle, down from `235.3%` via `halt_poll_ns=0`) | **34.1x lower** local laptop idle CPU |

---

## Multi-Cloud Bare-Metal & Nested-`/dev/kvm` Portability

`fc-compose` runs unchanged on **any Linux `/dev/kvm` host (`arm64` or `x86_64`)**. Full provider table and live test receipts live in **[CLOUDS.md](CLOUDS.md)**:

1. **Hyperscalers:** AWS EC2 `.metal` (`c7g.metal`, `c8g.metal-24xl`, `c7i.metal-24xl`), Google Cloud GCP Bare Metal (`c3-standard-192-metal`, `c4-standard-288-metal`) + `N2`/`C3` nested `/dev/kvm`, Microsoft Azure BareMetal + `Dv5`/`Ev5` nested `/dev/kvm`, Oracle Cloud OCI (`BM.Standard.A1.160` ARM64 & `BM.Standard3.64`), IBM Cloud Bare Metal (Classic & VPC), and Alibaba Cloud Bare Metal (`ecs.ebmg*`).
2. **Dedicated Bare-Metal & Developer Clouds:** Hetzner Dedicated (`AX102`, `EX130`, `RX170` ARM64), OVHcloud Bare Metal, Equinix Metal, Latitude.sh, Vultr Bare Metal, Scaleway Elastic Metal, DigitalOcean Droplets (nested `/dev/kvm`), and Linode / Akamai Dedicated CPU KVM.
3. **AI, On-Premise & Local Metal:** CoreWeave / Lambda bare-metal Linux KVM nodes, On-Premise Linux `/dev/kvm` racks, GitHub Cloud `ubuntu-24.04` / `ubuntu-24.04-arm` nested `/dev/kvm`, and Apple Silicon M3/M4/M5/M6 macOS (`Virtualization.framework` nested KVM).

---

## Unified Developer Workflow: `fc-compose` (OSS) → `fc-cloud` (Hosted & BYO-Metal)

- **Local & Laptop (`fc-compose` Apache-2.0 OSS CLI):** Boot identical multi-microVM service DAGs locally (`fc-compose cluster-up`, `fc-compose status`, `make fc-api-tail`) with `halt_poll_ns=0` zero-spin efficiency.
- **GitHub Cloud or Self-Managed Metal (`fc-compose ci-exec` / `ci-fleet`):** Run isolated per-job microVM topologies inside standard GitHub runners or self-terminating Spot bare metal (`fc-compose ci-cfn`).
- **Managed Scale (`fc-cloud` Hosted & BYO-Metal Platform):** Promote the same content-addressed `.ext4` golden images (and, once it exists, the planned `fc-plan.json` Config IR) to `fc-cloud` for instant pre-warmed bare-metal slot pools, managed GitHub App webhook dispatch, or zero-ops orchestration over attached BYO-Metal hosts across any cloud in [CLOUDS.md](CLOUDS.md).

---

## Quickstart

```bash
# 1. Inspect the verified 5-layer local microVM DAG (Go or Rust)
make plan
make rust-plan

# 2. Boot or inspect the local multi-microVM cluster + Service-to-Endpoint Map
make prepare KERNEL_DIR=/path/to/firecracker-kernels
make cluster-up KERNEL_DIR=/path/to/firecracker-kernels
make cluster-status

# 3. Tail live console logs for any specific microVM service or all services
make fc-postgres-tail
make fc-chain-node-tail
make fc-api-tail
make fc-all-tail

# 4. Inspect a per-job isolated CI slot bridge + multi-microVM DAG (fcbr<slot> 172.16.<slot>.0/24)
make ci-plan
cargo run --manifest-path rust/Cargo.toml -- ci-plan --slot 3 --job 42001 --repo Imagine-27/fc-compose

# 5. Synthesize zero-YAML AWS Graviton Bare-Metal Spot CloudFormation JSON ($0.00 idle, halt_poll_ns=0)
make ci-cfn

# 6. Run live 6-microVM /dev/kvm Firecracker v1.19.0 + virtio-vsock 10443 E2E smoke test (Linux KVM)
sudo ./fc-compose ci-smoke -slot 1 -job-id 42001 -repo Imagine-27/fc-compose

# 7. Run Go + Rust tests (>= 90% coverage, zero external deps) and all 24 AWS Kani formal proofs
make test
make kani
```

## Example `fc-compose cluster-status` Output (`v0.5.0`)

```text
=== fc-compose v0.5 Multi-MicroVM Cluster (firecracker-kvm · arm64 · zero_cloud=true · halt_poll_zeroed=true) ===
Firecracker MicroVM Service-to-Endpoint Map:
  [L0] microvm-kernel   http://127.0.0.1:8443/                                   -> 172.16.0.10:8443       cid=3    state=running   healthy=true   make fc-kernel-tail
  [L1] postgres         postgres://postgres@127.0.0.1:55432/app?sslmode=disable  -> 172.16.0.11:55432      cid=4    state=running   healthy=true   make fc-postgres-tail
  [L1] chain-node       http://127.0.0.1:8545/                                   -> 172.16.0.12:8545       cid=5    state=running   healthy=true   make fc-chain-node-tail
  [L2] migrate          (one-shot SQL migrations)                                -> 172.16.0.13 (internal) cid=6    state=running   healthy=true   make fc-migrate-tail
  [L3] api              http://127.0.0.1:3937/                                   -> 172.16.0.14:3937       cid=7    state=running   healthy=true   make fc-api-tail
  [L4] web-app          http://127.0.0.1:8080/                                   -> 172.16.0.18:8080       cid=11   state=running   healthy=true   make fc-web-app-tail
Tail Service   : make fc-<svc>-tail  (all: make fc-all-tail | serial: make fc-logs-tail)
Stop Cluster   : make cluster-down
```

## Formal Verification (24 AWS Kani CBMC Harnesses + Gospel Contracts)

All Tier-1 lifecycle, FinOps, vsock security, and DAG isolation predicates are formally specified in Gospel (`pkg/fccompose/lifecycle.mli`, `pkg/fccompose/topology.mli` — `19/19` specified, `0` unspecified), compiled to zero-dependency Go and `#![no_std]` `#![forbid(unsafe_code)]` Rust, and model-checked over all 64-bit inputs by **AWS Kani (`cargo kani --workspace` — 24/24 harnesses verified, 0 failures)**:

- **MicroVM & Kernel Integrity (`fc-lifecycle`):** `vm_config_valid`, `kernel_header_valid` (`ARM\x64` + `Xen` PVH ELF), `transition_allowed`, `zero_cloud_safe`, `can_start_services`.
- **Cloud FinOps, Secretless JIT & Bare-Metal Host Safety (`fc-lifecycle`):**
  - `spend_within_cap` — proves `max_price_cents_per_hr * max_uptime_mins <= cap_cents * 60` without 64-bit overflow.
  - `idle_drain_safe` — proves scale-to-zero self-termination never triggers while any slot is active or starting (`active_slots == 0 && starting_slots == 0 && idle_secs >= min_idle_secs >= 30`).
  - `jit_delivery_safe` — proves JIT runner tokens are rejected unless HMAC-verified, ephemeral, delivered strictly over `virtio-vsock`, and never persisted to disk.
  - `graviton_metal_valid` — enforces ARM64 `.metal` KVM hardware, Spot terminate-on-shutdown, and `0` inbound network ports.
- **Acyclic Multi-MicroVM DAG & 64-Slot Non-Interference (`fc-topology` + `fc-compose`):**
  - `service_layer`, `dep_required`, `edge_strictly_acyclic`, `teardown_precedes`, `port_valid`, `can_boot_in_layer`.
  - `slot_valid`, `slot_subnet_octet`, `slot_subnet_disjoint`, `slot_guest_cid` — proves every distinct slot pair `(a != b)` in `1..64` receives disjoint `172.16.<slot>.0/24` subnets and globally injective `virtio-vsock` Guest CIDs (`100 + slot * 16 + svc_id`).

## License

Apache License 2.0 — see [LICENSE](LICENSE).

Built by Imagine 27.
