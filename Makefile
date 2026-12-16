ARCH ?= arm64
KERNEL_DIR ?= $(HOME)/sgyal-os/build/firecracker

.PHONY: build test plan prepare up down status logs smoke

build: ## Build fc-compose binary
	@go build -o fc-compose ./cmd/fc-compose

test: ## Run unit & race tests with coverage report (>= 90%)
	@go vet ./...
	@go test -count=1 -race -cover ./...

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
