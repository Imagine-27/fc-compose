# Coverage Matrix — `Imagine-27/fc-compose`

One number per lane. A number from one lane says nothing about another.

## Unit lane — `go test -cover ./...`, the Go half of `make test` (measured 2026-12-27)

| Package | Statements | Source |
|---|---|---|
| `cmd/fc-compose` | 94.2% | measured, `go test -count=1 -race -cover ./...` |
| `cmd/fc-guest-init` | 45.1% | measured, `go test -count=1 -race -cover ./...` |
| `pkg/fccompose` | 91.0% | measured, `go test -count=1 -race -cover ./...` |

## Boot lane — Firecracker CI E2E workflow

Boots the built-in topology under `/dev/kvm` on every pull request, once without the jail and once with it, and runs `TestJailEscapeReal`: ten escape attempts that must fail in the jail and succeed outside it. It passes or fails; it reports no statement coverage.

## Lanes not measured

| Lane | What is missing | What would measure it |
|---|---|---|
| Guest init as PID 1 | Most of `cmd/fc-guest-init` (mounts, network, service start, power-off) runs only inside a guest, so the unit lane cannot reach it | A coverage build of the guest init that writes its counters to the scratch drive before power-off |
| Named siblings in this repository's CI | The E2E workflow boots the built-in topology, not `-siblings`; that path is booted by a downstream image build | An E2E job here that boots two small named images |
| Rust crates | `make test` runs them; no coverage is taken | `cargo llvm-cov` in CI |

## Proof lane — `make kani` (measured 2026-12-23)

24 of 24 harnesses verified, including the new microVM size bounds (`#9`).

## History

- 2026-12-29: two architecture pictures and corrections of the documents (`#25`, `#26`); no code changed, nothing measured again.
- 2026-12-27: `v0.5.0` zero-spin KVM `halt_poll_ns=0` + local `.ext4` drive staging (`#19`), full `Firecracker MicroVM Service-to-Endpoint Map` + static-pattern `make fc-*-tail` targets (`#20`), zero-spin sibling service profiles & launchers (`#21`), `CLOUDS.md` + `docs/ARCHITECTURE.md`.
- 2026-12-26: a minute before `-timeout` the guest interrupts GitHub's runner, so GitHub hears at once that the job is over; either way the exit code is 124.
- 2026-12-23: `-actions-runner`, `-timeout`, `-job-wait`, `-deny-tcp`; microVMs up to 16 vCPUs and 16 GiB (`#9`).
- 2026-12-23: `-jailer-bin` and `-jail-uid`, with the jailed boot and the escape test.
- 2026-12-23: first version, with `ci-exec -siblings`, `-runner-image` and `-cache-drive`.
