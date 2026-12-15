//! `cargo-gusset-build`: post-build wrapper for Gusset umbrella crates.
//!
//! Because Cargo runs `build.rs` *before* `staticlib` linking completes, LTO
//! stripping and archive hashing must happen after `cargo build` finishes.
//! This CLI wraps `cargo build --release` (or `--debug`), strips LLVM bitcode
//! sections from `libgusset.a` (GO-2026-6853), verifies every member and defined
//! global symbol, stages the archive into a clean local directory, and updates
//! `zz_gusset_archive_hash.go` so `go build` relinks automatically.

#![deny(unsafe_code)]

use std::env;
use std::path::{Path, PathBuf};
use std::process::{self, Command};

use gusset_build::{archive_hash, ltostrip, validate_umbrella_manifest, Error};

struct Cli {
    manifest_path: PathBuf,
    target_dir: Option<PathBuf>,
    target: Option<String>,
    stage_dir: Option<PathBuf>,
    hash_out: Option<PathBuf>,
    go_package: String,
    debug: bool,
    locked: bool,
    extra_cargo_args: Vec<String>,
}

fn usage() -> &'static str {
    "Usage: cargo gusset-build [OPTIONS] [-- CARGO_BUILD_ARGS...]\n\
     \n\
     Wraps `cargo build --release`, strips LLVM bitcode from libgusset.a,\n\
     stages it into a clean directory, and updates zz_gusset_archive_hash.go.\n\
     \n\
     Options:\n\
       --manifest-path <PATH>  Path to umbrella Cargo.toml (default: Cargo.toml)\n\
       --target-dir <DIR>      Cargo target directory (default: CARGO_TARGET_DIR or <manifest-dir>/target)\n\
       --target <TRIPLE>       Target triple forwarded to cargo build\n\
       --stage-dir <DIR>       Clean output directory for stripped libgusset.a (default: <target-dir>/gusset)\n\
       --hash-out <PATH>       Write zz_gusset_archive_hash.go to this path\n\
       --go-package <PKG>      Go package name for --hash-out (default: main)\n\
       --debug                 Build with the debug profile instead of --release\n\
       --locked                Forward --locked to cargo build\n\
       -h, --help              Print this help message\n"
}

fn parse_args() -> Result<Option<Cli>, String> {
    let mut args: Vec<String> = env::args().skip(1).collect();
    if args.first().map(String::as_str) == Some("gusset-build") {
        args.remove(0);
    }

    let mut manifest_path = PathBuf::from("Cargo.toml");
    let mut target_dir: Option<PathBuf> = None;
    let mut target: Option<String> = None;
    let mut stage_dir: Option<PathBuf> = None;
    let mut hash_out: Option<PathBuf> = None;
    let mut go_package = String::from("main");
    let mut debug = false;
    let mut locked = false;
    let mut extra_cargo_args = Vec::new();

    let mut i = 0;
    while i < args.len() {
        match args[i].as_str() {
            "-h" | "--help" => {
                print!("{}", usage());
                return Ok(None);
            }
            "--" => {
                extra_cargo_args.extend_from_slice(&args[i + 1..]);
                break;
            }
            "--debug" => debug = true,
            "--locked" => locked = true,
            "--manifest-path" => {
                i += 1;
                let v = args
                    .get(i)
                    .ok_or_else(|| "--manifest-path requires a value".to_string())?;
                manifest_path = PathBuf::from(v);
            }
            "--target-dir" => {
                i += 1;
                let v = args
                    .get(i)
                    .ok_or_else(|| "--target-dir requires a value".to_string())?;
                target_dir = Some(PathBuf::from(v));
            }
            "--target" => {
                i += 1;
                let v = args
                    .get(i)
                    .ok_or_else(|| "--target requires a value".to_string())?;
                target = Some(v.clone());
            }
            "--stage-dir" => {
                i += 1;
                let v = args
                    .get(i)
                    .ok_or_else(|| "--stage-dir requires a value".to_string())?;
                stage_dir = Some(PathBuf::from(v));
            }
            "--hash-out" => {
                i += 1;
                let v = args
                    .get(i)
                    .ok_or_else(|| "--hash-out requires a value".to_string())?;
                hash_out = Some(PathBuf::from(v));
            }
            "--go-package" => {
                i += 1;
                let v = args
                    .get(i)
                    .ok_or_else(|| "--go-package requires a value".to_string())?;
                go_package = v.clone();
            }
            other => {
                return Err(format!("unknown argument: {other}\n\n{}", usage()));
            }
        }
        i += 1;
    }

    Ok(Some(Cli {
        manifest_path,
        target_dir,
        target,
        stage_dir,
        hash_out,
        go_package,
        debug,
        locked,
        extra_cargo_args,
    }))
}

