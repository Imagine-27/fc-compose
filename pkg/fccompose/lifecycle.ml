(** Pure Tier-1 Firecracker microVM lifecycle, kernel header, zero-cloud, and
    scale-to-zero AWS Graviton Spot CI runner safety invariants. *)

let vm_config_valid (vcpu : int) (mem_mib : int) (guest_cid : int) : bool =
  vcpu >= 1 && vcpu <= 16 && mem_mib >= 128 && mem_mib <= 16384 && guest_cid >= 3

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

let spend_within_cap (max_price_cents_per_hr : int) (max_uptime_mins : int) (cap_cents : int) : bool =
  max_price_cents_per_hr > 0 && max_price_cents_per_hr <= 100000 &&
  max_uptime_mins > 0 && max_uptime_mins <= 1440 &&
  cap_cents > 0 && cap_cents <= 1000000 &&
  max_price_cents_per_hr * max_uptime_mins <= cap_cents * 60

let idle_drain_safe (active_slots : int) (starting_slots : int) (idle_secs : int) (min_idle_secs : int) : bool =
  active_slots = 0 && starting_slots = 0 && min_idle_secs >= 30 && idle_secs >= min_idle_secs

let jit_delivery_safe (sig_verified : bool) (ephemeral_flag : bool) (vsock_only : bool) (token_on_disk : bool) : bool =
  sig_verified && ephemeral_flag && vsock_only && not token_on_disk

let graviton_metal_valid (arch_code : int) (is_metal : bool) (spot_terminate_on_shutdown : bool) (inbound_ports : int) : bool =
  arch_code = 0 && is_metal && spot_terminate_on_shutdown && inbound_ports = 0
