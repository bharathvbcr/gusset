# Dedicated Bare-Metal Benchmark Runners

Certified benchmark baselines (`bench/results/`) and weekly cross-toolchain ABBA comparisons (`bench/results/toolchains/`) run on single-tenant bare-metal GitHub Actions self-hosted runners rather than shared cloud VMs. Shared runners exhibit noisy-neighbor CPU contention, variable frequency scaling, and host-load jitter that invalidate sub-microsecond transport measurements (`MIN_IDLE=60` in `bench/record.sh` rejects noisy runs).

## Runner Inventory & Labels

Register one dedicated host per target platform with exact runner labels matching `.github/workflows/bench-refresh.yml`:

| Platform | Required Runner Labels | Concurrency |
| --- | --- | --- |
| `linux/amd64` | `self-hosted`, `bare-metal`, `linux`, `X64` | 1 job at a time (single runner service per physical host) |
| `darwin/arm64` | `self-hosted`, `bare-metal`, `macOS`, `ARM64` | 1 job at a time (single runner service per physical host) |

## Security Model (No Fork PRs)

Self-hosted bare-metal runners **must never** execute untrusted fork pull requests:

- `.github/workflows/bench-refresh.yml` triggers **only** on `push` to `main`, `schedule`, and `workflow_dispatch` (never `pull_request` or `pull_request_target`).
- Benchmark jobs hold read-only `contents: read` permissions and `persist-credentials: false` on checkout.
- Automated PR creation runs in a separate `open-pr` job on GitHub-hosted `ubuntu-latest` with `contents: write` and `pull-requests: write` using only `actions/github-script` (no shell execution, no checkout of repository code).
- Configure the GitHub runner group to restrict access to this repository only and disable public/fork workflow access.

## Host Provisioning

### 1. `linux/amd64` Bare-Metal Host

Pin CPU frequency scaling to `performance`, disable background cron noise, and run a single runner instance per host.

```bash
# 1. Install required packages (Ubuntu/Debian example)
sudo apt-get update
sudo apt-get install -y build-essential pkg-config linux-tools-common linux-tools-generic curl git

# 2. Pin all CPU cores to the performance governor (persisted via systemd)
sudo tee /etc/systemd/system/gusset-cpu-governor.service >/dev/null <<'EOF'
[Unit]
Description=Pin CPU frequency governor to performance for Gusset benchmarks
After=multi-user.target

[Service]
Type=oneshot
ExecStart=/bin/sh -c 'for g in /sys/devices/system/cpu/cpu*/cpufreq/scaling_governor; do [ -w "$g" ] && echo performance > "$g"; done'
RemainAfterExit=yes

[Install]
WantedBy=multi-user.target
EOF
sudo systemctl enable --now gusset-cpu-governor.service

# Optional: disable Intel/AMD turbo boost on dedicated benchmark hosts to minimize thermal variance:
#   Intel: echo 1 | sudo tee /sys/devices/system/cpu/intel_pstate/no_turbo
#   AMD:   echo 0 | sudo tee /sys/devices/system/cpu/cpufreq/boost

# 3. Verify governor and idle baseline
cat /sys/devices/system/cpu/cpu0/cpufreq/scaling_governor
# Expected: performance

# 4. Configure GitHub Actions runner (single instance, single job concurrency)
./config.sh \
  --url https://github.com/bharathvbcr/gusset \
  --token "$RUNNER_REG_TOKEN" \
  --name "gusset-bm-linux-amd64-01" \
  --labels "self-hosted,bare-metal,linux,X64" \
  --work "_work" \
  --unattended
sudo ./svc.sh install
sudo ./svc.sh start
```

### 2. `darwin/arm64` Bare-Metal Host (Apple Silicon)

```bash
# 1. Prevent display/system sleep and background indexing during benchmarks
sudo pmset -a sleep 0 displaysleep 0 disksleep 0 powernap 0
# Disable Spotlight indexing on the runner workspace volume if desired:
#   sudo mdutil -i off /path/to/actions-runner/_work

# 2. Ensure Xcode Command Line Tools and Homebrew pkg-config are installed
xcode-select --install || true
brew install pkg-config

# 3. Configure GitHub Actions runner (single instance, single job concurrency)
./config.sh \
  --url https://github.com/bharathvbcr/gusset \
  --token "$RUNNER_REG_TOKEN" \
  --name "gusset-bm-darwin-arm64-01" \
  --labels "self-hosted,bare-metal,macOS,ARM64" \
  --work "_work" \
  --unattended
./svc.sh install
./svc.sh start
```

## Runtime Certification Contract

Every recording executed by `bench/record.sh` on these hosts enforces:

- **Exclusivity lock** (`# gusset-bench-exclusive: yes`): refuses concurrent benchmark recordings on the same host.
- **CPU idle floor** (`MIN_IDLE=60`, `# gusset-bench-min-idle: 60`): samples host CPU idle before and after each run; any reading below 60% fails the recording.
- **Toolchain provenance** (`# gusset-bench-go:` and `# gusset-bench-rust:`): exact `go version` and `rustc --version` recorded in every header and checked against `go.mod` (`go 1.27`) and `Cargo.toml` (`rust-version = "1.100"`) by `tools/benchdoc` and `tools/benchplot`.
- **Statistical sample floor** (`>= 6` samples per benchmark/variant): required for `benchstat` 95% confidence intervals, including `ThreadPressure` (`RECORD_ISOLATE_COUNT=1`, `THREAD_PRESSURE_COUNT=6`).
- **Workflow serialization**: `.github/workflows/bench-refresh.yml` sets `concurrency: { group: bench-refresh, cancel-in-progress: false }` so baseline refresh and weekly toolchain matrices never overlap on the same bare-metal host.
