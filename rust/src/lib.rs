#![forbid(unsafe_code)]

use std::collections::HashMap;
use std::fs;
use std::path::{Path, PathBuf};

pub use fc_lifecycle::{
    can_start_services, graviton_metal_valid, idle_drain_safe, jit_delivery_safe,
    kernel_header_valid, spend_within_cap, transition_allowed, vm_config_valid, zero_cloud_safe,
};
pub use fc_topology::{
    can_boot_in_layer, dep_required, edge_strictly_acyclic, port_valid, service_layer,
    slot_guest_cid, slot_subnet_disjoint, slot_subnet_octet, slot_valid, teardown_precedes,
};

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Arch {
    Arm64,
    Amd64,
}

impl Arch {
    pub fn parse(s: &str) -> Result<Self, String> {
        match s {
            "arm64" | "aarch64" => Ok(Arch::Arm64),
            "amd64" | "x86_64" => Ok(Arch::Amd64),
            other => Err(format!("unsupported arch '{other}' (expected arm64 or amd64)")),
        }
    }

    pub fn code(self) -> i64 {
        match self {
            Arch::Arm64 => 0,
            Arch::Amd64 => 1,
        }
    }

    pub fn as_str(self) -> &'static str {
        match self {
            Arch::Arm64 => "arm64",
            Arch::Amd64 => "amd64",
        }
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ServiceSpec {
    pub id: i64,
    pub name: &'static str,
    pub layer: i64,
    pub port: i64,
    pub url: String,
    pub depends_on: Vec<&'static str>,
}

pub fn default_topology() -> Vec<ServiceSpec> {
    let api_port = std::env::var("FC_API_PORT")
        .ok()
        .and_then(|s| s.parse::<i64>().ok())
        .filter(|&p| port_valid(p))
        .unwrap_or(3937);

    let raw: [(i64, &str, i64, String); 11] = [
        (0, "microvm-kernel", 8443, "http://127.0.0.1:8443/".into()),
        (1, "postgres", 55432, "postgres://postgres@127.0.0.1:55432/app?sslmode=disable".into()),
        (2, "chain-node", 8545, "http://127.0.0.1:8545/".into()),
        (3, "migrate", 0, "(one-shot SQL migrations)".into()),
        (4, "api", api_port, format!("http://127.0.0.1:{api_port}/")),
        (5, "worker", 0, "(background job worker)".into()),
        (6, "notary", 8090, "http://127.0.0.1:8090/".into()),
        (7, "explorer", 5100, "http://127.0.0.1:5100/".into()),
        (8, "web-app", 8080, "http://127.0.0.1:8080/".into()),
        (9, "admin-console", 8081, "http://127.0.0.1:8081/".into()),
        (10, "edge-gateway", 8085, "http://127.0.0.1:8085/".into()),
    ];

    raw.iter()
        .map(|(id, name, port, url)| {
            let deps = raw
                .iter()
                .filter(|(dep_id, _, _, _)| dep_required(*id, *dep_id))
                .map(|(_, dep_name, _, _)| *dep_name)
                .collect();
            ServiceSpec {
                id: *id,
                name,
                layer: service_layer(*id),
                port: *port,
                url: url.clone(),
                depends_on: deps,
            }
        })
        .collect()
}

pub fn validate_topology(specs: &[ServiceSpec]) -> Result<(), String> {
    let mut ports: HashMap<i64, &str> = HashMap::new();
    for s in specs {
        if service_layer(s.id) < 0 {
            return Err(format!("unknown service id {} ({})", s.id, s.name));
        }
        if s.port != 0 {
            if !port_valid(s.port) {
                return Err(format!("invalid port {} for service {}", s.port, s.name));
            }
            if let Some(prev) = ports.insert(s.port, s.name) {
                return Err(format!("port collision on :{} between {} and {}", s.port, prev, s.name));
            }
        }
        for dep in specs {
            if !edge_strictly_acyclic(s.id, dep.id) {
                return Err(format!("cyclic edge detected {} -> {}", s.name, dep.name));
            }
        }
    }
    Ok(())
}

pub fn boot_order(specs: &[ServiceSpec]) -> Vec<ServiceSpec> {
    let mut out = specs.to_vec();
    out.sort_by_key(|s| (s.layer, s.id));
    out
}

pub fn teardown_order(specs: &[ServiceSpec]) -> Vec<ServiceSpec> {
    let mut out = specs.to_vec();
    out.sort_by(|a, b| {
        if teardown_precedes(a.id, b.id) {
            std::cmp::Ordering::Less
        } else if teardown_precedes(b.id, a.id) {
            std::cmp::Ordering::Greater
        } else {
            b.id.cmp(&a.id)
        }
    });
    out
}

pub fn format_boot_plan(specs: &[ServiceSpec]) -> String {
    let mut out = String::from("\n=== fc-compose (Rust · Zero-YAML Verified Acyclic DAG) ===\n");
    let mut cur_layer = -1_i64;
    for s in boot_order(specs) {
        if s.layer != cur_layer {
            cur_layer = s.layer;
            out.push_str(&format!("\n[Layer {cur_layer}]\n"));
        }
        let deps = if s.depends_on.is_empty() {
            "none (root)".to_string()
        } else {
            s.depends_on.join(", ")
        };
        out.push_str(&format!("  • {:<16}  {:<56}  depends_on=[{}]\n", s.name, s.url, deps));
    }
    let td: Vec<&str> = teardown_order(specs).iter().map(|s| s.name).collect();
    out.push_str(&format!("\nTeardown Order (reverse DAG): {}\n\n", td.join(" -> ")));
    out
}

pub fn verify_kernel_header(arch: Arch, path: &Path) -> Result<usize, String> {
    let raw = fs::read(path).map_err(|e| format!("read kernel {}: {e}", path.display()))?;
    let has_arm64_magic = raw.len() >= 60 && &raw[56..60] == b"ARM\x64";
    let has_xen_pvh = raw.len() >= 4
        && &raw[0..4] == b"\x7fELF"
        && raw.windows(3).any(|w| w == b"Xen");
    if !kernel_header_valid(arch.code(), has_arm64_magic, has_xen_pvh) {
        return Err(format!("kernel {} failed {} header check", path.display(), arch.as_str()));
    }
    Ok(raw.len())
}

pub fn emit_firecracker_vm_json(
    arch: Arch,
    kernel_path: &Path,
    vcpu: i64,
    mem_mib: i64,
    guest_cid: i64,
    vsock_path: &Path,
) -> Result<String, String> {
    if !vm_config_valid(vcpu, mem_mib, guest_cid) {
        return Err(format!("invalid VM bounds (vcpu={vcpu} mem_mib={mem_mib} cid={guest_cid})"));
    }
    if !zero_cloud_safe(false, false, true) {
        return Err("zero-cloud invariant failed".into());
    }
    let boot_args = match arch {
        Arch::Arm64 => "console=ttyAMA0 reboot=k panic=1",
        Arch::Amd64 => "console=ttyS0 reboot=k panic=1 pci=off",
    };
    Ok(format!(
        "{{\n  \"boot-source\": {{\n    \"kernel_image_path\": \"{}\",\n    \"boot_args\": \"{}\"\n  }},\n  \"machine-config\": {{\n    \"vcpu_count\": {},\n    \"mem_size_mib\": {}\n  }},\n  \"vsock\": {{\n    \"guest_cid\": {},\n    \"uds_path\": \"{}\"\n  }}\n}}\n",
        kernel_path.display(),
        boot_args,
        vcpu,
        mem_mib,
        guest_cid,
        vsock_path.display()
    ))
}

pub fn prepare_workspace(kernel_dir: &Path, build_dir: &Path, arch: Arch, vcpu: i64, mem_mib: i64) -> Result<PathBuf, String> {
    let candidates: &[&str] = match arch {
        Arch::Arm64 => &["sgyal-os-arm64.Image", "vmlinux-arm64.Image", "Image"],
        Arch::Amd64 => &["sgyal-os-amd64.elf", "vmlinux.bin", "vmlinux"],
    };
    let kernel_path = candidates
        .iter()
        .map(|name| kernel_dir.join(name))
        .find(|p| p.exists())
        .unwrap_or_else(|| kernel_dir.join(candidates[0]));

    let _bytes = verify_kernel_header(arch, &kernel_path)?;
    fs::create_dir_all(build_dir).map_err(|e| format!("mkdir {}: {e}", build_dir.display()))?;
    let _ = fs::write(build_dir.join(".metadata_never_index"), b"");
    let vsock_path = std::env::temp_dir().join(format!("fc-compose-rs-{}.vsock", arch.as_str()));
    let json = emit_firecracker_vm_json(arch, &kernel_path, vcpu, mem_mib, 3, &vsock_path)?;
    let out_path = build_dir.join(format!("vm-{}.json", arch.as_str()));
    fs::write(&out_path, json).map_err(|e| format!("write {}: {e}", out_path.display()))?;
    Ok(out_path)
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct CiSlotNode {
    pub service_id: i64,
    pub name: &'static str,
    pub layer: i64,
    pub is_runner: bool,
    pub guest_ip: String,
    pub tap_device: String,
    pub guest_cid: i64,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct CiSlotPlan {
    pub slot: i64,
    pub job_id: i64,
    pub repo: String,
    pub bridge_name: String,
    pub subnet_cidr: String,
    pub nodes: Vec<CiSlotNode>,
}

pub fn ci_topology() -> Vec<ServiceSpec> {
    let raw: [(i64, &'static str, i64, &'static str); 6] = [
        (0, "microvm-kernel", 8443, "http://127.0.0.1:8443/"),
        (1, "postgres", 55432, "postgres://postgres@127.0.0.1:55432/app?sslmode=disable"),
        (2, "chain-node", 8545, "http://127.0.0.1:8545/"),
        (3, "migrate", 0, "(one-shot SQL migrations)"),
        (4, "api", 3937, "http://127.0.0.1:3937/"),
        (11, "gh-runner", 0, "(ephemeral --jitconfig GitHub Actions runner)"),
    ];
    raw.iter()
        .map(|(id, name, port, url)| {
            let deps = raw
                .iter()
                .filter(|(dep_id, _, _, _)| dep_required(*id, *dep_id))
                .map(|(_, dep_name, _, _)| *dep_name)
                .collect();
            ServiceSpec {
                id: *id,
                name,
                layer: service_layer(*id),
                port: *port,
                url: (*url).into(),
                depends_on: deps,
            }
        })
        .collect()
}

pub fn build_ci_slot_plan(slot: i64, job_id: i64, repo: &str) -> Result<CiSlotPlan, String> {
    if !slot_valid(slot) {
        return Err(format!("invalid CI slot {slot} (expected 1..64)"));
    }
    let specs = ci_topology();
    validate_topology(&specs)?;
    let oct = slot_subnet_octet(slot);
    let nodes = boot_order(&specs)
        .into_iter()
        .map(|s| CiSlotNode {
            service_id: s.id,
            name: s.name,
            layer: s.layer,
            is_runner: s.id == 11,
            guest_ip: format!("172.16.{oct}.{}", 10 + s.id),
            tap_device: format!("tap-s{slot}v{}", s.id),
            guest_cid: slot_guest_cid(slot, s.id),
        })
        .collect();
    Ok(CiSlotPlan {
        slot,
        job_id,
        repo: repo.into(),
        bridge_name: format!("fcbr{slot}"),
        subnet_cidr: format!("172.16.{oct}.0/24"),
        nodes,
    })
}

pub fn format_ci_slot_plan(plan: &CiSlotPlan) -> String {
    let mut out = format!(
        "\n=== fc-compose v0.4 (Rust) Ephemeral CI Job Slot #{} ({} · job={}) ===\nBridge & Subnet : {} ({})\n",
        plan.slot, plan.repo, plan.job_id, plan.bridge_name, plan.subnet_cidr
    );
    for n in &plan.nodes {
        let role = if n.is_runner { "jit-runner" } else { "service" };
        out.push_str(&format!(
            "  [L{}] {:<15} {:<10} ip={:<14} tap={:<10} cid={}\n",
            n.layer, n.name, role, n.guest_ip, n.tap_device, n.guest_cid
        ));
    }
    out.push('\n');
    out
}

#[cfg(kani)]
mod kani_proofs {
    use super::*;

    #[kani::proof]
    fn prove_all_dag_edges_strictly_acyclic() {
        let a: i64 = kani::any();
        let b: i64 = kani::any();
        kani::assume((0..=11).contains(&a) && (0..=11).contains(&b));
        assert!(edge_strictly_acyclic(a, b));
    }

    #[kani::proof]
    fn prove_teardown_irreflexive_and_asymmetric() {
        let a: i64 = kani::any();
        let b: i64 = kani::any();
        kani::assume((0..=11).contains(&a) && (0..=11).contains(&b));
        assert!(!teardown_precedes(a, a));
        if teardown_precedes(a, b) {
            assert!(!teardown_precedes(b, a));
        }
    }

    #[kani::proof]
    fn prove_distinct_slots_always_disjoint() {
        let sa: i64 = kani::any();
        let sb: i64 = kani::any();
        kani::assume(slot_valid(sa) && slot_valid(sb) && sa != sb);
        assert!(slot_subnet_disjoint(sa, sb));
    }

    #[kani::proof]
    fn prove_slot_cids_globally_injective() {
        let sa: i64 = kani::any();
        let svca: i64 = kani::any();
        let sb: i64 = kani::any();
        let svcb: i64 = kani::any();
        kani::assume(slot_valid(sa) && (0..=15).contains(&svca));
        kani::assume(slot_valid(sb) && (0..=15).contains(&svcb));
        kani::assume(sa != sb || svca != svcb);
        let cida = slot_guest_cid(sa, svca);
        let cidb = slot_guest_cid(sb, svcb);
        assert!(cida >= 116 && cidb >= 116);
        assert!(cida != cidb);
    }

    #[kani::proof]
    fn prove_idle_drain_never_kills_running_or_starting_slot() {
        let active: i64 = kani::any();
        let starting: i64 = kani::any();
        let idle_secs: i64 = kani::any();
        let min_idle: i64 = kani::any();
        kani::assume(active > 0 || starting > 0);
        assert!(!idle_drain_safe(active, starting, idle_secs, min_idle));
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn exhaustive_dag_acyclicity_and_teardown() {
        let specs = default_topology();
        assert_eq!(specs.len(), 11);
        validate_topology(&specs).expect("default topology valid");

        for a in 0..=10 {
            assert!(service_layer(a) >= 0);
            for b in 0..=10 {
                assert!(edge_strictly_acyclic(a, b), "cycle at {a}->{b}");
            }
        }
        assert_eq!(service_layer(-1), -1);
        assert!(can_boot_in_layer(0, -1));
        assert!(!can_boot_in_layer(4, 1));
        assert!(can_boot_in_layer(8, 3));

        let td = teardown_order(&specs);
        assert_eq!(td.last().unwrap().name, "microvm-kernel");

        let plan = format_boot_plan(&specs);
        assert!(plan.contains("[Layer 0]"));
        assert!(plan.contains("[Layer 4]"));
        assert!(plan.contains("Teardown Order"));
    }

    #[test]
    fn lifecycle_and_header_guards() {
        assert!(vm_config_valid(2, 512, 3));
        assert!(!vm_config_valid(0, 512, 3));
        assert!(transition_allowed(0, 1));
        assert!(!transition_allowed(0, 2));
        assert!(zero_cloud_safe(false, false, true));
        assert!(!zero_cloud_safe(true, false, true));
        assert!(can_start_services(true, true, true));
        assert!(!can_start_services(true, false, true));

        assert_eq!(Arch::parse("arm64").unwrap(), Arch::Arm64);
        assert_eq!(Arch::parse("x86_64").unwrap(), Arch::Amd64);
        assert!(Arch::parse("sparc").is_err());

        let tmp = std::env::temp_dir().join("fc-compose-rust-test");
        let _ = fs::remove_dir_all(&tmp);
        fs::create_dir_all(&tmp).unwrap();
        let mut arm = vec![0u8; 128];
        arm[56..60].copy_from_slice(b"ARM\x64");
        fs::write(tmp.join("sgyal-os-arm64.Image"), &arm).unwrap();

        let out = prepare_workspace(&tmp, &tmp.join("out"), Arch::Arm64, 2, 512).unwrap();
        let content = fs::read_to_string(&out).unwrap();
        assert!(content.contains("sgyal-os-arm64.Image"));
        assert!(content.contains("\"vcpu_count\": 2"));
        let _ = fs::remove_dir_all(&tmp);
    }

    #[test]
    fn rejects_port_collisions_and_bad_ports() {
        let dup = vec![
            ServiceSpec { id: 8, name: "a", layer: 4, port: 8080, url: String::new(), depends_on: vec![] },
            ServiceSpec { id: 9, name: "b", layer: 4, port: 8080, url: String::new(), depends_on: vec![] },
        ];
        assert!(validate_topology(&dup).is_err());

        let priv_port = vec![
            ServiceSpec { id: 0, name: "k", layer: 0, port: 80, url: String::new(), depends_on: vec![] },
        ];
        assert!(validate_topology(&priv_port).is_err());
    }

    #[test]
    fn ci_slot_plan_spend_and_drain_guards() {
        assert!(spend_within_cap(300, 60, 300));
        assert!(!spend_within_cap(301, 60, 300));
        assert!(idle_drain_safe(0, 0, 300, 300));
        assert!(!idle_drain_safe(1, 0, 999, 300));
        assert!(jit_delivery_safe(true, true, true, false));
        assert!(graviton_metal_valid(0, true, true, 0));

        let p1 = build_ci_slot_plan(1, 501, "Imagine-27/compiler").unwrap();
        let p2 = build_ci_slot_plan(2, 502, "Imagine-27/fc-cloud").unwrap();
        assert!(slot_subnet_disjoint(p1.slot, p2.slot));
        assert_ne!(p1.subnet_cidr, p2.subnet_cidr);
        assert!(format_ci_slot_plan(&p1).contains("gh-runner"));
        assert!(build_ci_slot_plan(0, 1, "a/b").is_err());
    }
}
