#![forbid(unsafe_code)]

use std::env;
use std::path::PathBuf;
use std::process::ExitCode;

use fc_compose::{
    build_ci_slot_plan, default_topology, format_boot_plan, format_ci_slot_plan, prepare_workspace,
    validate_topology, Arch,
};

fn main() -> ExitCode {
    let args: Vec<String> = env::args().skip(1).collect();
    if args.is_empty() {
        eprintln!("usage: fc-compose <plan|ci-plan|prepare> [--slot 1..64] [--kernel-dir DIR] [--build-dir DIR] [--arch arm64|amd64]");
        return ExitCode::from(2);
    }
    match args[0].as_str() {
        "plan" => {
            let specs = default_topology();
            if let Err(e) = validate_topology(&specs) {
                eprintln!("fc-compose plan: {e}");
                return ExitCode::FAILURE;
            }
            print!("{}", format_boot_plan(&specs));
            ExitCode::SUCCESS
        }
        "ci-plan" => {
            let mut slot = 1_i64;
            let mut i = 1;
            while i < args.len() {
                if args[i] == "--slot" && i + 1 < args.len() {
                    slot = args[i + 1].parse::<i64>().unwrap_or(0);
                    i += 2;
                } else {
                    eprintln!("fc-compose ci-plan: unknown flag {}", args[i]);
                    return ExitCode::from(2);
                }
            }
            match build_ci_slot_plan(slot, 1001, "jgrant27/fc-compose") {
                Ok(plan) => {
                    print!("{}", format_ci_slot_plan(&plan));
                    ExitCode::SUCCESS
                }
                Err(e) => {
                    eprintln!("fc-compose ci-plan: {e}");
                    ExitCode::FAILURE
                }
            }
        }
        "prepare" => {
            let mut kernel_dir = PathBuf::from("./build/firecracker");
            let mut build_dir = PathBuf::from("./build/firecracker");
            let mut arch = Arch::Arm64;
            let mut i = 1;
            while i < args.len() {
                match args[i].as_str() {
                    "--kernel-dir" if i + 1 < args.len() => {
                        kernel_dir = PathBuf::from(&args[i + 1]);
                        i += 2;
                    }
                    "--build-dir" if i + 1 < args.len() => {
                        build_dir = PathBuf::from(&args[i + 1]);
                        i += 2;
                    }
                    "--arch" if i + 1 < args.len() => match Arch::parse(&args[i + 1]) {
                        Ok(a) => {
                            arch = a;
                            i += 2;
                        }
                        Err(e) => {
                            eprintln!("fc-compose prepare: {e}");
                            return ExitCode::from(2);
                        }
                    },
                    other => {
                        eprintln!("fc-compose prepare: unknown flag {other}");
                        return ExitCode::from(2);
                    }
                }
            }
            match prepare_workspace(&kernel_dir, &build_dir, arch, 2, 512) {
                Ok(path) => {
                    println!("verified kernel & wrote {}", path.display());
                    ExitCode::SUCCESS
                }
                Err(e) => {
                    eprintln!("fc-compose prepare: {e}");
                    ExitCode::FAILURE
                }
            }
        }
        other => {
            eprintln!("fc-compose: unknown subcommand '{other}' (expected plan|prepare)");
            ExitCode::from(2)
        }
    }
}
