(** Pure Tier-1 Firecracker microVM lifecycle, kernel header, zero-cloud, and
    scale-to-zero AWS Graviton Spot CI runner safety invariants. *)

(** Validate microVM resource bounds (vCPU 1..16, RAM 128..16384 MiB, vsock guest CID >= 3). *)
val vm_config_valid : int -> int -> int -> bool
(*@ ok = vm_config_valid vcpu mem_mib guest_cid
    ensures ok <-> (vcpu >= 1 && vcpu <= 16 && mem_mib >= 128 && mem_mib <= 16384 && guest_cid >= 3) *)

(** Validate Firecracker kernel image header:
    arch_code 0 = arm64 requires ARM\x64 magic; arch_code 1 = amd64 requires Xen PVH note. *)
val kernel_header_valid : int -> bool -> bool -> bool
(*@ ok = kernel_header_valid arch_code has_arm64_magic has_xen_pvh
    ensures ok <-> ((arch_code = 0 && has_arm64_magic) || (arch_code = 1 && has_xen_pvh)) *)

(** MicroVM lifecycle state machine transition guard.
    States: 0=Stopped, 1=Starting, 2=Running, 3=Stopping, 4=Failed. *)
val transition_allowed : int -> int -> bool
(*@ ok = transition_allowed from_state to_state
    ensures ok <-> (
      (from_state = 0 && to_state = 1) ||
      (from_state = 1 && (to_state = 2 || to_state = 4)) ||
      (from_state = 2 && (to_state = 3 || to_state = 4)) ||
      (from_state = 3 && (to_state = 0 || to_state = 4)) ||
      (from_state = 4 && to_state = 0)
    ) *)

(** Enforce strict zero-cloud isolation for local dev stacks. *)
val zero_cloud_safe : bool -> bool -> bool -> bool
(*@ ok = zero_cloud_safe is_prod cloud_live_calls local_only
    ensures ok <-> (not is_prod && not cloud_live_calls && local_only) *)

(** Enforce boot ordering: kernel, database, and migrations must succeed before services start. *)
val can_start_services : bool -> bool -> bool -> bool
(*@ ok = can_start_services kernel_verified db_ready migrations_done
    ensures ok <-> (kernel_verified && db_ready && migrations_done) *)

(** Enforce bounded AWS Spot host spend (#4, #5):
    max_price_cents_per_hr (1..100000) * max_uptime_mins (1..1440) <= cap_cents (1..1000000) * 60. *)
val spend_within_cap : int -> int -> int -> bool
(*@ ok = spend_within_cap max_price_cents_per_hr max_uptime_mins cap_cents
    ensures ok <-> (
      max_price_cents_per_hr > 0 && max_price_cents_per_hr <= 100000 &&
      max_uptime_mins > 0 && max_uptime_mins <= 1440 &&
      cap_cents > 0 && cap_cents <= 1000000 &&
      max_price_cents_per_hr * max_uptime_mins <= cap_cents * 60
    ) *)

(** Scale-to-zero idle drain safety (#4, #5):
    the host may terminate only when zero slots are active or starting and idle_secs >= min_idle_secs (>= 30s). *)
val idle_drain_safe : int -> int -> int -> int -> bool
(*@ ok = idle_drain_safe active_slots starting_slots idle_secs min_idle_secs
    ensures ok <-> (active_slots = 0 && starting_slots = 0 && min_idle_secs >= 30 && idle_secs >= min_idle_secs) *)

(** Ephemeral GitHub JIT runner secret-hygiene guard (#2, #5):
    requires verified HMAC webhook signature, --ephemeral flag, virtio-vsock delivery, and zero token on disk. *)
val jit_delivery_safe : bool -> bool -> bool -> bool -> bool
(*@ ok = jit_delivery_safe sig_verified ephemeral_flag vsock_only token_on_disk
    ensures ok <-> (sig_verified && ephemeral_flag && vsock_only && not token_on_disk) *)

(** Option 2 AWS Graviton bare-metal Spot host posture guard (#4, #5):
    requires arm64 (arch_code = 0), .metal KVM capability, terminate-on-shutdown, and zero inbound ports. *)
val graviton_metal_valid : int -> bool -> bool -> int -> bool
(*@ ok = graviton_metal_valid arch_code is_metal spot_terminate_on_shutdown inbound_ports
    ensures ok <-> (arch_code = 0 && is_metal && spot_terminate_on_shutdown && inbound_ports = 0) *)
