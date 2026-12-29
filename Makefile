ARCH ?= arm64
KERNEL_DIR ?= $(HOME)/sgyal-os/build/firecracker
BUILD_DIR ?= build/firecracker
TAIL_FOLLOW ?= -f

FC_TAIL_SERVICES := kernel microvm-kernel postgres chain-node migrate api worker notary explorer web-app admin-console edge-gateway runner gh-runner postgres16 valkey8 anvil sqs queue
FC_TAIL_TARGETS  := $(patsubst %,fc-%-tail,$(FC_TAIL_SERVICES))

.PHONY: build test init plan prepare up down status logs smoke cluster-up cluster-down cluster-status ci-plan ci-cfn ci-cutover ci-fleet ci-smoke kani fc-logs-tail fc-all-tail architecture-pictures $(FC_TAIL_TARGETS)

build: ## Build fc-compose binary
	@go build -o fc-compose ./cmd/fc-compose

architecture-pictures: ## Put the typed labels (<name>.typ) on the drawings (<name>-base.jpg) of docs/architecture/diagrams (needs typst, and sips of macOS)
	@command -v typst >/dev/null 2>&1 || { echo >&2 "typst is not installed: brew install typst"; exit 1; }
	@set -e; for b in docs/architecture/diagrams/*-base.jpg; do n="$${b%-base.jpg}"; \
		typst compile --ppi 72 "$$n.typ" "$$n.tmp.png"; \
		sips -s format jpeg -s formatOptions 85 "$$n.tmp.png" --out "$$n.jpg" >/dev/null; rm "$$n.tmp.png"; \
		echo "--> $$n.jpg"; done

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

fc-logs-tail: ## Tail primary Firecracker microVM serial console log
	@mkdir -p "$(BUILD_DIR)"
	@touch "$(BUILD_DIR)/microvm-$(ARCH).log"
	tail -n 100 $(TAIL_FOLLOW) "$(BUILD_DIR)/microvm-$(ARCH).log"

fc-all-tail: ## Tail all active Firecracker microVM cluster & CI slot console logs
	@mkdir -p "$(BUILD_DIR)"
	@ls "$(BUILD_DIR)"/microvm-*.log 2>/dev/null | head -n 1 >/dev/null || touch "$(BUILD_DIR)/microvm-$(ARCH).log"
	tail -n 100 $(TAIL_FOLLOW) "$(BUILD_DIR)"/microvm-*.log

$(FC_TAIL_TARGETS): fc-%-tail: ## Tail console log for a specific microVM service (e.g. make fc-api-tail, make fc-postgres-tail)
	@svc="$*"; \
	case "$$svc" in \
		kernel) svc="microvm-kernel" ;; \
		runner) svc="gh-runner" ;; \
	esac; \
	slot_log=$$(ls -t "$(BUILD_DIR)"/ci-work/slot-*/"$$svc.log" "$(BUILD_DIR)"/slot-*/"$$svc.log" 2>/dev/null | head -n 1 || true); \
	if [ -n "$$slot_log" ]; then \
		tail -n 100 $(TAIL_FOLLOW) "$$slot_log"; \
	elif [ -f "$(BUILD_DIR)/microvm-$$svc.log" ]; then \
		tail -n 100 $(TAIL_FOLLOW) "$(BUILD_DIR)/microvm-$$svc.log"; \
	else \
		mkdir -p "$(BUILD_DIR)"; \
		touch "$(BUILD_DIR)/microvm-$$svc.log"; \
		tail -n 100 $(TAIL_FOLLOW) "$(BUILD_DIR)/microvm-$$svc.log"; \
	fi
