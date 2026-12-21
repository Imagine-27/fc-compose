ARCH ?= arm64
KERNEL_DIR ?= $(HOME)/sgyal-os/build/firecracker

.PHONY: build test init plan prepare up down status logs smoke cluster-up cluster-down cluster-status ci-plan ci-cfn ci-cutover ci-fleet ci-smoke kani

build: ## Build fc-compose binary
	@go build -o fc-compose ./cmd/fc-compose

test: ## Run Go + Rust tests (zero external dependencies)
	@go vet ./...
	@go test -count=1 -race -cover ./...
	@cargo test --manifest-path rust/Cargo.toml --workspace

kani: ## Run all 24 AWS Kani CBMC formal verification harnesses
	@cargo kani --manifest-path rust/Cargo.toml --workspace

rust-plan: ## Print the Zero-YAML DAG using the native Rust crate (#![forbid(unsafe_code)])
	@cargo run --manifest-path rust/Cargo.toml -- plan

ci-plan: ## Print per-job isolated CI slot bridge + multi-microVM DAG plan
	@go run ./cmd/fc-compose ci-plan

ci-cfn: ## Emit deterministic zero-YAML AWS Graviton Bare-Metal Spot CloudFormation JSON
	@go run ./cmd/fc-compose ci-cfn

ci-cutover: ## Print multi-repo self-hosted runner label cutover matrix
	@go run ./cmd/fc-compose ci-cutover

ci-fleet: ## Show zero-inbound 12-repo Firecracker CI fleet configuration
	@go run ./cmd/fc-compose ci-fleet

init: ## Initialize a local zero-YAML fc-compose workspace
	@go run ./cmd/fc-compose init

plan: ## Print the Zero-YAML OCaml-verified MicroVM Compose DAG
	@go run ./cmd/fc-compose plan

prepare: ## Verify Firecracker kernel headers and emit build/firecracker/manifest.json
	@go run ./cmd/fc-compose prepare -kernel-dir "$(KERNEL_DIR)" -arch "$(ARCH)"

up: ## Boot the Firecracker / QEMU microVM and print all local endpoints
	@go run ./cmd/fc-compose up -kernel-dir "$(KERNEL_DIR)" -arch "$(ARCH)"

down: ## Stop the microVM cleanly and remove stale vsock sockets
	@go run ./cmd/fc-compose down -kernel-dir "$(KERNEL_DIR)" -arch "$(ARCH)"

status: ## Show live microVM status and clickable endpoints
	@go run ./cmd/fc-compose status -kernel-dir "$(KERNEL_DIR)" -arch "$(ARCH)"

logs: ## Print microVM serial console logs
	@go run ./cmd/fc-compose logs -kernel-dir "$(KERNEL_DIR)" -arch "$(ARCH)"

smoke: ## Run live Firecracker kernel boot & zero-cloud smoke check
	@go run ./cmd/fc-compose smoke -kernel-dir "$(KERNEL_DIR)" -arch "$(ARCH)"

cluster-up: ## Boot multi-microVM Firecracker cluster layer-by-layer with health gates
	@go run ./cmd/fc-compose cluster-up -kernel-dir "$(KERNEL_DIR)" -arch "$(ARCH)"

cluster-down: ## Tear down multi-microVM cluster in exact reverse DAG order
	@go run ./cmd/fc-compose cluster-down -kernel-dir "$(KERNEL_DIR)" -arch "$(ARCH)"

cluster-status: ## Show live multi-microVM cluster status across all layers
	@go run ./cmd/fc-compose cluster-status -kernel-dir "$(KERNEL_DIR)" -arch "$(ARCH)"
