// Pure Tier-1 Firecracker microVM lifecycle, kernel header, zero-cloud, and
// scale-to-zero AWS Graviton Spot CI runner safety invariants.
package fccompose

// Validate microVM resource bounds (vCPU 1..16, RAM 128..16384 MiB, vsock guest CID >= 3).
func VmConfigValid(vcpu int64, memMib int64, guestCid int64) bool {
	return vcpu >= 1 && vcpu <= 16 && memMib >= 128 && memMib <= 16384 && guestCid >= 3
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

// Enforce bounded AWS Spot host spend (#4, #5):
// max_price_cents_per_hr (1..100000) * max_uptime_mins (1..1440) <= cap_cents (1..1000000) * 60.
func SpendWithinCap(maxPriceCentsPerHr int64, maxUptimeMins int64, capCents int64) bool {
	return maxPriceCentsPerHr > 0 && maxPriceCentsPerHr <= 100000 && maxUptimeMins > 0 && maxUptimeMins <= 1440 && capCents > 0 && capCents <= 1000000 && maxPriceCentsPerHr*maxUptimeMins <= capCents*60
}

// Scale-to-zero idle drain safety (#4, #5):
// the host may terminate only when zero slots are active or starting and idle_secs >= min_idle_secs (>= 30s).
func IdleDrainSafe(activeSlots int64, startingSlots int64, idleSecs int64, minIdleSecs int64) bool {
	return activeSlots == 0 && startingSlots == 0 && minIdleSecs >= 30 && idleSecs >= minIdleSecs
}

// Ephemeral GitHub JIT runner secret-hygiene guard (#2, #5):
// requires verified HMAC webhook signature, --ephemeral flag, virtio-vsock delivery, and zero token on disk.
func JitDeliverySafe(sigVerified bool, ephemeralFlag bool, vsockOnly bool, tokenOnDisk bool) bool {
	return sigVerified && ephemeralFlag && vsockOnly && !tokenOnDisk
}

// Option 2 AWS Graviton bare-metal Spot host posture guard (#4, #5):
// requires arm64 (arch_code = 0), .metal KVM capability, terminate-on-shutdown, and zero inbound ports.
func GravitonMetalValid(archCode int64, isMetal bool, spotTerminateOnShutdown bool, inboundPorts int64) bool {
	return archCode == 0 && isMetal && spotTerminateOnShutdown && inboundPorts == 0
}
