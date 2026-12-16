(** Pure Tier-1 Firecracker microVM lifecycle, kernel header, and zero-cloud invariants. *)

let vm_config_valid (vcpu : int) (mem_mib : int) (guest_cid : int) : bool =
  vcpu >= 1 && vcpu <= 8 && mem_mib >= 128 && mem_mib <= 4096 && guest_cid >= 3

let kernel_header_valid (arch_code : int) (has_arm64_magic : bool) (has_xen_pvh : bool) : bool =
  (arch_code = 0 && has_arm64_magic) || (arch_code = 1 && has_xen_pvh)

let transition_allowed (from_state : int) (to_state : int) : bool =
  (from_state = 0 && to_state = 1) ||
  (from_state = 1 && (to_state = 2 || to_state = 4)) ||
  (from_state = 2 && (to_state = 3 || to_state = 4)) ||
  (from_state = 3 && (to_state = 0 || to_state = 4)) ||
  (from_state = 4 && to_state = 0)

let zero_cloud_safe (is_prod : bool) (cloud_live_calls : bool) (local_only : bool) : bool =
  not is_prod && not cloud_live_calls && local_only

let can_start_services (kernel_verified : bool) (db_ready : bool) (migrations_done : bool) : bool =
  kernel_verified && db_ready && migrations_done
