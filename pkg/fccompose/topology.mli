(** Pure Tier-1 Zero-YAML MicroVM Compose DAG & CI Job Slot Isolation invariants.
    Service IDs:
      0 = microvm-kernel (Layer 0)
      1 = postgres       (Layer 1)
      2 = chain-node     (Layer 1)
      3 = migrate        (Layer 2)
      4 = api            (Layer 3)
      5 = worker         (Layer 3)
      6 = notary         (Layer 3)
      7 = explorer       (Layer 3)
      8 = web-app        (Layer 4)
      9 = admin-console  (Layer 4)
     10 = edge-gateway   (Layer 4)
     11 = gh-runner      (Layer 4 — ephemeral GitHub Actions JIT runner microVM) *)

(** Strict topological rank (0..4) for each service ID; returns -1 for unknown IDs. *)
val service_layer : int -> int
(*@ r = service_layer svc_id
    ensures (not (svc_id = 0) || r = 0) &&
            (not (svc_id = 1 || svc_id = 2) || r = 1) &&
            (not (svc_id = 3) || r = 2) &&
            (not (svc_id >= 4 && svc_id <= 7) || r = 3) &&
            (not (svc_id >= 8 && svc_id <= 11) || r = 4) &&
            (not (svc_id < 0 || svc_id > 11) || r = -1) *)

(** Returns true iff service svc_id directly depends on dep_id. *)
val dep_required : int -> int -> bool
(*@ req = dep_required svc_id dep_id
    ensures req <-> (
      ((svc_id = 1 || svc_id = 2) && dep_id = 0) ||
      (svc_id = 3 && dep_id = 1) ||
      ((svc_id = 4 || svc_id = 5 || svc_id = 6) && dep_id = 3) ||
      (svc_id = 7 && dep_id = 2) ||
      ((svc_id = 8 || svc_id = 9 || svc_id = 10 || svc_id = 11) && dep_id = 4)
    ) *)

(** Mathematical acyclicity proof: every required edge strictly increases topological rank. *)
val edge_strictly_acyclic : int -> int -> bool
(*@ ok = edge_strictly_acyclic svc_id dep_id
    ensures ok <-> (not (dep_required svc_id dep_id) || (service_layer dep_id >= 0 && service_layer dep_id < service_layer svc_id)) *)

(** Reverse topological teardown ordering: higher layers stop strictly before lower layers. *)
val teardown_precedes : int -> int -> bool
(*@ before = teardown_precedes svc_a svc_b
    ensures before <-> (service_layer svc_a > service_layer svc_b && service_layer svc_b >= 0) *)

(** Unprivileged local TCP port guard (1024..65535). *)
val port_valid : int -> bool
(*@ ok = port_valid port
    ensures ok <-> (port >= 1024 && port <= 65535) *)

(** Layer-gate boot guard: a service may start once all lower layers are healthy. *)
val can_boot_in_layer : int -> int -> bool
(*@ ok = can_boot_in_layer svc_id healthy_layer
    ensures ok <-> (service_layer svc_id >= 0 && (service_layer svc_id = 0 || healthy_layer >= service_layer svc_id - 1)) *)

(** Concurrent CI job slot bounds on one Graviton bare-metal host (slots 1..64; slot 0 is local dev). *)
val slot_valid : int -> bool
(*@ ok = slot_valid slot
    ensures ok <-> (slot >= 1 && slot <= 64) *)

(** Third IPv4 octet for per-job bridge fcbr<slot> (172.16.<slot>.0/24); returns -1 if out of bounds. *)
val slot_subnet_octet : int -> int
(*@ oct = slot_subnet_octet slot
    ensures (not (slot >= 1 && slot <= 64) || oct = slot) &&
            (not (slot < 1 || slot > 64) || oct = -1) *)

(** Prove two distinct valid CI slots occupy disjoint 172.16.<slot>.0/24 subnets (#1, #5). *)
val slot_subnet_disjoint : int -> int -> bool
(*@ ok = slot_subnet_disjoint slot_a slot_b
    ensures ok <-> (slot_valid slot_a && slot_valid slot_b && slot_a <> slot_b && slot_subnet_octet slot_a <> slot_subnet_octet slot_b) *)

(** Globally unique virtio-vsock Guest CID per (slot 1..64, service 0..15): 100 + slot * 16 + svc_id (#1, #5). *)
val slot_guest_cid : int -> int -> int
(*@ cid = slot_guest_cid slot svc_id
    ensures (not (slot >= 1 && slot <= 64 && svc_id >= 0 && svc_id <= 15) || cid = 100 + slot * 16 + svc_id) &&
            (not (slot < 1 || slot > 64 || svc_id < 0 || svc_id > 15) || cid = -1) *)
