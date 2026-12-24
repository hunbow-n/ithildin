# Local container runtime for managed CLI agents

This document records the architecture decision from spike #208 (parent epic #207) for running isolated CLI agent profiles (e.g. work and personal accounts in parallel) through Ithildin with mandatory Tunlock enforcement.

## Decision

- **Runtime:** Lima `2.3.x` with `vmType: vz` (Apple `Virtualization.framework`), one shared Linux ARM64 VM managed exclusively by Ithildin.
- **Container engine:** Rootless Docker Engine inside the VM (`cgroup v2` with `systemd` driver, `overlayfs` containerd snapshotter). Ithildin talks to the Docker Engine API over a dedicated Unix socket — never the user's Docker Desktop daemon.
- **Images:** Shared, digest-pinned Debian/Ubuntu (`glibc` + Node 24) images per CLI, pulled on demand only for requested clients.
- **Instance model:** One unprivileged container per CLI instance, separate state volume per profile, separate `--internal` Docker network, and a per-profile reverse Unix socket to the Ithildin host gateway.

### Why Lima `vz` over evaluated alternatives

| Candidate | Decision | Key reason |
| --- | --- | --- |
| **Lima `2.3.x` (`vz`)** | **Selected** | Dedicated VM owned by Ithildin, Apache-2.0, `hostLoopback: false`, native reverse Unix socket forwarding, standard Docker API, shared image layers. |
| Docker Desktop | Rejected | Shared daemon with user containers, macOS loopback cannot be blocked, commercial license constraints. |
| Colima | Rejected | Wrapper over Lima without `hostLoopback: false` exposure, mounts `$HOME` by default, slower release cadence. |
| Apple `container` | Rejected | One VM per container (no shared image layers), custom CLI/API, uses `vmnet` (`bridge100`) which conflicts with Tunlock `protected` `pf` rules. |
| Docker Sandboxes (`sbx`) | Rejected | Proprietary, no shared layers between sandboxes, custom API. |
| Custom VZ VM (Dictator-style) | Deferred | Strongest network isolation (vsock-only, no NIC) and custom memory ballooning, but high engineering and maintenance cost (VM lifecycle, guest agent, cgo/entitlements). Remains the primary fallback if revision triggers fire. |

## Supported environments and no-fallback policy

