[![GitProof: Cryptographically Sealed](https://gitproof.legendrail.com/badge.svg)](https://gitproof.legendrail.com)

# fc-compose

**Zero-YAML Multi-MicroVM Compose & Ephemeral Graviton Spot CI Engine for AWS Firecracker — Native Rust (`#![forbid(unsafe_code)]`, `#![no_std]` kernel crates) & Pure Go, Zero External Dependencies, 24 AWS Kani Formal Proofs.**

> **Zero third-party dependencies in either language:** Use the **Rust workspace** (`rust/`, zero external Cargo crates, **24 `#[cfg(kani)]` AWS Kani CBMC proof harnesses**) **or** the **pure Go CLI** (`go >= 1.24`, zero external Go modules) — both are compiled from the exact same Gospel-specified OCaml kernels (`lifecycle.{mli,ml}`, `topology.{mli,ml}`). Zero Docker, zero Kubernetes, zero YAML.

AWS Firecracker is intentionally a single-microVM VMM. Multi-service local orchestration and multi-service CI jobs normally force teams back into Kubernetes, `containerd`, Docker-in-VM (`dockerd`), or fragile whitespace-sensitive YAML files.

`fc-compose` gives you Docker Compose ergonomics for **AWS Firecracker microVMs** — both **locally** (Linux KVM + macOS Apple Silicon) and as a **Scale-to-Zero AWS Graviton Bare-Metal Spot GitHub Actions CI Pipeline** (`v0.4.0`):

- **Alpine Linux 3.21 Golden Rootfs Standard (`fc-compose ci-exec` on GitHub Cloud `/dev/kvm` + AWS Graviton Spot):** Every Firecracker guest microVM standardizes on immutable read-only **Alpine Linux 3.21 (`alpine-minirootfs-3.21.3`)** `.ext4` rootfs images (`IsReadOnly: true`) paired with `overlayfs`-backed volatile `tmpfs` RAM for JIT runner credentials (`token_on_disk: false`), pre-warmed Go stdlib/module overlay caches, optional read-only `/scratch/export` artifact harvesting (`-export-dir`) prior to slot wipe, and ephemeral per-job `.ext4` scratch drives shredded on teardown — running directly on GitHub Cloud `ubuntu-24.04` `/dev/kvm` runners (`$0.00` AWS EC2 spend) or AWS Graviton `.metal` Spot hosts.
- **Adaptive Single-VM & Multi-MicroVM Service DAGs per CI Job (zero Docker-in-VM):** Pure compiler/library repos (`SingleVMRunnerTopology`) boot a lightweight 1-microVM ephemeral `gh-runner`, while stateful service repos (`CITopology`) boot an isolated `fcbr<slot>` (`172.16.<slot>.0/24`) bridge running sibling `postgres`, `chain-node`, `migrate`, and `api` microVMs alongside `gh-runner` — shardable across host slot ranges via `-min-slot`, `-max-slots`, and `-only-repos`.
- **Jailed slots (`ci-exec` and `ci-smoke`, `-jailer-bin /usr/local/bin/jailer -jail-uid N`):** every microVM process runs under Firecracker's `jailer` in its own chroot, mount and PID namespaces and cgroup v2 limits, as an unprivileged user you choose (give each slot its own). Firecracker's seccomp filters stay on. Before a job is delivered, the engine reads `/proc` for every VMM thread and refuses the job unless all of that is in force (`FC_JAIL_VERIFIED`). With or without a jail, a job cannot reach other slots, link-local services such as instance metadata, or the host, and a blocking rule that fails to install stops the boot. Exported files are read with `debugfs`, never by mounting the guest's drive; a jailed slot also needs `setpriv`. Run the escape test as root on Linux: `FC_JAIL_REAL=/usr/local/bin/jailer go test ./pkg/fccompose -run TestJailEscapeReal -v`.
- **One GitHub job per microVM (`ci-exec -actions-runner <name>`):** GitHub's own runner comes from a read-only drive, `<golden-dir>/<name>.ext4`, shared by every runner image. Its single-use JIT config is read from standard input and stays in memory, never in an argument or a file on the host. `-timeout` ends a job at its limit: a minute before it, the guest interrupts GitHub's runner, so GitHub hears at once that the job is over, and at the limit the host stops the microVM. `-job-wait` stops a runner that GitHub gives no job, and `-deny-tcp` closes outbound ports for the slot. The exit code is the job's own: 124 means it ran out of time, 125 that the guest vanished. SIGINT or SIGTERM tears the slot down first. A microVM can have up to 16 vCPUs and 16 GiB.
- **A system disk the job can change:** a runner image that holds the file `/etc/fc-runner/writable` gets a layer on the job's own scratch drive as its root, so `apt-get install` works; the image underneath stays read-only and the layer goes with the slot. An image that holds the program `/etc/fc-runner/exec` has it started in place of the job's command, with that command as its arguments, to start a daemon or change user first. Images without these files behave as before.
- **Caller-named sibling microVMs (`ci-exec -siblings`):** `-siblings name:port[:mem_mib[:id]],...` boots up to eight caller-named sibling microVMs beside the runner, each from `<golden-dir>/<name>.ext4`, at `172.16.<slot>.<10+id>`. An image supplies its own service through an executable `/etc/fc-service/start`; the guest init runs it, waits for the port, and prints `FC_SERVICE_READY` with the guest uptime (`uptime_ms`) and the uptime at which the service was launched (`init_ms`), so kernel boot and service start are reported separately (`FC_SIBLING_READY ... guest_uptime_ms=… service_start_ms=…`). The runner gets each address as `FC_SVC_<NAME>=ip:port` and is held until every sibling accepts a TCP connection. `-runner-image` picks the runner's rootfs by name, and `-cache-drive` attaches a third drive mounted at `/run/cache` (`FC_CACHE_DIR`). Named siblings boot with the kernel's own log quieted; warnings, errors and everything the guest init prints are still written.
- **Secretless `virtio-vsock` JIT runner injection:** Single-use GitHub Actions `generate-jitconfig` payloads are minted in host RAM on signed `workflow_job.queued` webhooks and streamed directly over Firecracker's `virtio-vsock` Unix domain socket (`CONNECT 10443`) — no runner registration token ever touches a rootfs image, disk file, or kernel command line.
- **Formally proved FinOps & Scale-to-Zero (`$0.00` idle cost):** ARM64 Graviton bare-metal Spot hosts (`c7g.metal`, `c8g.metal-24xl`, `c9g.metal-48xl`) arm a hard dead-man `shutdown -h +<mins>` timer on line 1 of user-data (enforcing `SpendWithinCap`), enforce zero inbound ports (`SecurityGroupIngress: []`), and self-terminate (`InstanceInitiatedShutdownBehavior: terminate`) only when `IdleDrainSafe` proves `active_slots == 0 && starting_slots == 0 && idle_secs >= min_idle_secs`.

## Quickstart

```bash
# 1. Inspect the verified 5-layer local microVM DAG (Go or Rust)
make plan
make rust-plan

# 2. Inspect a per-job isolated CI slot bridge + multi-microVM DAG (fcbr<slot> 172.16.<slot>.0/24)
make ci-plan
cargo run --manifest-path rust/Cargo.toml -- ci-plan --slot 3 --job 42001 --repo Imagine-27/fc-compose

# 3. Synthesize zero-YAML AWS Graviton Bare-Metal Spot CloudFormation JSON ($0.00 idle cost)
make ci-cfn

# 4. Inspect multi-repo self-hosted runner label cutover & 12-repo zero-inbound fleet poller
make ci-cutover
make ci-fleet

# 5. Run live 6-microVM /dev/kvm Firecracker v1.19.0 + virtio-vsock 10443 E2E smoke test (Linux KVM root)
sudo ./fc-compose ci-smoke -slot 1 -job-id 42001 -repo Imagine-27/fc-compose

# 6. Run Go + Rust tests and all 24 AWS Kani CBMC formal proofs
make test
make kani
```

## Local Multi-MicroVM Cluster Commands

```bash
# Verify Firecracker kernel binary headers (ARM64 ARM\x64 or amd64 Xen PVH) + SHA-256 manifest
make prepare KERNEL_DIR=/path/to/firecracker-kernels

# Boot or tear down a multi-microVM topological cluster (layer health gates + reverse-DAG teardown)
make cluster-up KERNEL_DIR=/path/to/firecracker-kernels
make cluster-status
make cluster-down
```

## Example `fc-compose ci-plan` Output (`v0.4.0`)

```text
=== Zero-YAML Ephemeral Firecracker CI Job Slot #1 (Imagine-27/fc-compose job=42001) ===
Bridge: fcbr1 (172.16.1.1/24)  Subnet: 172.16.1.0/24  Labels: [self-hosted,linux,arm64,fc-compose]

  [L0] microvm-kernel  ip=172.16.1.10  tap=tap-s1v0    cid=116  http://172.16.1.10:8443/
  [L1] postgres        ip=172.16.1.11  tap=tap-s1v1    cid=117  postgres://172.16.1.11:55432
  [L1] chain-node      ip=172.16.1.12  tap=tap-s1v2    cid=118  http://172.16.1.12:8545/
  [L2] migrate         ip=172.16.1.13  tap=tap-s1v3    cid=119  (one-shot)
  [L3] api             ip=172.16.1.14  tap=tap-s1v4    cid=120  http://172.16.1.14:3937/
  [L4] gh-runner       ip=172.16.1.21  tap=tap-s1v11   cid=127  vsock://127:10443/jit-runner [ephemeral --jitconfig]
```

## Formal Verification (24 AWS Kani CBMC Harnesses + Gospel Contracts)

All Tier-1 lifecycle, FinOps, vsock security, and DAG isolation predicates are formally specified in Gospel (`pkg/fccompose/lifecycle.mli`, `pkg/fccompose/topology.mli` — `19/19` specified, `0` unspecified), compiled to zero-dependency Go and `#![no_std]` `#![forbid(unsafe_code)]` Rust, and model-checked over all 64-bit inputs by **AWS Kani (`cargo kani --workspace` — 24/24 harnesses verified, 0 failures)**:

- **MicroVM & Kernel Integrity (`fc-lifecycle`):** `vm_config_valid`, `kernel_header_valid` (`ARM\x64` + `Xen` PVH ELF), `transition_allowed`, `zero_cloud_safe`, `can_start_services`.
- **Cloud FinOps, Secretless JIT & Graviton Host Safety (`fc-lifecycle`):**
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
