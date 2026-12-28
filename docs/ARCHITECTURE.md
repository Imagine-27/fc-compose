# `fc-compose` Architecture (`v0.5.0`)

`fc-compose` is a zero-dependency, formally verified multi-microVM orchestrator and ephemeral CI engine for **AWS Firecracker**, implemented in both **pure Go** (`go >= 1.24`, zero external Go modules) and **native Rust** (`#![forbid(unsafe_code)]`, `#![no_std]` kernel crates, zero external Cargo crates, **24 AWS Kani CBMC proof harnesses**) from shared Gospel-specified OCaml kernels (`pkg/fccompose/lifecycle.{mli,ml}`, `pkg/fccompose/topology.{mli,ml}`).

For per-provider cloud and bare-metal `/dev/kvm` test receipts, see **[CLOUDS.md](../CLOUDS.md)**.

---

## 1. Zero-Spin KVM Halt-Poll, Local `.ext4` Staging & Sibling Idle Discipline (`34x` Idle CPU Reduction)

Running 10–64 concurrent Firecracker microVMs per host exposes three classic CPU spin multipliers that do not show up in single-VM benchmarks:

1. **Host KVM Halt-Polling (`halt_poll_ns=0`, `#19`):**
   - Linux's `kvm` kernel module defaults `/sys/module/kvm/parameters/halt_poll_ns` to `200000` (200 µs of host kernel busy-spinning on every guest `HLT` / ARM64 `WFI` transition before yielding the physical core). Across 14+ microVMs with occasional background wakeups, host `kvm` halt-polling burned **235.3% host CPU while completely idle**.
   - `ClampKVMHaltPoll` (`pkg/fccompose/ci_kvm.go`) clamps `/sys/module/kvm/parameters/halt_poll_ns` to `0` automatically during `fc-compose up`, `cluster-up`, `ci-exec`, `ci-smoke`, and in synthesized `ci-cfn` bare-metal user-data (`pkg/fccompose/ci_aws.go`). Guest `HLT`/`WFI` instructions yield the physical CPU immediately, dropping 14-microVM idle utilization **34x** from **235.3% to 6.9% host CPU** (**99.3% guest idle**).
2. **Guest-Local NVMe / `ext4` Drive Staging (`StageReadOnlyExt4Local`, `#19`):**
   - Backing Firecracker virtio-block drives directly off host-shared `virtiofs`, `9p`, `nfs`, `cifs`, or `fuse.*` mounts routes every guest page fault through FUSE/network queues, inducing host vCPU spin and breaking cross-device `jailer` hard-links.
   - `StageReadOnlyExt4Local` inspects `/proc/mounts` (`MountFSTypeForPath` + `IsSharedOrNetworkFSType`), validates every read-only `.ext4` artifact (`ValidateReadOnlyExt4Drive`), and atomically caches shared-mount `.ext4` drives onto local NVMe/ext4 storage before writing `vm-*.json` or entering Firecracker's `jailer`.
3. **Zero-Spin Sibling Service Discipline (`#21`):**
   - `DefaultSiblingProfile`, `ValidateZeroSpinSiblingArgs`, and `RenderZeroSpinServiceScript` (`pkg/fccompose/ci_siblings.go`) enforce strict zero-spin idle modes across all sibling microVMs:
     - **`on-tx-automine` (`chain-node`, `anvil`, `reth`, `geth`):** Mines blocks strictly on incoming transactions; rejects periodic block-mining flags (`--block-time`, `-b`, `--blockTime`, non-zero `--dev.period`).
     - **`wakeable-long-poll` (`sqs`, `queue`, `worker`, `pubsub`):** Enforces epoll/condvar long-polling (`WaitTimeSeconds=20`, `MinPollFloorMillis=250`) and rejects sub-50ms poll intervals (`MinZeroSpinPollFloor = 50ms`) or `--busy-poll`.
     - **`event-driven` (`postgres`, `valkey`, `api`, `microvm-kernel`):** Relaxes background database/cache timers (`autovacuum=off`, `bgwriter_delay=10000ms`, `wal_writer_delay=10000ms`, Valkey `--hz 1`) so idle services block cleanly in `epoll_wait`.
     - **`oneshot-halt` (`migrate`):** Executes schema migrations once and parks in `HLT`/`WFI`.
   - All non-runner sibling microVMs boot with `quiet` kernel command-line discipline (`fc.idle=<mode>`) so emulated 115200-baud UART output never stalls boot or burns VMM threads, while `gh-runner` preserves full diagnostic kernel logs.
