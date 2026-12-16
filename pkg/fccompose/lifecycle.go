// Pure Tier-1 Firecracker microVM lifecycle, kernel header, and zero-cloud invariants.
package fccompose

// Validate microVM resource bounds (vCPU 1..8, RAM 128..4096 MiB, vsock guest CID >= 3).
func VmConfigValid(vcpu int64, memMib int64, guestCid int64) bool {
	return vcpu >= 1 && vcpu <= 8 && memMib >= 128 && memMib <= 4096 && guestCid >= 3
}

// Validate Firecracker kernel image header:
// arch_code 0 = arm64 requires ARM\x64 magic; arch_code 1 = amd64 requires Xen PVH note.
func KernelHeaderValid(archCode int64, hasArm64Magic bool, hasXenPvh bool) bool {
	return archCode == 0 && hasArm64Magic || archCode == 1 && hasXenPvh
}

// MicroVM lifecycle state machine transition guard.
// States: 0=Stopped, 1=Starting, 2=Running, 3=Stopping, 4=Failed.
func TransitionAllowed(fromState int64, toState int64) bool {
	return fromState == 0 && toState == 1 || fromState == 1 && (toState == 2 || toState == 4) || fromState == 2 && (toState == 3 || toState == 4) || fromState == 3 && (toState == 0 || toState == 4) || fromState == 4 && toState == 0
}

// Enforce strict zero-cloud isolation for local dev stacks.
func ZeroCloudSafe(isProd bool, cloudLiveCalls bool, localOnly bool) bool {
	return !isProd && !cloudLiveCalls && localOnly
}

// Enforce boot ordering: kernel, database, and migrations must succeed before services start.
func CanStartServices(kernelVerified bool, dbReady bool, migrationsDone bool) bool {
	return kernelVerified && dbReady && migrationsDone
}
