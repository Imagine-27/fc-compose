// Pure Tier-1 Zero-YAML MicroVM Compose DAG & CI Job Slot Isolation invariants.
package fccompose

// Strict topological rank (0..4) for each service ID; returns -1 for unknown IDs.
func ServiceLayer(svcId int64) int64 {
	if svcId == 0 {
		return 0
	}
	if svcId == 1 || svcId == 2 {
		return 1
	}
	if svcId == 3 {
		return 2
	}
	if svcId >= 4 && svcId <= 7 {
		return 3
	}
	if svcId >= 8 && svcId <= 11 {
		return 4
	}
	return -1
}

// Returns true iff service svc_id directly depends on dep_id.
func DepRequired(svcId int64, depId int64) bool {
	return (svcId == 1 || svcId == 2) && depId == 0 || svcId == 3 && depId == 1 || (svcId == 4 || svcId == 5 || svcId == 6) && depId == 3 || svcId == 7 && depId == 2 || (svcId == 8 || svcId == 9 || svcId == 10 || svcId == 11) && depId == 4
}

// Mathematical acyclicity proof: every required edge strictly increases topological rank.
func EdgeStrictlyAcyclic(svcId int64, depId int64) bool {
	return !DepRequired(svcId, depId) || ServiceLayer(depId) >= 0 && ServiceLayer(depId) < ServiceLayer(svcId)
}

// Reverse topological teardown ordering: higher layers stop strictly before lower layers.
func TeardownPrecedes(svcA int64, svcB int64) bool {
	return ServiceLayer(svcA) > ServiceLayer(svcB) && ServiceLayer(svcB) >= 0
}

// Unprivileged local TCP port guard (1024..65535).
func PortValid(port int64) bool {
	return port >= 1024 && port <= 65535
}

// Layer-gate boot guard: a service may start once all lower layers are healthy.
func CanBootInLayer(svcId int64, healthyLayer int64) bool {
	return ServiceLayer(svcId) >= 0 && (ServiceLayer(svcId) == 0 || healthyLayer >= ServiceLayer(svcId)-1)
}

// Concurrent CI job slot bounds on one Graviton bare-metal host (slots 1..64; slot 0 is local dev).
func SlotValid(slot int64) bool {
	return slot >= 1 && slot <= 64
}

// Third IPv4 octet for per-job bridge fcbr<slot> (172.16.<slot>.0/24); returns -1 if out of bounds.
func SlotSubnetOctet(slot int64) int64 {
	if slot >= 1 && slot <= 64 {
		return slot
	}
	return -1
}

// Prove two distinct valid CI slots occupy disjoint 172.16.<slot>.0/24 subnets (#1, #5).
func SlotSubnetDisjoint(slotA int64, slotB int64) bool {
	return SlotValid(slotA) && SlotValid(slotB) && slotA != slotB && SlotSubnetOctet(slotA) != SlotSubnetOctet(slotB)
}

// Globally unique virtio-vsock Guest CID per (slot 1..64, service 0..15): 100 + slot * 16 + svc_id (#1, #5).
func SlotGuestCid(slot int64, svcId int64) int64 {
	if slot >= 1 && slot <= 64 && svcId >= 0 && svcId <= 15 {
		return 100 + slot*16 + svcId
	}
	return -1
}