fn resolve_target_dir(cli: &Cli) -> PathBuf {
    if let Some(td) = &cli.target_dir {
        return td.clone();
    }
    if let Ok(env_td) = env::var("CARGO_TARGET_DIR") {
        if !env_td.is_empty() {
            return PathBuf::from(env_td);
        }
    }
    let manifest_dir = cli
        .manifest_path
        .parent()
        .filter(|p| !p.as_os_str().is_empty())
        .unwrap_or_else(|| Path::new("."));
    manifest_dir.join("target")
}

fn run(cli: Cli) -> Result<(), Error> {
    validate_umbrella_manifest(&cli.manifest_path)?;

    let target_dir = resolve_target_dir(&cli);
    let profile = if cli.debug { "debug" } else { "release" };

    let cargo = env::var("CARGO")
        .ok()
        .filter(|s| !s.is_empty())
        .unwrap_or_else(|| String::from("cargo"));
    let mut cmd = Command::new(&cargo);
    cmd.arg("build");
    if !cli.debug {
        cmd.arg("--release");
    }
    if cli.locked {
        cmd.arg("--locked");
    }
    cmd.arg("--manifest-path").arg(&cli.manifest_path);
    cmd.arg("--target-dir").arg(&target_dir);
    if let Some(t) = &cli.target {
        cmd.arg("--target").arg(t);
    }
    for extra in &cli.extra_cargo_args {
        cmd.arg(extra);
    }

    let status = cmd
        .status()
        .map_err(|e| Error::Io(format!("failed to execute {cargo} build: {e}")))?;
    if !status.success() {
        return Err(Error::Io(format!("{cargo} build failed with {status}")));
    }

    let mut archive_path = target_dir.clone();
    if let Some(t) = &cli.target {
        archive_path.push(t);
    }
    archive_path.push(profile);
    archive_path.push("libgusset.a");

    if !archive_path.is_file() {
        return Err(Error::Validation(format!(
            "cargo build succeeded but {} does not exist; ensure [lib] name = \"gusset\" and crate-type includes \"staticlib\" (R14)",
            archive_path.display()
        )));
    }

    let stage_dir = cli.stage_dir.unwrap_or_else(|| target_dir.join("gusset"));
    let staged_archive = stage_dir.join("libgusset.a");

    let res = ltostrip::strip(&archive_path, &staged_archive)?;
    println!(
        "cargo-gusset-build: staged {} (removed {:?} from {}/{} members{})",
        staged_archive.display(),
        res.removed,
        res.stripped,
        res.members,
        if res.tool.is_empty() {
            String::new()
        } else {
            format!(" with {}", res.tool)
        }
    );

    if let Some(hash_out) = &cli.hash_out {
        let digest = archive_hash::write_archive_hash(
            &staged_archive,
            &archive_path,
            &cli.go_package,
            hash_out,
        )?;
        println!(
            "cargo-gusset-build: updated {} (sha256: {})",
            hash_out.display(),
            digest
        );
    }

    Ok(())
}

fn main() {
    let cli = match parse_args() {
        Ok(Some(c)) => c,
        Ok(None) => return,
        Err(msg) => {
            eprintln!("cargo-gusset-build: {msg}");
            process::exit(2);
        }
    };

    if let Err(err) = run(cli) {
        eprintln!("cargo-gusset-build: {err}");
        process::exit(1);
    }
}