4. **Live Bare-Metal Density & Disk Throughput (`c7i.metal-24xl` Spot Receipts, `2026-12-27`):**
   - **96 waiting microVMs (`24` slots) beside `24` active builds:** Each waiting microVM draws **`0.03%–0.15%` of a core** (`2` timer interrupts/core/sec on tickless guest `vmlinux`), slowing 24 active builds by **`< 1 s`**; golden image verification enforces `< 1.0%` core per sibling service, `< 0.5%` per runner, and `< 25` timer IRQs/core/sec alongside `halt_poll_ns=0` and `halt_poll_ns_grow=0`.
   - **High-Throughput Block I/O (`16,000` IOPS & `1,000 MiB/s`):** Provisioning host block storage at `16,000` IOPS and `1,000 MiB/s` eliminates 24-slot disk contention, cutting 24-concurrent-build completion time from **`160 s` down to `75 s`** (**2.13x faster**).

---

## 2. Full Service-to-Endpoint Map & Live `make fc-*-tail` Observability (`#20`)

`fc-compose up`, `status`, `cluster-up`, and `cluster-status` emit an aligned **`Firecracker MicroVM Service-to-Endpoint Map`** linking every topological layer (`L0..L4`), host URL, deterministic guest `172.16.0.<10+id>:<port>` endpoint, `virtio-vsock` Guest CID, health probe state, and live per-service `Makefile` log target:

```text
Firecracker MicroVM Service-to-Endpoint Map:
  [L0] microvm-kernel   http://127.0.0.1:8443/                                   -> 172.16.0.10:8443       cid=3    state=running   healthy=true   make fc-kernel-tail
  [L1] postgres         postgres://postgres@127.0.0.1:55432/app?sslmode=disable  -> 172.16.0.11:55432      cid=4    state=running   healthy=true   make fc-postgres-tail
  [L1] chain-node       http://127.0.0.1:8545/                                   -> 172.16.0.12:8545       cid=5    state=running   healthy=true   make fc-chain-node-tail
  [L2] migrate          (one-shot SQL migrations)                                -> 172.16.0.13 (internal) cid=6    state=running   healthy=true   make fc-migrate-tail
  [L3] api              http://127.0.0.1:3937/                                   -> 172.16.0.14:3937       cid=7    state=running   healthy=true   make fc-api-tail
Tail Service   : make fc-<svc>-tail  (all: make fc-all-tail | serial: make fc-logs-tail)
```

Static-pattern targets in `Makefile` (`fc-logs-tail`, `fc-all-tail`, `fc-kernel-tail`, `fc-postgres-tail`, `fc-chain-node-tail`, `fc-migrate-tail`, `fc-api-tail`, `fc-runner-tail`, etc.) automatically resolve the latest active CI slot log (`ci-work/slot-*/<svc>.log`) or local cluster console (`microvm-<svc>.log`).

---

## 3. Raw `.ext4` Content-Addressed Image Storage (Zero Docker / Zero ECR)

`fc-compose` eliminates OCI tar-layer unpacking, container registries (ECR / Docker Hub), `overlay2` daemon state, and `containerd` attack surface:

