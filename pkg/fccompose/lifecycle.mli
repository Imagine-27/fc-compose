(** Pure Tier-1 Firecracker microVM lifecycle, kernel header, and zero-cloud invariants. *)

(** Validate microVM resource bounds (vCPU 1..8, RAM 128..4096 MiB, vsock guest CID >= 3). *)
val vm_config_valid : int -> int -> int -> bool
(*@ ok = vm_config_valid vcpu mem_mib guest_cid
    ensures ok <-> (vcpu >= 1 && vcpu <= 8 && mem_mib >= 128 && mem_mib <= 4096 && guest_cid >= 3) *)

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