- **Supported:** Apple silicon (`arm64`) Macs running macOS 13 or later (matching Ithildin's `LSMinimumSystemVersion`).
- **Unsupported (fail-closed):** Intel Macs (excluded by #207 policy to maintain a single Linux ARM64 image set without x86_64/Rosetta, even though Lima `vz` supports Intel on macOS 15.5+), macOS < 13, missing runtime components, or Tunlock not in `protected` mode.
- **No fallback:** Managed container mode refuses to start with an explicit reason; it never falls back to Docker Desktop or direct host networking.

## Mandatory VM and container configuration

Every Ithildin-managed Lima instance must enforce:

1. **No default mounts:** `mounts: []` by default. Only explicitly approved project directories are mounted via `virtiofs` (never `$HOME`, Keychain, SSH agent, or Git credential helpers).
2. **No host loopback:** `networkOpts.hostLoopback: false`.
3. **No automatic port forwarding:** Explicitly add a catch-all `ignore: true` rule in `portForwards` so guest processes cannot auto-publish `127.0.0.1` ports onto the Mac.
4. **Isolated container networks:** Profile containers attach **only** to `--internal` Docker networks (verified: direct TCP to `1.1.1.1:443` fails with `Network unreachable`, direct DNS fails, host loopback, Mac LAN, and sibling containers are unreachable).
5. **Unprivileged containers with enforced limits:** No Docker socket, no `--privileged`, no `--network host`. Apply `--memory`, `--memory-swap`, `--cpus`, and `--pids-limit`.
   - Verified on Ubuntu 24.04 minimal ARM64 + rootless Docker 29.10.2 (`systemd` cgroup v2): `--memory=32m --memory-swap=32m` OOM-kills (`exit 137`), `--pids-limit=10` blocks forks (`Resource temporarily unavailable`), and `virtiofs` read/write/modify/`:ro` all work cleanly for `--user 1000:1000` while preserving macOS file ownership.

## Network topology and Tunlock gateway

Tunlock in `direct` mode blocks only `AI_NETS`, and `BYPASS_NETS`/DNS exceptions remain reachable to host processes. Relying on Tunlock `pf` rules alone is insufficient (#210):

- **Host-side gateway over reverse Unix sockets:** Lima `2.3.x` supports `portForwards` with `reverse: true` (`hostSocket` ↔ `guestSocket`). Ithildin exposes a **per-profile reverse Unix socket** into the VM and mounts it into that profile's `--internal` container.
  - Because each profile gets its own socket, `ithil` identifies the profile on the host without trusting headers from the container.
  - Verified: from an `--internal` container, `curl` and `git ls-remote` succeed exclusively through the host-side proxy over the reverse socket, while direct connections fail; killing or closing the host gateway immediately severs upstream connections.
  - Note: Lima creates the guest reverse socket with mode `0600` owned by the guest Lima user; #209/#210 must align container UID/group or place a per-profile socket bridge with scoped permissions.
- **Gateway policy (#210):** Open only while Tunlock `protected` status is freshly verified; deny RFC1918, link-local, Mac LAN IP, `BYPASS_NETS`, and sibling profiles; sever active upstream connections immediately on Tunlock loss.
- **Open design point for #210:** Evaluate whether non-HTTP child tools (SSH, raw TCP, gRPC) require a SOCKS5/TUN bridge over the same reverse socket, and whether VM usernet can be disabled after provisioning so the VM itself has no LAN access at runtime.

## Trust boundary and threat model

- **Shared VM:** Work and personal profiles share one Linux kernel inside the VM. Separation relies on Linux namespaces, seccomp, unprivileged container UIDs, rootless Docker userns, separate state volumes, separate `--internal` networks, and per-profile gateway sockets — **not** a hypervisor boundary.
- **Docker admin rights:** Equal to root inside the VM (within rootless userns). The Docker socket is held only by the `ithil` daemon on the host and is never mounted into containers.
- **VM LAN visibility:** While Lima usernet is active, the VM itself (not `--internal` containers) can reach the Mac's LAN IP. Disabling VM usernet at runtime or tightening gateway-only egress closes this residual surface.
- **When a separate VM instance is required:**
  - Corporate policy or MDM mandates a separate kernel;
  - Simultaneous distinct egress routes are required (one Tunlock exit means one external IP for all profiles sharing it);
  - Corporate data cannot share a Linux kernel with personal profiles.

## Resources, storage, and `virtiofs`

Measured on macOS 27.3, Apple M4 Pro, Lima 2.3.1 (`vmType: vz`), rootless Docker 29.10.2:

- **Latency:**
  - First install (Ubuntu 24.04 minimal ARM64 ~200 MiB + Docker CE): **86 s** (vs 185 s with full Ubuntu 26.04).
  - Cold VM start to `docker version`: **5.8 s** (median of 5).
  - Warm `docker start`: **0.11 s** (median of 5); `claude --version` / `codex --version`: ~**0.2 s**.
- **RAM (important operational constraint):**
  - Lima `vz` attaches `VZVirtioTraditionalMemoryBalloonDevice` without driving a target size; **guest memory is never returned to macOS** while the VM is running (`phys_footprint` reached 4.1 GB on a 4 GiB VM and stayed at 4.1 GB after deleting all containers).
  - Idle CLI footprint is small (~30–50 MB per container, +45 MB for a second Claude Code instance), but active builds + two parallel agents will exceed 4 GiB.
  - **Product requirement (#209/#213):** Make the VM memory limit configurable (expect **6–8 GiB** for two active agents with builds), start the VM on demand, auto-stop when no profiles are active, and display active VM memory allocation in the UI.
- **Disk & `virtiofs`:**
  - Ubuntu 24.04 minimal ARM64 image is ~200 MiB (vs 3.3 GB cache for full Ubuntu 26.04).
  - `virtiofs` is ~**17x slower** on small-file workloads (20,000 files: 6.10 s write / 3.24 s read vs 0.36 s / 0.19 s on a Docker volume; `git status` on 182 files: 0.05 s vs 0.01 s).
  - Keep heavy build artifacts or private clones in VM volumes (#212); avoid fragile volume-over-bind-mount overlays where macOS and Linux ARM64 native addons conflict.

## Distribution and code signing

- **Bundle inside `Ithildin.app`:** Ship `limactl` (~34 MB) and `lima-guestagent.Linux-aarch64.gz` (~7.6 MB) (~41.6 MB uncompressed; ~15–20 MB compressed in DMG) inside the app bundle.
- **Signing:** Sign `limactl` in CI with the permanent `Ithildin Release Signing` certificate (see [RELEASES.md](RELEASES.md)), hardened runtime, and entitlements (`com.apple.security.virtualization`, `com.apple.security.network.client`, `com.apple.security.network.server`). Do **not** download `limactl` on user machines and re-sign ad-hoc locally (avoids Gatekeeper/MDM blocks and Command Line Tools dependencies).
- **VM image provisioning:** Do not use Lima's default `docker` template (`get.docker.com`). Build and host a versioned, SHA256-pinned VM image in CI rather than running pinned `apt-get` installs on user machines (pinned `.deb` versions expire upstream and 1.5–3 min first-boot provisioning is brittle).

## CLI Linux ARM64 compatibility

All seven Ithildin CLIs support Linux ARM64 on a `glibc` + Node 24 base image (`node:24-bookworm-slim`):

| CLI | Checked version | Linux ARM64 | Notes |
| --- | --- | --- | --- |
| Claude Code | `2.1.358` | Yes (`glibc` & `musl`) | npm `@anthropic-ai/claude-code` (`linux-arm64`) |
| Codex | `0.180.0` | Yes | npm `@openai/codex` (`0.180.0-linux-arm64`); writable layer on containerd-snapshotter `overlayfs` is 20.5–36.9 kB (keep `~/.codex` on profile state volume) |
| Qwen Code | `0.31.1` | Yes | npm `@qwen-code/qwen-code`; Node >= 22 |
| OpenCode | `2.6.7` | Yes (`glibc` & `musl`) | GitHub release `opencode-linux-arm64.tar.gz` |
| DeepSeek Harness | `0.3.0-rc.4` | Yes (`glibc`, verified) | npm `@deepseek-ai/dsh`; Node >= 24.22.3; verified `dsh --version` inside `node:24-bookworm-slim` (includes `linux-arm64` native addons: `koffi`, `sharp`, `node-pty`, `sherpa-onnx`) |
| Antigravity | `1.6.4` | Yes (`glibc` only) | `antigravity.google/cli/install.sh`, sha512 manifest; rejects `musl`/Alpine |
| Cursor CLI / Grok Build | `2026.12.23` / unpinned | Yes (`glibc` >= 2.28) | Channel selection (`cursor-agent`, `grok` stable/unified) to be fixed in #216 |

## Reproducible verification config

Minimal `lima.yaml` used to verify rootless Docker cgroups, `virtiofs` permissions, and `--internal` reverse-socket gateway isolation in an isolated `LIMA_HOME`:

```yaml
minimumLimaVersion: 2.0.0
vmType: vz
arch: aarch64
cpus: 4
memory: 4GiB
disk: 20GiB

images:
- location: "https://cloud-images.ubuntu.com/minimal/releases/noble/release-20261203/ubuntu-24.04-minimal-cloudimg-arm64.img"
  arch: "aarch64"
  digest: "sha256:2918d259f1cf0139b452a6c77d780bda5bffd32368f9065931273947737910f7"

mountType: virtiofs
mounts:
- location: "/tmp/ithil-spike-208/workdir"
  mountPoint: "/workspace"
  writable: true

containerd:
  system: false
  user: false

networkOpts:
  hostLoopback: false

portForwards:
- guestSocket: "/var/run/docker.sock"
  hostSocket: "{{.Dir}}/sock/docker.sock"
- guestSocket: "/tmp/ithil-gw.sock"
  hostSocket: "/tmp/ithil-spike-208/gw.sock"
  reverse: true
- guestIP: "0.0.0.0"
  guestIPMustBeZero: false
  proto: any
  ignore: true
```

## Revision triggers

Re-evaluate Lima `vz` (e.g. move to a custom VZ VM with vsock-only networking and active memory ballooning) if any of the following occur:

1. Lima usernet leaks traffic past the host process (UDP, QUIC, IPv6) or the reverse-socket gateway cannot cleanly support required CLI/tool traffic in #210.
2. Static VM memory footprint (no host reclamation) proves unacceptable on 16 GB Macs during real two-profile workloads in #215.
3. Bundling/signing `limactl` + `lima-guestagent` inside `Ithildin.app` fails Gatekeeper/MDM or notarization requirements.
4. Apple `container` gains shared image layers or `sbx` adds shared layers and login-free operation, or corporate policy mandates Docker Desktop Business.