```text
Build Once (mkfs.ext4 -d rootfs/)
   │
   ▼
Content-Addressed Artifact (<name>-<sha256>.ext4 + SHA256SUMS + Ed25519 Release Signature)
   │
   ├──► S3 / S3-Compatible Object Storage (AWS S3, Cloudflare R2, GCS, MinIO)
   └──► GitHub Releases (immutable versioned golden bundles)
           │
           ▼
Host NVMe Read-Only Cache (/var/lib/fc-cloud/golden/<name>.ext4, IsReadOnly: true, 0444)
           │
           ├──► Slot #1 microVM: vda = golden/<name>.ext4 (RO), vdb = slot-01-scratch.ext4 (RW ephemeral)
           └──► Slot #N microVM: vda = golden/<name>.ext4 (RO), vdb = slot-N-scratch.ext4 (RW ephemeral)
```

- **Zero Unpack Latency:** Golden `.ext4` filesystems are attached directly to Firecracker's `virtio-blk` controller (`IsReadOnly: true`). Page cache blocks are shared safely in host RAM across 64 concurrent slots while each slot writes strictly to its ephemeral per-job `vdb` `.ext4` scratch drive (wiped on teardown after optional user-space `debugfs rdump` artifact harvesting).
- **Cryptographic Provenance:** Every kernel (`vmlinux` / `Image`) and `.ext4` rootfs is verified against pinned `SHA256SUMS` and Ed25519 release signatures before entering `/var/lib/fc-cloud/golden/`. Kernel binary headers (`ARM\x64` magic at `+0x38` on `arm64`, `ELF64` + `XEN_ELFNOTE_PHYS32_ENTRY` PVH note on `amd64`) are gated by `KernelHeaderValid`.

---

## 4. Three Front Doors → One Proved `fc-plan.json` Config IR (Zero New YAML DSL)

Developers never learn or maintain a proprietary YAML dialect. Three ergonomic front doors compile into one deterministic, formally verified `fc-plan.json` intermediate representation (IR) checked by the Gospel + AWS Kani DAG and isolation predicates (`ValidateTopology`, `SlotSubnetDisjoint`, `SlotGuestCid`, `VmConfigValid`):

```text
  ┌──────────────────────────────────────────┐
  │ 1. AWS CDK / CloudFormation JSON         │
  │    (from-cdk: synthesized stack + drift) │
  └────────────────────┬─────────────────────┘
                       │
  ┌────────────────────▼─────────────────────┐      ┌─────────────────────────────────────┐
  │ 2. Existing Docker Compose               │─────►│   Proved fc-plan.json Config IR     │
  │    (from-compose: 1-cmd compose.yaml)    │      │ • Strict Acyclic Layer Ranks L0..L4 │
  └────────────────────▲─────────────────────┘      │ • Disjoint 172.16.<slot>.0/24 CIDR  │
                       │                            │ • Injective virtio-vsock CIDs       │
  ┌────────────────────┴─────────────────────┐      │ • Zero-Spin Idle & Jail Contracts   │
  │ 3. Proved OCaml Topology + CLI Flags     │      └──────────────────┬──────────────────┘
  │    (topology.ml / -siblings name:port)   │                         │
  └──────────────────────────────────────────┘                         ▼
                                                        Firecracker VMM + Jailer (/dev/kvm)
```

1. **`from-cdk` (Infrastructure-Parity Front Door):** Compiles synthesized AWS CDK / CloudFormation templates (`RDS`/`Aurora` → `postgres.ext4`, `SQS` → zero-spin long-poll queue sibling, `ECS`/`Lambda` → service microVMs) directly into `fc-plan.json`, guaranteeing drift parity between production IaC and ephemeral PR test slots.
2. **`from-compose` (One-Command Docker Migration Front Door):** Imports legacy `compose.yaml` / `docker-compose.yml` service graphs (`ports`, `depends_on`, healthchecks, memory limits) into `fc-plan.json` so teams migrate off Docker-in-VM in one command without rewriting workflows.
3. **Proved OCaml Kernel + `-siblings` CLI Front Door:** Zero-config `topology.ml` (lifted identically to Go and `#![no_std]` Rust) and inline `fc-compose ci-exec -siblings postgres16:5432:256,valkey8:6379` flags for instant zero-file multi-VM CI jobs.

