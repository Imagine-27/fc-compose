(** Pure Tier-1 Zero-YAML MicroVM Compose DAG & CI Job Slot Isolation invariants. *)

let service_layer (svc_id : int) : int =
  if svc_id = 0 then 0
  else if svc_id = 1 || svc_id = 2 then 1
  else if svc_id = 3 then 2
  else if svc_id >= 4 && svc_id <= 7 then 3
  else if svc_id >= 8 && svc_id <= 11 then 4
  else -1

let dep_required (svc_id : int) (dep_id : int) : bool =
  ((svc_id = 1 || svc_id = 2) && dep_id = 0) ||
  (svc_id = 3 && dep_id = 1) ||
  ((svc_id = 4 || svc_id = 5 || svc_id = 6) && dep_id = 3) ||
  (svc_id = 7 && dep_id = 2) ||
  ((svc_id = 8 || svc_id = 9 || svc_id = 10 || svc_id = 11) && dep_id = 4)

let edge_strictly_acyclic (svc_id : int) (dep_id : int) : bool =
  not (dep_required svc_id dep_id) ||
  (service_layer dep_id >= 0 && service_layer dep_id < service_layer svc_id)

let teardown_precedes (svc_a : int) (svc_b : int) : bool =
  service_layer svc_a > service_layer svc_b && service_layer svc_b >= 0

let port_valid (port : int) : bool =
  port >= 1024 && port <= 65535

let can_boot_in_layer (svc_id : int) (healthy_layer : int) : bool =
  service_layer svc_id >= 0 &&
  (service_layer svc_id = 0 || healthy_layer >= service_layer svc_id - 1)

let slot_valid (slot : int) : bool =
  slot >= 1 && slot <= 64

let slot_subnet_octet (slot : int) : int =
  if slot >= 1 && slot <= 64 then slot else -1

let slot_subnet_disjoint (slot_a : int) (slot_b : int) : bool =
  slot_valid slot_a && slot_valid slot_b && slot_a <> slot_b &&
  slot_subnet_octet slot_a <> slot_subnet_octet slot_b

let slot_guest_cid (slot : int) (svc_id : int) : int =
  if slot >= 1 && slot <= 64 && svc_id >= 0 && svc_id <= 15 then
    100 + slot * 16 + svc_id
  else
    -1
