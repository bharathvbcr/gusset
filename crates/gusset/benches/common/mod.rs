//! What the interleaved bench binaries (`dispatch`, `alloc_counters`) share:
//! the round floor, the failure path, the command line, the ABBA interleaved
//! runner, and the `benchfile`-compatible output formatter.
//!
//! This is `benches/common/mod.rs`, not `benches/common.rs`, and each bench
//! declares it with `mod common;`. Cargo discovers a bench target from
//! `benches/*.rs` and `benches/*/main.rs`; a directory holding only `mod.rs` is
//! neither, so it is compiled into the benches that name it and is not a target
//! of its own. `crates/gusset/Cargo.toml` also lists its benches explicitly.
//!
//! [`MIN_ROUNDS`] is the one copy of the floor. `bench/record.sh` keeps a
//! `WARM_COUNT` that must equal it, because the warm-up asks the cargo bench for
//! exactly that many rounds.

use std::io::{self, Write};
use std::time::Duration;

/// The fewest rounds a run may ask for; also the default. benchstat will not
/// quote a confidence interval below 6 samples, and fewer rounds than this
/// cannot tell an order effect from a difference between arms.
pub const MIN_ROUNDS: u32 = 10;

/// What a bench was asked to do.
pub struct Config {
    pub rounds: u32,
    pub iters: u32,
}

/// Prints `<bench> bench: <msg>` and exits non-zero.
pub fn fail(bench: &str, msg: &str) -> ! {
    eprintln!("{bench} bench: {msg}");
    std::process::exit(1);
}

fn positive(bench: &str, flag: &str, value: Option<String>) -> u32 {
    match value.as_deref().map(str::parse::<u32>) {
        Some(Ok(n)) if n > 0 => n,
        _ => fail(bench, &format!("{flag} needs a positive integer")),
    }
}

/// Reads `--rounds N` and `--iters N` for the bench called `bench`, defaulting
/// to [`MIN_ROUNDS`] and `default_iters`. cargo appends `--bench` when it runs a
/// bench target, so that one is accepted and ignored; anything else is refused
/// rather than skipped, because a typo'd flag would otherwise run the defaults
/// and look like the run that was asked for. A round count below [`MIN_ROUNDS`]
/// is refused too.
pub fn parse_args(bench: &str, default_iters: u32) -> Config {
    let mut cfg = Config {
        rounds: MIN_ROUNDS,
        iters: default_iters,
    };
    let mut args = std::env::args().skip(1);
    while let Some(arg) = args.next() {
        match arg.as_str() {
            "--bench" => {}
            "--rounds" => cfg.rounds = positive(bench, "--rounds", args.next()),
            "--iters" => cfg.iters = positive(bench, "--iters", args.next()),
            other => fail(
                bench,
                &format!("unknown argument {other}; usage: {bench} [--rounds N] [--iters N]"),
            ),
        }
    }
    if cfg.rounds < MIN_ROUNDS {
        fail(
            bench,
            &format!(
                "--rounds {} is below the floor of {MIN_ROUNDS}: fewer rounds cannot separate an \
                 order effect from a difference between arms",
                cfg.rounds
            ),
        );
    }
    cfg
}

/// Arm indices in round `round` (1-based) order: listed on odd rounds, reversed on even.
pub fn round_order(arm_count: usize, round: u32) -> Vec<usize> {
    let mut order: Vec<usize> = (0..arm_count).collect();
    if round.is_multiple_of(2) {
        order.reverse();
    }
    order
}

/// Collected timings and round-order lines from an interleaved benchmark run.
/// Returned so callers can tear down resources and fail on cleanup errors before printing.
pub struct RunOutput {
    pub rounds: u32,
    pub iters: u32,
    pub orders: Vec<String>,
    pub samples: Vec<(String, Vec<Duration>)>,
}

/// Runs a discarded round 0 warmup over `arms`, then `1..=cfg.rounds` in ABBA order.
pub fn run_interleaved<A, N: AsRef<str>>(
    cfg: &Config,
    arms: &[A],
    mut arm_name: impl FnMut(&A) -> N,
    mut measure: impl FnMut(&A, u32) -> Duration,
) -> RunOutput {
    // Round 0: every arm once, discarded so the first arm does not pay the clock ramp.
    for arm in arms {
        let _ = measure(arm, cfg.iters);
    }
    let cap = cfg.rounds as usize;
    let mut samples: Vec<(String, Vec<Duration>)> = arms
        .iter()
        .map(|arm| (arm_name(arm).as_ref().to_owned(), Vec::with_capacity(cap)))
        .collect();
    let mut orders = Vec::with_capacity(cap);
    for round in 1..=cfg.rounds {
        let order = round_order(arms.len(), round);
        let names: Vec<&str> = order.iter().map(|&idx| samples[idx].0.as_str()).collect();
        orders.push(format!(
            "# gusset-bench-rust-round-{round}: {}",
            names.join(" ")
        ));
        for idx in order {
            samples[idx].1.push(measure(&arms[idx], cfg.iters));
        }
    }
    RunOutput {
        rounds: cfg.rounds,
        iters: cfg.iters,
        orders,
        samples,
    }
}

impl RunOutput {
    /// Writes the order header, round comments, and arm-grouped `benchfile` lines.
    pub fn write_results(&self, mut w: impl Write, suite: &str) -> io::Result<()> {
        writeln!(
            w,
            "# gusset-bench-rust-order: {} rounds after a discarded round 0; each round ran every \
             arm once; order alternates (odd rounds as listed, even rounds reversed)",
            self.rounds
        )?;
        for line in &self.orders {
            writeln!(w, "{line}")?;
        }
        for (name, runs) in &self.samples {
            for elapsed in runs {
                let ns = elapsed.as_secs_f64() * 1e9 / f64::from(self.iters);
                writeln!(w, "{suite}/{name}\t{}\t{ns:.1} ns/op", self.iters)?;
            }
        }
        Ok(())
    }

    /// Writes the formatted results to stdout.
    pub fn print_results(&self, suite: &str) {
        if let Err(err) = self.write_results(io::stdout().lock(), suite) {
            panic!("failed writing benchmark results: {err}");
        }
    }
}