---

## 5. Multi-Cloud Bare-Metal & Nested-`/dev/kvm` Portability Summary

Because `fc-compose` depends only on the Linux kernel's `/dev/kvm`, `iproute2`/`iptables`, `e2fsprogs` (`mkfs.ext4`, `debugfs`), and the single static `firecracker` (+ `jailer`) binary, workloads move identically across every cloud and local metal tier (full status matrix in **[CLOUDS.md](../CLOUDS.md)**):

- **Hyperscalers:** AWS EC2 `.metal` (`c7g.metal`, `c8g.metal-24xl`, `c7i.metal-24xl`), Google Cloud GCP Bare Metal (`c3-standard-192-metal`, `c4-standard-288-metal`) + `N2`/`C3` nested `/dev/kvm`, Microsoft Azure BareMetal + `Dv5`/`Ev5` nested `/dev/kvm`, Oracle Cloud OCI (`BM.Standard.A1.160` ARM64 & `BM.Standard3.64`), IBM Cloud Bare Metal (Classic & VPC), and Alibaba Cloud Bare Metal (`ecs.ebmg*`).
- **Dedicated Bare-Metal & Developer Clouds:** Hetzner Dedicated (`AX102`, `EX130`, `RX170` ARM64), OVHcloud Bare Metal, Equinix Metal, Latitude.sh, Vultr Bare Metal, Scaleway Elastic Metal, DigitalOcean Droplets (nested `/dev/kvm`), and Linode / Akamai Dedicated CPU KVM.
- **AI, On-Premise & Local Metal:** CoreWeave / Lambda bare-metal Linux KVM nodes, Customer On-Premise Linux `/dev/kvm` racks, GitHub Cloud `ubuntu-24.04` / `ubuntu-24.04-arm` nested `/dev/kvm`, and Apple Silicon M3/M4/M5/M6 macOS (`Virtualization.framework` nested KVM).

---

## 6. Unified Workflow: `fc-compose` (Apache-2.0 OSS CLI) → `fc-cloud` (Hosted & BYO-Metal Platform)

`fc-compose` and `fc-cloud` share the exact same `fc-plan.json` Config IR, golden `.ext4` rootfs format, and `virtio-vsock` execution protocol:

| Stage | Tooling | Execution Environment | Developer Experience |
|---|---|---|---|
| **1. Local Dev & Apple Silicon** | `fc-compose up` / `cluster-up` / `make fc-<svc>-tail` | Local Linux `/dev/kvm` or macOS `Virtualization.framework` nested KVM | Sub-second microVM boot, full `Service-to-Endpoint Map`, `halt_poll_ns=0` zero battery drain, zero Docker Desktop. |
| **2. Free Cloud CI** | `fc-compose ci-exec` | GitHub Cloud `ubuntu-24.04` / `ubuntu-24.04-arm` nested `/dev/kvm` | Drop-in GitHub Actions step booting jailed multi-microVM sibling topologies at `$0.00` extra infra spend. |
| **3. BYO-Metal Spot Fleet** | `fc-compose ci-cfn` / `ci-fleet` / `ci-daemon` | Team's own AWS Graviton `.metal` Spot, Hetzner, OCI, GCP, or On-Prem racks | Zero-inbound outbound HTTPS queue poller, hard `SpendWithinCap` dead-man timer, automatic scale-to-zero drain. |
| **4. Managed `fc-cloud`** | `fc-cloud` Hosted Control Plane + S3 `.ext4` Golden Registry | Managed multi-region bare-metal slot pools or customer-attached BYO-Metal nodes | Pre-warmed NVMe `.ext4` caches, instant org-wide GitHub App JIT runners, cryptographic execution receipts, zero ops. |
