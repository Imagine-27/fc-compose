(** Pure Tier-1 Zero-YAML MicroVM Compose DAG invariants.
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
     10 = edge-gateway   (Layer 4) *)

(** Strict topological rank (0..4) for each service ID; returns -1 for unknown IDs. *)
val service_layer : int -> int
(*@ r = service_layer svc_id
    ensures (svc_id = 0 -> r = 0) &&
            ((svc_id = 1 || svc_id = 2) -> r = 1) &&
            (svc_id = 3 -> r = 2) &&
            ((svc_id >= 4 && svc_id <= 7) -> r = 3) &&
            ((svc_id >= 8 && svc_id <= 10) -> r = 4) &&
            ((svc_id < 0 || svc_id > 10) -> r = -1) *)

(** Returns true iff service svc_id directly depends on dep_id. *)
val dep_required : int -> int -> bool
(*@ req = dep_required svc_id dep_id
    ensures req <-> (
      ((svc_id = 1 || svc_id = 2) && dep_id = 0) ||
      (svc_id = 3 && dep_id = 1) ||
      ((svc_id = 4 || svc_id = 5 || svc_id = 6) && dep_id = 3) ||
      (svc_id = 7 && dep_id = 2) ||
      ((svc_id = 8 || svc_id = 9 || svc_id = 10) && dep_id = 4)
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
