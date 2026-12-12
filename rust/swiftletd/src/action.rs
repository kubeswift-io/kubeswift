//! Annotation-driven control surface for snapshot/restore actions.
//!
//! The SwiftSnapshot / SwiftRestore controllers drive lifecycle by
//! writing annotations onto the launcher pod; swiftletd watches its
//! own pod, dispatches the requested action to a handler, and writes
//! a status annotation back.
//!
//! Phase 2 wiring status:
//!   * commit 5: skeleton — annotation contract, idempotency, action loop
//!   * commit 6: snapshot capture (pause + snapshot + resume) and
//!               standalone resume — IMPLEMENTED below
//!   * commit 7: restore-receive (spawn_ch_restore + resume sequence)
//!               — still a no-op handler; ships in commit 7
//!
//! # Annotation contract
//!
//! Controller writes (input):
//!
//!   - `kubeswift.io/snapshot-action` — action verb (`capture`,
//!     `resume`, `prepare`).
//!   - `kubeswift.io/snapshot-action-id` — opaque, unique per action
//!     attempt (typically `<resource-name>-<resourceVersion>`).
//!   - `kubeswift.io/snapshot-action-args` — JSON args; shape depends
//!     on the action verb. Empty/absent is allowed.
//!
//! swiftletd writes (output):
//!
//!   - `kubeswift.io/snapshot-status` — `running`, `ready`, `failed`,
//!     `rejected`.
//!   - `kubeswift.io/snapshot-status-id` — mirrors the action-id this
//!     status corresponds to. The controller waits for status-id to
//!     match its own action-id before reading status.
//!   - `kubeswift.io/snapshot-status-detail` — optional human-readable
//!     diagnostic. Always overwritten when status is rewritten.
//!
//! # Concurrency model
//!
//! All annotation writes from this module flow through a single tokio
//! task per launcher pod (the action loop). The other writers in
//! swiftletd (lease poller, socket-ready callback, runtime reporter)
//! own their own annotation keys and do not collide.
//!
//! The action loop owns its [`ActionState`] by value — there is no
//! shared mutable state between the loop and the rest of swiftletd.
//! Idempotency is enforced via the action-id: if the loop sees the
//! same action-id twice, the second occurrence is a no-op. If a
//! different action-id arrives while one is already in flight, the
//! second is rejected (status: `rejected`) without disturbing the
//! first.
//!
//! # Watching the pod
//!
//! The loop reads its pod through [`crate::podwatch::PodFeed`]: a GET first,
//! then a watch on the pod's metadata that delivers each change as soon as
//! the API server has it, in resourceVersion order. The watch is replaced
//! about every 30 s and after each finished dispatch, and the loop polls every
//! 2 s, as it used to, while the watch does not work. Each snapshot runs the
//! same pass as a poll did: the decisions below are made from the whole
//! current state and are idempotent by action id, so the watch only makes the
//! loop look sooner; it is not what makes it correct. A pass whose rejection
//! could not be written is made again after 2 s.
//!
//! The watch is narrowed to the pod's name, which is what the launcher's
//! per-pod Role grants (`get`, `patch` and `watch` on that one pod).
//!
//! Important: we read annotations from the apiserver, not from the
//! pod's downward-API mount. Kubelet's downward-API sync interval is
//! ~60s; the apiserver is current.

use std::collections::BTreeMap;
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Arc;
use std::sync::OnceLock;
use std::time::Duration;
use tokio::sync::Notify;

/// W22 (PR #46 follow-up cluster re-walkthrough): tracks whether a
/// migration-send has completed cleanly. Set inside
/// `dispatch_migration_send`'s success branch (after the W1 gate
/// confirms CH is gone post-vm.send-migration); cleared never (the
/// flag has process lifetime — once a swiftletd has done a successful
/// send, its CH is irrevocably retired).
///
/// main.rs's post-launch report_running(VmStopped) path reads this
/// flag and suppresses the GuestRunning=False write when it's set,
/// avoiding the race against swiftletd-on-dst's W16 GuestRunning=True
/// write. Without this, the two writes (both Patches on the same
/// SwiftGuest condition) race on the apiserver: in S8's
/// cancel-during-Resuming scenario, src's VmStopped landed last,
/// stuck Resuming-live until spec.timeout.
///
/// Local-state-tracking-in-swiftletd-on-src per F2.4 (no
/// controller→swiftletd command channel needed). Matches the D1
/// pattern of tracking state via local primitives (D1 uses
/// runtime_dir/ch.pid for the cancel handler).
pub static MIGRATION_SEND_COMPLETED: AtomicBool = AtomicBool::new(false);

/// Returns true if `dispatch_migration_send` has completed cleanly in
/// this swiftletd process. main.rs uses this to decide whether to
/// suppress the post-launch VmStopped report (W22).
pub fn migration_send_completed_clean() -> bool {
    MIGRATION_SEND_COMPLETED.load(Ordering::SeqCst)
}

/// W23 (PR #46 follow-up cluster re-walkthrough, post-W22): graceful-
/// shutdown signal between the action loop and main.rs on the
/// migration-send terminal write.
///
/// **Distinct from W22 — do not conflate.** W22's
/// MIGRATION_SEND_COMPLETED flag prevents `main.rs` from writing
/// GuestRunning=False/VmStopped after a successful migration-send
/// (avoiding the race against dst-side W16 GuestRunning=True). W23
/// addresses a different race that the W22 fix INTRODUCED:
///
///   - Pre-W22: main's post-launch path called report_running(false,
///     VmStopped), whose apiserver Patch round-trip incidentally
///     gave the action loop ~tens of ms to finish writing the
///     terminal `migration-status: complete` annotation.
///   - Post-W22: main's W22-flag-set branch skips the patch and
///     returns immediately, killing the action loop thread before
///     its terminal-status write call lands. The src pod retains
///     `migration-status: running` forever; the controller never
///     observes the W1 gate and stalls until spec.timeout.
///
/// Fix: action loop fires `notify_one()` on this Notify AFTER the
/// terminal write for a MigrationSend action returns (success or
/// failure). main.rs's W22 success branch awaits `.notified()` with
/// a 10s bounded timeout before exiting. On timeout, log warn and
/// exit anyway — controller's spec.timeout is the ultimate floor.
///
/// Notify semantics: notify_one before notified wakes the next
/// notified call; notify_one is idempotent (at most one stored
/// permit). Matches the "fire once at terminal-write completion,
/// wait once in main" contract.
///
/// F2.4 preserved: no controller→swiftletd channel; this is purely
/// swiftletd-internal main↔action-loop coordination via standard
/// Rust primitives.
static MIGRATION_SEND_TERMINAL_WRITTEN: OnceLock<Arc<Notify>> = OnceLock::new();

/// Returns the singleton Notify used by the action loop to signal
/// "terminal-status write for MigrationSend has completed". main.rs
/// awaits `.notified()` on this with a bounded timeout. Initialised
/// lazily on first call.
pub fn migration_send_terminal_signal() -> Arc<Notify> {
    MIGRATION_SEND_TERMINAL_WRITTEN
        .get_or_init(|| Arc::new(Notify::new()))
        .clone()
}

/// Set once the terminal write of a MigrationSend that COMPLETED has
/// returned. main.rs may exit only on this, not on the signal alone.
///
/// The signal fires for every send, failed ones included, and a
/// `notify_one` with no waiter leaves a permit. A pod whose earlier send
/// failed or was cancelled therefore carries a stale permit: when a later
/// send completes and CH exits, main's `.notified()` returned at once on
/// that permit and the process exited before the completed send wrote
/// `migration-status: complete`. The controller never saw the commit
/// point, its spec.timeout then failed the migration as pre-cutover, and
/// the destination pod, holding the only running copy of the guest, was
/// deleted (lab validation of v0.15.0, D9). The signal now only wakes
/// main to re-check this flag.
static MIGRATION_SEND_COMPLETE_WRITTEN: AtomicBool = AtomicBool::new(false);

/// Waits, up to `timeout`, until the completed send's terminal status
/// write has returned. False on timeout.
pub async fn wait_for_send_complete_written(timeout: Duration) -> bool {
    wait_for_flag(
        &MIGRATION_SEND_COMPLETE_WRITTEN,
        &migration_send_terminal_signal(),
        timeout,
    )
    .await
}

/// Waits until `flag` is set, woken by `signal`. A wake-up with the flag
/// still clear (a permit left by an earlier notify) waits again.
async fn wait_for_flag(flag: &AtomicBool, signal: &Notify, timeout: Duration) -> bool {
    tokio::time::timeout(timeout, async {
        loop {
            // Created before the check: a notify between the check and the
            // await stores a permit this future then consumes.
            let notified = signal.notified();
            if flag.load(Ordering::SeqCst) {
                return;
            }
            notified.await;
        }
    })
    .await
    .is_ok()
}

use kube::api::{Api, Patch, PatchParams};
use kube::Client;
use serde_json::json;

use crate::kube_client;
use crate::podwatch::{KubePodSource, PodFeed, PodSource};

// Annotation keys — snapshot namespace.
//
// The action loop runs against multiple action namespaces (snapshot,
// migration). Each namespace has its own KeySet (see `SNAPSHOT_KEYS`,
// `MIGRATION_KEYS`); these per-namespace constants are the identifier
// strings the KeySet entries point at. Kept as `pub const` so external
// code can reference the canonical key names directly without going
// through the KeySet abstraction.

// Snapshot namespace — controller writes (read by swiftletd).
pub const ACTION_KEY: &str = "kubeswift.io/snapshot-action";
pub const ACTION_ID_KEY: &str = "kubeswift.io/snapshot-action-id";
pub const ACTION_ARGS_KEY: &str = "kubeswift.io/snapshot-action-args";

// Snapshot namespace — swiftletd writes (read by controller).
pub const STATUS_KEY: &str = "kubeswift.io/snapshot-status";
pub const STATUS_ID_KEY: &str = "kubeswift.io/snapshot-status-id";
pub const STATUS_DETAIL_KEY: &str = "kubeswift.io/snapshot-status-detail";
/// Pause window in milliseconds, observed at the action handler. The
/// controller surfaces this in SwiftSnapshot.status.observedPauseWindow.
/// Set only on a successful capture.
pub const STATUS_PAUSE_WINDOW_MS_KEY: &str = "kubeswift.io/snapshot-pause-window-ms";

// Migration namespace — controller / operator writes (read by swiftletd).
pub const MIGRATION_ACTION_KEY: &str = "kubeswift.io/migration-action";
pub const MIGRATION_ACTION_ID_KEY: &str = "kubeswift.io/migration-action-id";
pub const MIGRATION_ACTION_ARGS_KEY: &str = "kubeswift.io/migration-action-args";

// Migration namespace — swiftletd writes (read by controller / operator).
pub const MIGRATION_STATUS_KEY: &str = "kubeswift.io/migration-status";
pub const MIGRATION_STATUS_ID_KEY: &str = "kubeswift.io/migration-status-id";
pub const MIGRATION_STATUS_DETAIL_KEY: &str = "kubeswift.io/migration-status-detail";
/// Observed vCPU-paused window in ms, set on a successful migration's
/// terminal `complete` status. Mirrors snapshot's STATUS_PAUSE_WINDOW_MS_KEY
/// shape but in the migration namespace.
pub const MIGRATION_PAUSE_WINDOW_MS_KEY: &str = "kubeswift.io/migration-pause-window-ms";
/// Best-effort heuristic progress percentage emitted by swiftletd-source
/// during `vm.send-migration` per Phase 3b design doc §5.4. Monotonically
/// increasing 0-95 (capped to make it obvious to operators that the
/// number is heuristic, never authoritative). Read by `swiftctl
/// migration describe` and surfaced with an explicit
/// "(estimate)" qualifier per design §6.2.
pub const MIGRATION_PROGRESS_ESTIMATE_KEY: &str = "kubeswift.io/migration-progress-estimate";

/// The send the progress estimate belongs to. The estimate outlives its send,
/// and the controller used to read a previous send's last value as a new
/// migration's progress (95% at the start); it now ignores one naming another
/// send.
pub const MIGRATION_PROGRESS_ESTIMATE_ID_KEY: &str = "kubeswift.io/migration-progress-estimate-id";

/// Pod-network baseline bandwidth used to compute the
/// `migration-progress-estimate` annotation per Phase 3b design doc
/// §5.4. **Calico-VXLAN-specific** measurement from spike Q4 (107.2
/// MB/s CH `vm.send-migration` throughput on the spike cluster's
/// Hetzner gigabit interconnect, which is ~95% of the 112.75 MB/s raw
/// TCP ceiling). Operators on other CNI implementations may see
/// different efficiency floors; the estimate is least accurate on
/// cluster configurations furthest from spike.
///
/// If walkthroughs find the heuristic drifts materially on
/// representative workloads, the planned follow-up is to expose the
/// baseline as `SwiftGuestClass.spec.migrationProgressBaselineMBps`
/// (operator override). Phase 3b PR 1 ships the hardcoded constant;
/// don't ship the field pre-emptively.
pub const PROGRESS_BASELINE_MBPS: f64 = 108.0;

/// Poll cadence for the CH >= v53 non-blocking `send-migration` completion
/// wait ([`swift_ch_client::ApiClient::wait_for_send_migration_terminal`]).
/// CH v53 returns 204 the instant it *accepts* the migration (#8021) and
/// runs pre-copy/stop-and-copy on a background thread, so completion is
/// observed by polling `vm.info` this often until the source process exits
/// (success) or the migration deadline elapses (failure). 200 ms reports
/// completion promptly while keeping the same-host UNIX-socket query rate
/// negligible; the v53 spike polled at ~100 ms with no adverse effect.
const MIGRATION_SEND_POLL_INTERVAL: std::time::Duration = std::time::Duration::from_millis(200);

/// Phase 2 unsafe-plaintext acknowledgement annotation. Required on
/// the launcher pod for swiftletd to accept any migration action — the
/// S2 mitigation gate.
/// Set to the literal string `ack` by the operator to acknowledge that
/// Phase 2 carries unauthenticated guest state in cleartext. Phase 3
/// removes this annotation entirely once mTLS lands.
pub const MIGRATION_PHASE2_ACK_KEY: &str = "kubeswift.io/migration-phase2-unsafe-plaintext";

// Identity namespace — controller writes (read by swiftletd). Drives the
// in-guest identity agent over vsock (regenerate machine-id / SSH keys /
// hostname / MAC + re-DHCP on a cloneFromSnapshot clone).
pub const IDENTITY_ACTION_KEY: &str = "kubeswift.io/identity-action";
pub const IDENTITY_ACTION_ID_KEY: &str = "kubeswift.io/identity-action-id";
pub const IDENTITY_ACTION_ARGS_KEY: &str = "kubeswift.io/identity-action-args";

// Identity namespace — swiftletd writes (read by controller).
pub const IDENTITY_STATUS_KEY: &str = "kubeswift.io/identity-status";
pub const IDENTITY_STATUS_ID_KEY: &str = "kubeswift.io/identity-status-id";
pub const IDENTITY_STATUS_DETAIL_KEY: &str = "kubeswift.io/identity-status-detail";

// Sandbox-exec namespace — controller writes (read by swiftletd). Runs a
// checked-out warm-slot's workload over vsock (SwiftSandboxPool checkout).
pub const SANDBOX_EXEC_ACTION_KEY: &str = "kubeswift.io/sandbox-exec-action";
pub const SANDBOX_EXEC_ACTION_ID_KEY: &str = "kubeswift.io/sandbox-exec-action-id";
pub const SANDBOX_EXEC_ACTION_ARGS_KEY: &str = "kubeswift.io/sandbox-exec-action-args";

// Sandbox-exec namespace — swiftletd writes (read by controller). status=complete
// on a run, detail = the workload's exit code; status=failed on agent-unreachable.
pub const SANDBOX_EXEC_STATUS_KEY: &str = "kubeswift.io/sandbox-exec-status";
pub const SANDBOX_EXEC_STATUS_ID_KEY: &str = "kubeswift.io/sandbox-exec-status-id";
pub const SANDBOX_EXEC_STATUS_DETAIL_KEY: &str = "kubeswift.io/sandbox-exec-status-detail";

/// Annotation key set for one action namespace. Each namespace
/// (snapshot, migration) has its own KeySet; the action loop runs
/// `decide` against each per tick.
///
/// `KeySet` is `Copy` so it can be passed by value to async handlers
/// without lifetime gymnastics. All entries are `'static` strings.
#[derive(Debug, Clone, Copy)]
pub struct KeySet {
    pub action_key: &'static str,
    pub action_id_key: &'static str,
    pub action_args_key: &'static str,
    pub status_key: &'static str,
    pub status_id_key: &'static str,
    pub status_detail_key: &'static str,
    /// When `Some`, `decide` requires this annotation to be set to the
    /// literal string `ack` for any action in this namespace to be
    /// accepted. Phase 2 migration uses this for the
    /// `migration-phase2-unsafe-plaintext` gate (§8.2.1). Snapshot's
    /// KeySet has `None`.
    pub ack_key: Option<&'static str>,
    /// Maps the action verb string from the action_key annotation to
    /// an [`ActionKind`]. Each namespace has its own verb dictionary.
    pub parse_verb: fn(&str) -> ActionKind,
    /// Identifier string used in log lines and rejection details. Stays
    /// stable across releases; treated as part of the operator-visible
    /// surface.
    pub namespace: &'static str,
}

/// Snapshot namespace key set. Used by `dispatch_capture`, `dispatch_resume`,
/// and (Phase 2 commit 7) `dispatch_restore_prepare`.
pub static SNAPSHOT_KEYS: KeySet = KeySet {
    action_key: ACTION_KEY,
    action_id_key: ACTION_ID_KEY,
    action_args_key: ACTION_ARGS_KEY,
    status_key: STATUS_KEY,
    status_id_key: STATUS_ID_KEY,
    status_detail_key: STATUS_DETAIL_KEY,
    ack_key: None,
    parse_verb: parse_snapshot_verb,
    namespace: "snapshot",
};

/// Migration namespace key set. Used by `dispatch_migration_send`,
/// `dispatch_migration_receive`, `dispatch_migration_cancel`. The ack-key
/// gate enforces the Phase 2 plaintext-transport acknowledgement.
pub static MIGRATION_KEYS: KeySet = KeySet {
    action_key: MIGRATION_ACTION_KEY,
    action_id_key: MIGRATION_ACTION_ID_KEY,
    action_args_key: MIGRATION_ACTION_ARGS_KEY,
    status_key: MIGRATION_STATUS_KEY,
    status_id_key: MIGRATION_STATUS_ID_KEY,
    status_detail_key: MIGRATION_STATUS_DETAIL_KEY,
    ack_key: Some(MIGRATION_PHASE2_ACK_KEY),
    parse_verb: parse_migration_verb,
    namespace: "migration",
};

/// Identity namespace key set. Used by `dispatch_identity_regenerate`. No
/// ack-gate (the transport is intra-pod host<->guest vsock, not a cross-pod
/// channel).
pub static IDENTITY_KEYS: KeySet = KeySet {
    action_key: IDENTITY_ACTION_KEY,
    action_id_key: IDENTITY_ACTION_ID_KEY,
    action_args_key: IDENTITY_ACTION_ARGS_KEY,
    status_key: IDENTITY_STATUS_KEY,
    status_id_key: IDENTITY_STATUS_ID_KEY,
    status_detail_key: IDENTITY_STATUS_DETAIL_KEY,
    ack_key: None,
    parse_verb: parse_identity_verb,
    namespace: "identity",
};

/// Sandbox-exec namespace key set. Used by `dispatch_sandbox_exec` to run a
/// checked-out warm-slot's workload over vsock. No ack-gate (intra-pod host<->guest
/// vsock, like identity).
pub static SANDBOX_KEYS: KeySet = KeySet {
    action_key: SANDBOX_EXEC_ACTION_KEY,
    action_id_key: SANDBOX_EXEC_ACTION_ID_KEY,
    action_args_key: SANDBOX_EXEC_ACTION_ARGS_KEY,
    status_key: SANDBOX_EXEC_STATUS_KEY,
    status_id_key: SANDBOX_EXEC_STATUS_ID_KEY,
    status_detail_key: SANDBOX_EXEC_STATUS_DETAIL_KEY,
    ack_key: None,
    parse_verb: parse_sandbox_verb,
    namespace: "sandbox-exec",
};

/// Env var the SwiftGuest controller sets on the launcher container when
/// live-migration mTLS is enabled (Phase 3c PR 4). When set, swiftletd runs
/// in "secured mode": it validates the migration URL is a loopback address
/// (S1) and bypasses the plaintext-ack gate (the channel is TLS). Must
/// match `internal/migrationsidecar.EnvMTLSEnabled` on the Go side.
pub const MIGRATION_MTLS_ENV: &str = "KUBESWIFT_MIGRATION_MTLS";

/// True when the launcher is running in secured (mTLS) migration mode.
pub fn secured_migration_mode() -> bool {
    secured_from(std::env::var(MIGRATION_MTLS_ENV).ok().as_deref())
}

/// Pure helper for [`secured_migration_mode`] — secured when the value is
/// exactly "1" or "true".
fn secured_from(v: Option<&str>) -> bool {
    matches!(v, Some("1") | Some("true"))
}

/// Returns the migration [`KeySet`], dropping the plaintext-ack requirement
/// when secured mode is active. Under mTLS the channel is authenticated, so
/// the `migration-phase2-unsafe-plaintext: ack` escape-hatch is moot and
/// must not gate the secured flow (design §6.2). The controller KEEPS
/// emitting the ack for now (harmless — we ignore it here), so there is no
/// version-skew window during a rolling upgrade.
pub fn migration_keys() -> KeySet {
    migration_keys_for(secured_migration_mode())
}

/// Pure helper for [`migration_keys`].
fn migration_keys_for(secured: bool) -> KeySet {
    let mut k = MIGRATION_KEYS;
    if secured {
        k.ack_key = None;
    }
    k
}

/// Validates that a CH migration URL targets a loopback address. Under
/// secured mode the controller writes `tcp:127.0.0.1:<port>` (the local
/// stunnel proxy); an attacker who rewrote the operator-writable
/// `migration-action-args` to a remote IP would otherwise make CH stream
/// the guest in cleartext to that endpoint — the S1 risk mTLS does not
/// close on its own (design §6.1). `unix:` sockets are inherently local and
/// always pass. Only invoked under secured mode (the plaintext path still
/// targets the remote dst IP directly).
pub fn validate_loopback_url(url: &str) -> Result<(), String> {
    if url.strip_prefix("unix:").is_some() {
        return Ok(());
    }
    let rest = url.strip_prefix("tcp:").ok_or_else(|| {
        format!(
            "secured migration: unsupported URL scheme (want tcp:/unix:): {}",
            url
        )
    })?;
    let host = if let Some(after) = rest.strip_prefix('[') {
        // [ipv6]:port
        let end = after
            .find(']')
            .ok_or_else(|| format!("secured migration: malformed bracketed host: {}", url))?;
        &after[..end]
    } else {
        match rest.rfind(':') {
            Some(i) => &rest[..i],
            None => rest,
        }
    };
    let loopback = host == "localhost"
        || host
            .parse::<std::net::IpAddr>()
            .map(|ip| ip.is_loopback())
            .unwrap_or(false);
    if loopback {
        Ok(())
    } else {
        Err(format!(
            "secured migration: refusing non-loopback host {:?} (S1: migration URL must be localhost under mTLS): {}",
            host, url
        ))
    }
}

/// The port a plaintext migration destination listens on: the controller's
/// `migrationListenPort` (internal/controller/swiftmigration). Change both
/// together.
pub const PLAINTEXT_MIGRATION_PORT: u16 = 6789;

/// Validates a plaintext (no mTLS) migration send target. The controller
/// writes exactly `tcp:<destination pod IP>:6789`; anything else (a `unix:`
/// path, a host name, another port, a loopback or unspecified address) did
/// not come from it and is refused. This narrows what a forged action can
/// do; the launcher pod admission gate (kubeswift-launcher-pod-gate) is what
/// keeps anyone but the controller from writing the action at all.
pub fn validate_plaintext_url(url: &str) -> Result<(), String> {
    let rest = url.strip_prefix("tcp:").ok_or_else(|| {
        format!(
            "plaintext migration: refusing target {:?}: want tcp:<destination pod IP>:{}",
            url, PLAINTEXT_MIGRATION_PORT
        )
    })?;
    // `ip:port`, `[v6]:port`, or the controller's unbracketed `v6:port`.
    let addr: std::net::SocketAddr = rest
        .parse()
        .ok()
        .or_else(|| {
            let (host, port) = rest.rsplit_once(':')?;
            Some(std::net::SocketAddr::new(
                host.parse().ok()?,
                port.parse().ok()?,
            ))
        })
        .ok_or_else(|| {
            format!(
                "plaintext migration: refusing target {:?}: want tcp:<IP literal>:{}",
                url, PLAINTEXT_MIGRATION_PORT
            )
        })?;
    let ip = addr.ip();
    if ip.is_loopback() || ip.is_unspecified() || ip.is_multicast() {
        return Err(format!(
            "plaintext migration: refusing target {:?}: not a pod address",
            url
        ));
    }
    if addr.port() != PLAINTEXT_MIGRATION_PORT {
        return Err(format!(
            "plaintext migration: refusing target {:?}: port must be {}",
            url, PLAINTEXT_MIGRATION_PORT
        ));
    }
    Ok(())
}

/// Maps a snapshot-namespace verb string to an [`ActionKind`].
fn parse_snapshot_verb(verb: &str) -> ActionKind {
    match verb {
        "capture" => ActionKind::SnapshotCapture,
        "resume" => ActionKind::SnapshotResume,
        "suspend" => ActionKind::SandboxSuspend,
        "prepare" => ActionKind::RestorePrepare,
        other => ActionKind::Unknown(other.to_string()),
    }
}

/// Maps a migration-namespace verb string to an [`ActionKind`].
fn parse_migration_verb(verb: &str) -> ActionKind {
    match verb {
        "send" => ActionKind::MigrationSend,
        "receive" => ActionKind::MigrationReceive,
        "cancel" => ActionKind::MigrationCancel,
        "cancel-send" => ActionKind::MigrationCancelSend,
        other => ActionKind::Unknown(other.to_string()),
    }
}

/// Maps an identity-namespace verb string to an [`ActionKind`].
fn parse_identity_verb(verb: &str) -> ActionKind {
    match verb {
        "regenerate" => ActionKind::IdentityRegenerate,
        other => ActionKind::Unknown(other.to_string()),
    }
}

/// Maps a sandbox-exec-namespace verb string to an [`ActionKind`].
fn parse_sandbox_verb(verb: &str) -> ActionKind {
    match verb {
        "run" => ActionKind::SandboxExec,
        other => ActionKind::Unknown(other.to_string()),
    }
}

/// Default per-call timeout for pause/resume/snapshot when the action
/// args don't carry a `timeout_seconds` hint. 600s covers a 200 GiB VM
/// at the Phase 0 ~2.8s/GiB curve with margin; the controller passes
/// a tighter, size-derived value in practice.
pub const DEFAULT_ACTION_TIMEOUT_SECS: u64 = 600;

/// Action verbs the controller (or operator, in Phase 2 manual demo)
/// can ask for. Each variant belongs to one namespace (snapshot or
/// migration); the parser is selected via `KeySet.parse_verb`.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum ActionKind {
    // Snapshot namespace — `kubeswift.io/snapshot-action` verbs.
    /// pause -> snapshot(destination_url) -> resume. Ships in commit 6.
    SnapshotCapture,
    /// Stand-alone resume after a paused VM (used after restore-prepare
    /// completes). Ships in commit 6 alongside capture.
    SnapshotResume,
    /// Bring up a fresh CH process via spawn_ch_restore. Ships in commit 7.
    RestorePrepare,
    /// Sandbox suspend: pause, snapshot to the node's suspend directory, and
    /// leave the microVM paused for the launcher to stop (suspend.rs).
    SandboxSuspend,

    // Migration namespace — `kubeswift.io/migration-action` verbs.
    // Ships in PR-B / PR-C of live-migration Phase 2.
    /// Source-side: invoke `vm.send-migration` to stream guest state to
    /// the destination CH. Long-lived (tens of seconds typical).
    MigrationSend,
    /// Destination-side: invoke `vm.receive-migration` to await the
    /// source's connection and restore guest state. Long-lived.
    MigrationReceive,
    /// Destination-side cancel primitive: SIGKILL the local CH child.
    /// The source CH automatically resumes on the dst-kill (Q1d-F2).
    MigrationCancel,
    /// Source-side cancel (CH >= v54): `vm.cancel-migration` on the send in
    /// progress. Only a launcher advertising `migration-cancel` is sent one.
    /// It reports whether the cancel was delivered (migration-cancel-result);
    /// the send's own status says how the migration ended.
    MigrationCancelSend,

    // Identity namespace — `kubeswift.io/identity-action` verbs.
    /// Regenerate a cloneFromSnapshot clone's identity in place over vsock:
    /// machine-id / SSH host keys / hostname / MAC + re-DHCP, with no reboot.
    IdentityRegenerate,

    // Sandbox-exec namespace — `kubeswift.io/sandbox-exec-action` verbs.
    /// Run a checked-out warm-slot's workload in the guest over vsock (single-shot
    /// exec into /newroot), reporting the exit code (SwiftSandboxPool checkout).
    SandboxExec,

    /// Anything else — surfaces as a malformed-rejection so the
    /// controller learns immediately rather than the launcher silently
    /// stalling on an unknown verb.
    Unknown(String),
}

impl ActionKind {
    /// Map an `kubeswift.io/snapshot-action` value to a kind.
    ///
    /// Retained for backward compatibility with callers outside the
    /// action loop (none today). Internally, prefer
    /// `KeySet.parse_verb(verb)` which is namespace-aware.
    pub fn from_verb(verb: &str) -> Self {
        parse_snapshot_verb(verb)
    }
}

/// One action requested by the controller, with its idempotency key.
#[derive(Debug, Clone, PartialEq)]
pub struct PendingAction {
    pub kind: ActionKind,
    pub id: String,
    pub args: serde_json::Value,
}

/// Output of [`decide`] — what the action loop should do given the
/// current pod annotations and its own local state.
#[derive(Debug, Clone, PartialEq)]
pub enum ActionDecision {
    /// No action annotation, or annotation matches what we already
    /// finished. Loop sleeps and tries again next tick.
    Idle,
    /// New action — start handling it.
    Accept(PendingAction),
    /// Same action-id as one we already finished. No-op (do not
    /// re-execute; the controller is just rewriting unchanged spec).
    Idempotent { id: String },
    /// A different action-id arrived while we still have one in
    /// flight. We refuse; the controller learns via the rejected
    /// status annotation.
    RejectInFlight {
        incoming_id: String,
        current_id: String,
    },
    /// The namespace requires an ack-gate annotation (Phase 2's
    /// `migration-phase2-unsafe-plaintext: ack`) and it is missing,
    /// empty, or set to a value other than `ack`. Surfaced as a
    /// `Rejected` status with the action-id mirrored — different
    /// from `RejectMalformed` because the action-id IS present and
    /// the controller can correlate the rejection.
    RejectAckMissing {
        incoming_id: String,
        ack_key: &'static str,
    },
    /// Annotation set is incomplete or otherwise unparseable.
    RejectMalformed(String),
}

/// Status verbs swiftletd emits.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum StatusKind {
    Running,
    Ready,
    Failed,
    Rejected,
    /// Namespace-specific status verb override. Used by migration to
    /// emit `"complete"` (source success) and `"running"` (destination
    /// success); the
    /// shared `Ready` variant ("ready") stays the snapshot success
    /// verb to avoid breaking SwiftSnapshot/SwiftRestore controllers.
    Custom(&'static str),
}

impl StatusKind {
    pub fn as_str(self) -> &'static str {
        match self {
            StatusKind::Running => "running",
            StatusKind::Ready => "ready",
            StatusKind::Failed => "failed",
            StatusKind::Rejected => "rejected",
            StatusKind::Custom(s) => s,
        }
    }
}

/// Per-namespace local state. One slot in `ActionState` per
/// namespace (snapshot, migration). Independent across namespaces:
/// finishing a snapshot does not reset migration state and vice versa.
#[derive(Default, Debug)]
pub struct NamespaceState {
    /// action-id of the last action we drove to a terminal status
    /// (Ready, Failed, or Rejected). Used for idempotency: if the
    /// controller's annotations still reference this id, we ignore
    /// rather than re-execute.
    pub last_completed_id: Option<String>,
    /// Action currently being processed in this namespace. `None`
    /// when idle. The loop dispatches at most one action per
    /// namespace at a time; namespaces can have at most one in-flight
    /// each.
    pub in_flight: Option<PendingAction>,
    /// A migration cancel accepted while `in_flight` was running. From then
    /// on the annotations carry its id, so it is also the idempotency key
    /// until the interrupted action finishes.
    pub cancel_id: Option<String>,
    /// Whether that cancel's dispatch is still running.
    pub cancel_running: bool,
    /// Whether that cancel killed the destination (its result was
    /// `CANCELLED`). If so the interrupted action's own terminal status is
    /// not written: the cancel's is the acknowledgement the controller waits
    /// for, and a later write would replace it.
    pub cancel_killed: bool,
    /// The interrupted action's completion, held while its cancel is still
    /// running so the cancel's outcome decides whether it is written.
    pub(crate) deferred: Option<Completion>,
}

/// Local state the action loop carries across iterations. Holds
/// per-namespace state for snapshot and migration so the two
/// namespaces' idempotency and in-flight tracking remain independent.
///
/// Mutual exclusion across namespaces (no concurrent snapshot +
/// migration on the same guest) is enforced at dispatch time in
/// `handle_pod_state`, not by sharing this state.
#[derive(Default, Debug)]
pub struct ActionState {
    pub snapshot: NamespaceState,
    pub migration: NamespaceState,
    pub identity: NamespaceState,
    pub sandbox: NamespaceState,
}

/// Pure-function action-decision logic. Tested in isolation — no
/// kube-rs dependency, no I/O, no async. The action loop calls this
/// each tick with the freshly-fetched annotations, the namespace's
/// `KeySet`, and the namespace's current in-memory state.
///
/// The decision tree:
///
/// 1. **Idle** — no `action_key` set, or set empty.
/// 2. **RejectMalformed** — `action_key` set without `action_id_key`.
/// 3. **Idempotent** — `action_id_key` matches `last_completed_id` or
///    matches the in-flight action's id.
/// 4. **RejectInFlight** — different action-id arrives while one is in
///    flight (cancel verbs are exempt from this gate). `handle_namespace`
///    does not write this as a rejection: the incoming action waits and is
///    decided again once the running one finishes. Dispatches run off the
///    loop, so a cancel is seen while the receive it cancels is running.
/// 5. **RejectAckMissing** — namespace has `ack_key=Some(_)` but the
///    annotation is absent or has a value other than `ack`. Phase 2
///    plaintext-transport gate (§8.2.1).
/// 6. **Accept** — all gates pass.
pub fn decide(
    annotations: &BTreeMap<String, String>,
    keys: &KeySet,
    last_completed_id: Option<&str>,
    in_flight_id: Option<&str>,
) -> ActionDecision {
    let verb = match annotations.get(keys.action_key) {
        Some(v) if !v.is_empty() => v.as_str(),
        _ => return ActionDecision::Idle,
    };
    let id = match annotations.get(keys.action_id_key) {
        Some(i) if !i.is_empty() => i.clone(),
        _ => {
            return ActionDecision::RejectMalformed(format!(
                "{} set without {}",
                keys.action_key, keys.action_id_key
            ))
        }
    };
    if last_completed_id == Some(id.as_str()) {
        return ActionDecision::Idempotent { id };
    }
    let kind = (keys.parse_verb)(verb);
    // Cancel verbs bypass the in-flight gate (Q1d-F2). All other verbs
    // follow the normal RejectInFlight rule. Whether an accepted cancel then
    // interrupts the running action is `handle_namespace`'s call: only a
    // receive is.
    let is_cancel = matches!(
        kind,
        ActionKind::MigrationCancel | ActionKind::MigrationCancelSend
    );
    if let Some(current) = in_flight_id {
        if current == id {
            // Same action still being processed — quiet no-op.
            return ActionDecision::Idempotent { id };
        }
        if !is_cancel {
            return ActionDecision::RejectInFlight {
                incoming_id: id,
                current_id: current.to_string(),
            };
        }
        // is_cancel: fall through to ack-gate + Accept.
    }
    // Phase 2 ack-gate: Phase 2 plaintext-transport ack annotation must
    // be present on any namespace that requires it. Run AFTER action-id
    // parsing so the rejection's status-id can be correlated by the
    // controller — RejectAckMissing carries the incoming action-id.
    if let Some(ack_key) = keys.ack_key {
        let acked = matches!(annotations.get(ack_key).map(|s| s.as_str()), Some("ack"));
        if !acked {
            return ActionDecision::RejectAckMissing {
                incoming_id: id,
                ack_key,
            };
        }
    }
    let args = annotations
        .get(keys.action_args_key)
        .and_then(|s| serde_json::from_str(s).ok())
        .unwrap_or(serde_json::Value::Null);
    ActionDecision::Accept(PendingAction { kind, id, args })
}

/// Outcome returned by a dispatched action. Carries an optional
/// detail string (mirrored into `kubeswift.io/snapshot-status-detail`)
/// and an optional observed pause window in milliseconds (only set by
/// the capture path; mirrored into
/// `kubeswift.io/snapshot-pause-window-ms`).
#[derive(Debug, Default, Clone, PartialEq)]
pub struct ActionOutcome {
    pub detail: Option<String>,
    pub pause_window_ms: Option<u64>,
    /// Override the terminal-success status string. Defaults to
    /// `StatusKind::Ready` ("ready") when None — that's the snapshot
    /// success verb.
    ///
    /// Migration source uses `Some("complete")`; migration destination
    /// uses `Some("running")`. The string is written verbatim to the
    /// status annotation; the controller (or operator, in Phase 2
    /// manual demo) reads the matching value to detect terminal
    /// success.
    pub success_status: Option<&'static str>,
    /// Write no terminal status for this action. Set by a migration cancel
    /// that refused to act (see [`dispatch_migration_cancel`]): the
    /// migration completed, and any status it wrote would either read as a
    /// cancel acknowledgement or overwrite the destination's `running`.
    pub suppress_status: bool,
}

impl ActionOutcome {
    pub fn detail(s: impl Into<String>) -> Self {
        Self {
            detail: Some(s.into()),
            pause_window_ms: None,
            success_status: None,
            suppress_status: false,
        }
    }
}

/// Dispatch a pending action. Returns the outcome on success or a
/// human-readable detail string on failure (mirrored into the
/// status-detail annotation).
///
/// Migration variants dispatch through their own handlers; see
/// `dispatch_migration_send`, `dispatch_migration_receive`,
/// `dispatch_migration_cancel`.
pub async fn dispatch(action: &PendingAction, api_socket: &Path) -> Result<ActionOutcome, String> {
    match &action.kind {
        ActionKind::SnapshotCapture => dispatch_capture(action, api_socket).await,
        ActionKind::SnapshotResume => dispatch_resume(action, api_socket).await,
        ActionKind::SandboxSuspend => crate::suspend::dispatch(action, api_socket),
        ActionKind::RestorePrepare => {
            // Phase 2 commit 7 wires this in.
            log::info!(
                "dispatch_restore_prepare id={} (skeleton no-op; commit 7)",
                action.id
            );
            Ok(ActionOutcome::detail(
                "skeleton no-op: restore-prepare not yet wired",
            ))
        }
        ActionKind::MigrationSend => dispatch_migration_send(action, api_socket).await,
        ActionKind::MigrationReceive => dispatch_migration_receive(action, api_socket).await,
        ActionKind::MigrationCancel => dispatch_migration_cancel(action, api_socket).await,
        ActionKind::MigrationCancelSend => dispatch_migration_cancel_send(action, api_socket),
        ActionKind::IdentityRegenerate => dispatch_identity_regenerate(action, api_socket).await,
        ActionKind::SandboxExec => dispatch_sandbox_exec(action, api_socket).await,
        ActionKind::Unknown(verb) => {
            log::warn!(
                "dispatch_unknown_action_verb verb={} id={}",
                verb,
                action.id
            );
            Err(format!("unknown action verb: {}", verb))
        }
    }
}

/// Args parsed from `kubeswift.io/identity-action-args` for the `regenerate`
/// verb. The controller writes these from
/// `SwiftGuest.spec.cloneFromSnapshot.regenerate` + the per-clone MAC/hostname.
#[derive(Debug, Default, serde::Deserialize)]
#[serde(rename_all = "camelCase")]
struct IdentityRegenArgs {
    #[serde(default)]
    items: Vec<String>,
    #[serde(default)]
    mac: Option<String>,
    #[serde(default)]
    hostname: Option<String>,
    #[serde(default)]
    renew_lease: bool,
    #[serde(default)]
    timeout_seconds: Option<u64>,
}

/// Identity-regen timeout. The agent resumes from RAM (already running on a
/// clone), so it answers ~immediately; the floor is the in-guest dhclient renew.
const IDENTITY_ACTION_TIMEOUT_SECS: u64 = 30;

/// Connect to the in-guest identity agent over vsock and ask it to regenerate
/// the clone's identity in place. The vsock socket lives next to the CH API
/// socket (`<runtime-dir>/vsock.sock`). Returns a `GuestAgentUnreachable` detail
/// when the agent does not answer (absent / device-less / timeout) so the
/// controller maps it to CloneIdentityRegenerated=False (PR 4) — never a silent
/// success. The new IP is also discovered by the (v0.4.3) restore lease poller
/// via dnsmasq, so this path does not need to surface it.
async fn dispatch_identity_regenerate(
    action: &PendingAction,
    api_socket: &Path,
) -> Result<ActionOutcome, String> {
    let args: IdentityRegenArgs = if action.args.is_null() {
        IdentityRegenArgs::default()
    } else {
        serde_json::from_value(action.args.clone())
            .map_err(|e| format!("parse identity args: {}", e))?
    };
    let vsock_socket = api_socket
        .parent()
        .unwrap_or_else(|| Path::new("/"))
        .join("vsock.sock");
    let timeout = std::time::Duration::from_secs(
        args.timeout_seconds.unwrap_or(IDENTITY_ACTION_TIMEOUT_SECS),
    );
    let req = swift_vsock_client::IdentityRequest::regenerate(
        args.items,
        args.mac,
        args.hostname,
        args.renew_lease,
    );
    log::info!(
        "dispatch_identity_regenerate id={} socket={}",
        action.id,
        vsock_socket.display()
    );
    // The vsock client is synchronous; run it off the action loop's
    // current_thread runtime so a slow in-guest dhclient cannot wedge the loop
    // (contrast the migration-send sync-in-async wedge, TFU #14).
    let resp = tokio::task::spawn_blocking(move || {
        swift_vsock_client::regenerate_identity(&vsock_socket, &req, timeout)
    })
    .await
    .map_err(|e| format!("identity task join: {}", e))?
    .map_err(|e| format!("GuestAgentUnreachable: {}", e))?;

    if !resp.ok {
        return Err(format!(
            "agent error: {}",
            resp.error.unwrap_or_else(|| "unknown".to_string())
        ));
    }
    Ok(ActionOutcome::detail(format!(
        "regenerated {:?}{}",
        resp.regenerated,
        resp.new_ip
            .map(|ip| format!(", ip={}", ip))
            .unwrap_or_default()
    )))
}

/// Args parsed from `kubeswift.io/sandbox-exec-action-args` for the `run` verb.
/// The controller writes these from the checked-out SwiftSandbox's resolved
/// workload (command/args -> argv, env, workingDir -> cwd).
#[derive(Debug, Default, serde::Deserialize)]
#[serde(rename_all = "camelCase")]
struct SandboxExecArgs {
    #[serde(default)]
    argv: Vec<String>,
    #[serde(default)]
    env: Vec<String>,
    #[serde(default)]
    cwd: String,
    #[serde(default)]
    timeout_seconds: Option<u64>,
    /// The checked-out sandbox's workload probes, run while the workload does.
    #[serde(default)]
    probes: Option<crate::intent::SandboxProbes>,
    /// Secret-backed variables: references, read here with this launcher's
    /// own account and sent to the guest over vsock with the rest of env.
    #[serde(default)]
    secret_env: Vec<crate::intent::SecretEnvRef>,
    /// Secret files: references, read here and written by the guest agent
    /// into the sandbox root before the workload runs.
    #[serde(default)]
    secret_files: Vec<crate::intent::SecretFileRef>,
    /// Egress credentials: references; the values go to the egress proxy's
    /// secrets volume, the CA files to the guest.
    #[serde(default)]
    egress_credentials: Vec<crate::intent::EgressCredentialRef>,
    /// Artifacts to project from the node cache into the slot's staging share
    /// and mount in the guest (warm_artifacts.rs).
    #[serde(default)]
    artifacts: Vec<crate::warm_artifacts::WarmArtifact>,
    /// The checked-out sandbox's spec.termination (its drain on SIGTERM).
    #[serde(default)]
    termination: Option<crate::intent::SandboxTermination>,
    /// Who the workload runs as (and later execs default to).
    #[serde(default)]
    user: Option<crate::intent::WorkloadUser>,
}

/// Default sandbox-exec timeout. The single-shot exec's connection is idle while
/// the workload runs, so this must bound the whole WORKLOAD run, not just the dial;
/// the controller passes the sandbox's spec.timeout when set.
const SANDBOX_EXEC_TIMEOUT_SECS: u64 = 3600;

/// Run a checked-out warm-slot's workload in the guest over vsock (single-shot exec
/// into /newroot) and report the exit code. Mirrors `dispatch_identity_regenerate`:
/// the vsock socket lives next to the CH API socket; the sync client runs on a
/// blocking task so it does not stall the async runtime's other tasks. The
/// action loop itself awaits it, so no other action on this pod is picked up
/// until the workload exits (bounded by timeoutSeconds).
///
/// A NON-ZERO workload exit is a SUCCESSFUL exec (Ok) carrying the code in the detail
/// (status "complete") — the controller maps exit!=0 to a Failed sandbox, exit==0 to
/// Completed, the same as the cold path. Only agent-unreachable / exec-refused is an
/// Err (surfaced as `GuestAgentUnreachable`), never a silent success.
async fn dispatch_sandbox_exec(
    action: &PendingAction,
    api_socket: &Path,
) -> Result<ActionOutcome, String> {
    let args: SandboxExecArgs = if action.args.is_null() {
        SandboxExecArgs::default()
    } else {
        serde_json::from_value(action.args.clone())
            .map_err(|e| format!("parse sandbox-exec args: {}", e))?
    };
    if args.argv.is_empty() {
        return Err("sandbox-exec: empty argv".to_string());
    }
    let run_dir = api_socket
        .parent()
        .unwrap_or_else(|| Path::new("/"))
        .to_path_buf();
    let vsock_socket = run_dir.join("vsock.sock");
    let timeout =
        std::time::Duration::from_secs(args.timeout_seconds.unwrap_or(SANDBOX_EXEC_TIMEOUT_SECS));
    let mut env = args.env;
    if !args.secret_env.is_empty() {
        let ns = std::env::var("POD_NAMESPACE")
            .map_err(|_| "SecretUnavailable: POD_NAMESPACE unset".to_string())?;
        let client = crate::kube_client::create_client()
            .await
            .map_err(|e| format!("SecretUnavailable: kube client: {}", e))?;
        let vars = crate::secrets::resolve(&client, &ns, &args.secret_env)
            .await
            .map_err(|e| format!("SecretUnavailable: {}", e))?;
        log::info!("secret_env_resolved id={} count={}", action.id, vars.len());
        env.extend(vars);
    }
    let mut files = vec![];
    if !args.secret_files.is_empty() {
        // The slot's kernel decides whether its agent can write them; an
        // older agent would run the workload without the files.
        crate::bridge::require("files", "secret files")
            .map_err(|e| format!("KernelUnsupported: {}", e))?;
        let ns = std::env::var("POD_NAMESPACE")
            .map_err(|_| "SecretUnavailable: POD_NAMESPACE unset".to_string())?;
        let client = crate::kube_client::create_client()
            .await
            .map_err(|e| format!("SecretUnavailable: kube client: {}", e))?;
        let resolved = crate::secrets::resolve_files(&client, &ns, &args.secret_files)
            .await
            .map_err(|e| format!("SecretUnavailable: {}", e))?;
        log::info!(
            "secret_files_resolved id={} count={}",
            action.id,
            resolved.len()
        );
        files = resolved
            .into_iter()
            .map(|f| swift_vsock_client::ExecFile {
                path: f.path,
                mode: f.mode,
                data: crate::intent::base64_encode(&f.data),
            })
            .collect();
    }
    let mut mounts = vec![];
    if !args.artifacts.is_empty() {
        // An older agent would ignore the mounts and run without them.
        crate::bridge::require("warm-mounts", "artifacts on a warm slot")
            .map_err(|e| format!("KernelUnsupported: {}", e))?;
        let started = std::time::Instant::now();
        mounts = crate::warm_artifacts::project(
            &args.artifacts,
            Path::new(crate::warm_artifacts::CACHE_DIR),
            Path::new(crate::warm_artifacts::STAGE_DIR),
            &crate::warm_artifacts::MountBinder,
        )?;
        log::info!(
            "warm_artifacts_projected id={} count={} ms={}",
            action.id,
            mounts.len(),
            started.elapsed().as_millis()
        );
    }
    if !args.egress_credentials.is_empty() {
        // A slot's guest got no CA at boot: fresh material now, so two
        // checkouts never share a key. The CA files and bundle copies go
        // through the staging share (an exec request is capped at 64 KiB).
        crate::bridge::require("warm-mounts", "egress credentials on a warm slot")
            .map_err(|e| format!("KernelUnsupported: {}", e))?;
        if let Some(a) = args
            .artifacts
            .iter()
            .find(|a| a.name.starts_with(crate::egress_secrets::STAGE_PREFIX))
        {
            return Err(format!("artifact name {} is reserved", a.name));
        }
        let spec = match crate::egress_secrets::spec_from_env() {
            Some(Ok(s)) => s,
            Some(Err(e)) => return Err(format!("EgressProxyNotReady: {}", e)),
            None => {
                return Err(
                    "EgressProxyNotReady: this slot has no egress secrets volume".to_string(),
                )
            }
        };
        let m = crate::egress_secrets::deliver(&spec, &args.egress_credentials)
            .await
            .map_err(|f| match f {
                crate::egress_secrets::Failure::Secret(e) => format!("SecretUnavailable: {}", e),
                crate::egress_secrets::Failure::Proxy(e) => format!("EgressProxyNotReady: {}", e),
            })?;
        let staged = crate::egress_secrets::stage_warm(
            &spec,
            m.ca_pem(),
            crate::rootfs_read::get(),
            Path::new(crate::warm_artifacts::STAGE_DIR),
        )
        .map_err(|e| format!("EgressProxyNotReady: staging the CA: {}", e))?;
        log::info!(
            "egress_credentials_delivered id={} count={} mounts={}",
            action.id,
            args.egress_credentials.len(),
            staged.len()
        );
        crate::audit::record(
            "credentials",
            "delivered",
            serde_json::json!({
                "checkout": action.id,
                "names": args.egress_credentials.iter().map(|c| c.name.clone()).collect::<Vec<_>>(),
                "hosts": spec.hosts,
                "serials": m.serials(),
            }),
        );
        mounts.extend(staged);
    }
    // An older agent would ignore the identity and run the workload as root.
    let user = crate::intent::WorkloadUser::gate(args.user, crate::bridge::has("run-as-user"))
        .map_err(|e| format!("KernelUnsupported: {}", e))?;
    let mut req = swift_vsock_client::ExecRequest::new(args.argv, env, args.cwd);
    req.files = files;
    req.mounts = mounts;
    // The workload's identity becomes the default for later execs, also when
    // it is root (a slot is used once, but say so).
    req.workload = true;
    if let Some(u) = user {
        req.user = u.user;
        req.no_new_privs = u.no_new_privs;
        req.non_root = u.non_root;
    }
    if let Some(t) = &args.termination {
        crate::shutdown::set_drain(Duration::from_millis(t.drain_ms));
    }
    // Probe the workload while it runs; the guard stops probing when the
    // exec returns (the workload has exited).
    let _probe_guard = match (
        args.probes,
        std::env::var("POD_NAMESPACE").ok(),
        std::env::var("POD_NAME").ok(),
    ) {
        (Some(probes), Some(ns), Some(name)) if !ns.is_empty() && !name.is_empty() => {
            Some(crate::probe::spawn(
                probes,
                ns,
                name,
                action.id.clone(),
                run_dir.join("dnsmasq.leases"),
            ))
        }
        (Some(_), _, _) => {
            log::warn!("sandbox_probes_skipped reason=POD_NAMESPACE_or_POD_NAME_unset");
            None
        }
        _ => None,
    };
    log::info!(
        "dispatch_sandbox_exec id={} socket={}",
        action.id,
        vsock_socket.display()
    );
    // The workload's output goes to its console as it runs when the agent can
    // stream it with its files and mounts (bridge feature workload-stream),
    // else all at once when it exits (console.rs). Either way it is bounded.
    let streamed = crate::bridge::has("workload-stream");
    let console_run_dir = run_dir.clone();
    let result = tokio::task::spawn_blocking(move || {
        let mut out = crate::console::WorkloadLog::open(&console_run_dir);
        let r = if streamed {
            swift_vsock_client::exec_stream(&vsock_socket, &req, timeout, |_, b| out.write(b)).map(
                |end| match end {
                    swift_vsock_client::StreamEnd::Exit(code) => Ok(code),
                    // The guest's text: bounded, it ends up in an annotation.
                    swift_vsock_client::StreamEnd::Refused(msg) => {
                        Err(msg.chars().take(4096).collect::<String>())
                    }
                },
            )
        } else {
            swift_vsock_client::exec(&vsock_socket, &req, timeout).map(|resp| {
                out.write(resp.stdout.as_bytes());
                out.write(resp.stderr.as_bytes());
                if resp.ok {
                    Ok(resp.exit_code.unwrap_or(-1))
                } else {
                    Err(resp.error.unwrap_or_else(|| "unknown".to_string()))
                }
            })
        };
        (r, out.totals())
    })
    .await;
    // The workload is over, however the exec ended: a drain in progress ends.
    crate::shutdown::workload_ended();
    let (result, (kept, dropped)) = result.map_err(|e| format!("sandbox-exec task join: {}", e))?;
    log::info!(
        "workload_console id={} streamed={} bytes={} dropped={}",
        action.id,
        streamed,
        kept,
        dropped
    );
    let code = result
        .map_err(|e| format!("GuestAgentUnreachable: {}", e))?
        .map_err(|e| format!("agent exec error: {}", e))?;
    log::info!("sandbox-exec id={} workload exited {}", action.id, code);
    // detail = the workload exit code (the controller parses it); status "complete".
    Ok(ActionOutcome {
        detail: Some(code.to_string()),
        pause_window_ms: None,
        success_status: Some("complete"),
        suppress_status: false,
    })
}

/// Args parsed from `kubeswift.io/migration-action-args` for the
/// `send` verb. The destination URL is the load-bearing field and
/// is read straight from the args (Phase 2 manual path) — see the
/// `SECURITY-S1` tag in the implementation for the Phase 3 hand-off.
#[derive(Debug, serde::Deserialize)]
struct MigrationSendArgs {
    /// Destination URL in CH's syntax: `tcp:<host>:<port>` or
    /// `unix:<path>`. Phase 2 reads this from operator-set pod
    /// annotations; Phase 3 will read from the SwiftMigration CR
    /// directly to mitigate S1 (annotation-trust-boundary).
    target_url: String,
    /// Override for the per-call HTTP timeout in seconds. Migration
    /// can take tens of seconds for typical workloads (Phase 2 spike
    /// Q2 — LOW dirty-rate ~19 s, HIGH dirty-rate ~37 s for 1 GiB
    /// guest). The controller (Phase 3) will derive this from VM
    /// memory size; Phase 2 defaults to DEFAULT_ACTION_TIMEOUT_SECS.
    #[serde(default)]
    timeout_seconds: Option<u64>,
    /// Phase 3b PR 1: guest RAM in MiB, used to compute the
    /// `migration-progress-estimate` annotation heuristic per
    /// design doc §5.4. When absent, swiftletd skips the
    /// progress-estimate emission entirely — best-effort posture.
    /// The Phase 3b PR 2 controller integration will always set
    /// this from `SwiftGuest.spec.resources.memory`; PR 1 manual-
    /// demo callers set it directly in the action-args annotation.
    #[serde(default)]
    guest_ram_mib: Option<u32>,
    /// Cloud Hypervisor `downtime_ms` target for vm.send-migration
    /// (CH >= v52). CH iterates pre-copy until the estimated final
    /// stop-and-copy fits under this vCPU-pause budget, then commits
    /// (classical convergence, superseding v51.1's hardcoded 5-iter
    /// cap). When absent, swiftletd omits it from the send body and CH
    /// keeps its native behaviour. Set by the controller from
    /// SwiftMigration.spec.downtimeTarget.
    #[serde(default)]
    downtime_ms: Option<u64>,
    /// Cloud Hypervisor `connections` count for vm.send-migration
    /// (CH >= v52): parallel TCP connections for the memory stream.
    /// Absent -> single connection. Set by the controller from
    /// SwiftMigration.spec.parallelConnections (only when >= 2).
    #[serde(default)]
    connections: Option<u32>,
}

/// Args parsed from `kubeswift.io/migration-action-args` for the
/// `receive` verb.
#[derive(Debug, serde::Deserialize)]
struct MigrationReceiveArgs {
    /// Receive URL CH binds the listener on. Typically
    /// `tcp:0.0.0.0:<port>`. Same Phase 2 / Phase 3 hand-off as
    /// `MigrationSendArgs.target_url`.
    listen_url: String,
    /// Override for the per-call HTTP timeout in seconds.
    #[serde(default)]
    timeout_seconds: Option<u64>,
    /// Phase 3a D3: guest IP to propagate onto the dst pod's
    /// `kubeswift.io/guest-ip` annotation post-resume. Live migration
    /// preserves the guest's network state byte-for-byte (Phase 2
    /// spike Q1e: virtio-net device state, MAC, queue config); the
    /// guest does NOT re-DHCP on resume, so the dst pod cannot
    /// re-discover the IP locally. The controller reads the src
    /// pod's existing `kubeswift.io/guest-ip` annotation and forwards
    /// it here.
    ///
    // SECURITY-S1: guest_ip is read from operator-set pod annotation
    // args (Phase 2 manual path; Phase 3a controller-mediated). Phase
    // 3b moves operator-controlled inputs to the SwiftMigration CR
    // and removes the annotation read; this // SECURITY-S1 marker
    // makes the read site greppable for the Phase 3b sweep.
    #[serde(default)]
    guest_ip: Option<String>,
}

/// Source-side migration handler. Invokes `vm.send-migration` against
/// the local CH and returns the outcome.
///
/// Blocking semantics: the underlying `send_migration` call blocks for
/// the entire pre-copy + stop-and-copy duration (tens of seconds for
/// typical workloads). The action loop's tokio runtime is
/// `current_thread`, so this dispatch effectively serializes the loop
/// during the migration. Cancel cannot fire on the SOURCE side
/// (cancel is destination-kill per F2). Future versions may run this
/// on a worker thread for symmetry with receive; for Phase 2 the
/// current-thread block is acceptable on the source.
/// Drop-guarded handle for the progress-estimate emitter thread.
/// Stores `true` into the shared cancel flag on drop so the emitter
/// exits at its next ~5s tick. The std::thread is intentionally
/// not joined — emission is best-effort and the thread cleanly
/// exits once its tokio runtime block_on returns; we don't gate
/// dispatch return on cleanup.
///
/// Set on drop covers both the happy path (`client.send_migration`
/// returns, the guard goes out of scope) AND async cancellation
/// (the dispatch_migration_send future is dropped mid-flight, the
/// guard's destructor still runs).
struct ProgressEmitterGuard {
    cancel: Arc<AtomicBool>,
}
impl Drop for ProgressEmitterGuard {
    fn drop(&mut self) {
        self.cancel.store(true, Ordering::SeqCst);
    }
}

/// Spawn the progress-estimate emitter per Phase 3b design doc §5.4.
///
/// Implementation notes:
///
/// - **Dedicated std::thread, not tokio::spawn.** The send's dispatch runs
///   on a `current_thread` runtime of its own (`Dispatch::start`), and
///   `client.send_migration` is a sync HTTP call that blocks that thread
///   for tens of seconds. A `tokio::spawn`'d task would not get scheduled
///   until send_migration returns, defeating the point of progress
///   emission. Mirrors the
///   lease poller's std::thread + own-runtime pattern at
///   [`crate::lease`].
/// - **Best-effort.** If `guest_ram_mib` is absent, env vars
///   POD_NAMESPACE / POD_NAME are unset, or the kube client can't be
///   created, the emitter logs at debug and exits cleanly. Annotation
///   patch failures during the loop are also debug-level; we do NOT
///   abort the send call on emitter problems.
/// - **Cancellation.** The returned guard's Drop impl stores `true`
///   into the cancel flag. The thread observes the flag at its next
///   tick (worst-case ~5s after dispatch return). The thread is not
///   joined.
/// - **Why not also publish to the CRD status field?** Per design
///   §5.4: the transient nature of progress data (changes every 5s,
///   valid for ~30-100s) doesn't match status semantics; persisting
///   it across post-completion reconciles would be misleading.
///   swiftctl reads the annotation directly.
fn spawn_progress_emitter(action_id: String, guest_ram_mib: Option<u32>) -> ProgressEmitterGuard {
    let cancel = Arc::new(AtomicBool::new(false));
    let cancel_for_thread = cancel.clone();
    std::thread::spawn(move || {
        let Some(ram_mib) = guest_ram_mib else {
            log::debug!(
                "progress_estimate_disabled id={} reason=guest_ram_mib_absent",
                action_id
            );
            return;
        };
        let (namespace, pod_name) = match (
            std::env::var("POD_NAMESPACE").ok(),
            std::env::var("POD_NAME").ok(),
        ) {
            (Some(ns), Some(name)) if !ns.is_empty() && !name.is_empty() => (ns, name),
            _ => {
                log::debug!(
                    "progress_estimate_disabled id={} reason=POD_NAMESPACE_or_POD_NAME_unset",
                    action_id
                );
                return;
            }
        };
        let rt = match tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
        {
            Ok(r) => r,
            Err(e) => {
                log::debug!(
                    "progress_estimate_runtime_failed id={} err={}",
                    action_id,
                    e
                );
                return;
            }
        };
        rt.block_on(async move {
            let client = match crate::kube_client::create_client().await {
                Ok(c) => c,
                Err(e) => {
                    log::debug!(
                        "progress_estimate_kube_client_unavailable id={} err={}",
                        action_id,
                        e
                    );
                    return;
                }
            };
            let api: Api<k8s_openapi::api::core::v1::Pod> = Api::namespaced(client, &namespace);
            let started = std::time::Instant::now();
            let expected_s = (ram_mib as f64) / PROGRESS_BASELINE_MBPS;
            let mut ticker = tokio::time::interval(Duration::from_secs(5));
            // First tick fires immediately; skip it so the first
            // emission lands ~5s into the send call. Operators
            // reading the annotation right at dispatch entry would
            // otherwise see 0% which is uninformative noise.
            ticker.tick().await;
            loop {
                ticker.tick().await;
                if cancel_for_thread.load(Ordering::SeqCst) {
                    log::debug!("progress_estimate_cancelled id={}", action_id);
                    return;
                }
                let elapsed_s = started.elapsed().as_secs_f64();
                let pct = compute_progress_estimate(elapsed_s, expected_s);
                let mut annotations = BTreeMap::new();
                annotations.insert(MIGRATION_PROGRESS_ESTIMATE_KEY.to_string(), pct.to_string());
                annotations.insert(
                    MIGRATION_PROGRESS_ESTIMATE_ID_KEY.to_string(),
                    action_id.clone(),
                );
                let patch = json!({"metadata": {"annotations": annotations}});
                let pp = PatchParams::default();
                match api.patch(&pod_name, &pp, &Patch::Merge(&patch)).await {
                    Ok(_) => log::debug!("progress_estimate_patched id={} pct={}", action_id, pct),
                    Err(e) => log::debug!(
                        "progress_estimate_patch_failed id={} pct={} err={}",
                        action_id,
                        pct,
                        e
                    ),
                }
            }
        });
    });
    ProgressEmitterGuard { cancel }
}

async fn dispatch_migration_send(
    action: &PendingAction,
    api_socket: &Path,
) -> Result<ActionOutcome, String> {
    // In progress until this returns, for a source cancel (migevents.rs).
    let in_progress = crate::migevents::SendInProgress::requesting();
    // SECURITY-S1: target_url is read from the operator-writable pod
    // annotation args. Phase 3c PR 4 mitigates the annotation-trust-boundary
    // issue under mTLS by validating the URL is loopback below (a tampered
    // remote URL is rejected, not dialed) rather than reading from the
    // SwiftMigration CR — under the sidecar architecture the URL is always
    // the local stunnel proxy, so loopback-validation is the equivalent and
    // simpler mitigation.
    let args: MigrationSendArgs = serde_json::from_value(action.args.clone())
        .map_err(|e| format!("parse migration_send args: {}", e))?;

    // S1 (secured mode): the target_url comes from the operator-writable
    // action-args annotation. Under mTLS it MUST be the local stunnel proxy
    // (loopback); refuse a non-loopback target so a tampered annotation
    // cannot redirect the plaintext CH stream to an attacker endpoint. The
    // "secured migration:" detail is NOT a connection_refused token, so the
    // controller does not retry it (it is a real rejection, not a sidecar-
    // not-ready race).
    let checked = if secured_migration_mode() {
        validate_loopback_url(&args.target_url)
    } else {
        validate_plaintext_url(&args.target_url)
    };
    if let Err(e) = checked {
        return Err(format!("send_migration: {}", e));
    }

    log::info!(
        "dispatch_migration_send id={} target={}",
        action.id,
        args.target_url
    );

    let timeout =
        std::time::Duration::from_secs(args.timeout_seconds.unwrap_or(DEFAULT_ACTION_TIMEOUT_SECS));
    let client = swift_ch_client::ApiClient::new(api_socket).with_timeout(timeout);

    // Detect the local CH's blocking semantics up-front — before the VM
    // starts migrating, so `vmm.ping` is unambiguous. CH >= v53 made
    // `send-migration` NON-BLOCKING (#8021): the call returns 204 the
    // instant CH accepts the migration while pre-copy/stop-and-copy run on
    // a background thread. CH <= v52 blocks the call until the source has
    // exited. This decides how completion is detected below. The probe is
    // retried briefly: a wrong guess on v53 reports a migration still running
    // in the background as failed. If it still cannot tell, fall back to the
    // historic (blocking) assumption — no worse than the pre-v53 behaviour,
    // and the non-blocking path must not be taken on a v52 CH, whose exit
    // ordering it would break.
    let ch_major = probe_ch_major(&client);
    let non_blocking = match ch_major {
        Some(major) => major >= 53,
        None => {
            log::warn!(
                "dispatch_migration_send id={} could not determine the Cloud Hypervisor version; assuming a blocking (<= v52) send",
                action.id
            );
            false
        }
    };

    // Phase 3b PR 1 Commit D — spawn the progress-estimate emitter BEFORE
    // the send_migration call. Drop guard ensures the emitter is signaled
    // to exit on any return path (success, error, async cancellation).
    let _progress = spawn_progress_emitter(action.id.clone(), args.guest_ram_mib);

    // The event stream's position before the request: everything this send
    // emits comes after it (migevents::wait_send).
    let events = crate::migevents::stream();
    let cursor = events.map(|s| s.cursor());
    let started = std::time::Instant::now();
    if let Err(e) = client.send_migration(&args.target_url, args.downtime_ms, args.connections) {
        return Err(format!(
            "send_migration: {}",
            sanitize_ch_error(&format!("{:?}", e))
        ));
    }
    in_progress.accepted();
    let mut evidence = None;

    // Completion detection (W1 completion-gate, load-bearing item C).
    // `send_migration` returning Ok is necessary but not sufficient — the
    // source CH must actually have exited (Q1c). HOW that is confirmed
    // depends on the blocking semantics detected above:
    //
    //   * CH <= v52 (blocking): the call already returned only after the
    //     source exited, so a single `vm_info` probe is authoritative —
    //     ConnectionRefused ⇒ gone (success); Running ⇒ the historic W1
    //     violation. This branch is byte-identical to the pre-v53 code.
    //   * CH >= v53 (non-blocking): the call returned while the migration
    //     is still in flight, so POLL `vm.info` until a terminal edge
    //     (source gone ⇒ complete; still Running past the deadline ⇒
    //     failed — v53 auto-resumes the source guest, so no `vm.resume` is
    //     needed). `receive-migration` stays blocking on v53, so the
    //     destination handler (`dispatch_migration_receive`) is unchanged.
    let terminal = if non_blocking {
        // On v53 `send_migration` has returned 204: CH has ACCEPTED the
        // migration and now runs it on a background thread. From here a
        // clean CH exit == migration completed — and at completion the
        // source CH (and this launcher process) EXITS. main.rs's CH-exit
        // observer writes the terminal `migration-status: complete` iff the
        // W22 flag is set (migration_send_completed_clean()), then waits
        // (W23) for the action loop's own `complete` write before exiting.
        // So the flag MUST be set BEFORE CH exits. On the blocking v52 path
        // the send call returned only after the source exited, so setting
        // the flag in the success match below was in time; on v53 the exit
        // races the poll loop that would set it there — the cluster
        // walkthrough hit exactly this: the src pod exited with
        // migration-status stuck at "sending" and the controller stalled.
        // Set it NOW, at accept time; the poll below only has to catch the
        // FAILURE case, where CH does NOT exit and the guest auto-resumes.
        MIGRATION_SEND_COMPLETED.store(true, Ordering::SeqCst);
        let deadline = started + timeout;
        // The deadline used to be the only way a failed transfer ended the
        // wait: after a cancel, 600 s with this action slot busy. Watch the
        // transfer's connection too (crate::migconn) -- with Cloud
        // Hypervisor's events, only once they turn out to be unavailable.
        let accepted_at = std::time::Instant::now();
        let mut watch = crate::migconn::parse_target(&args.target_url)
            .map(|target| crate::migconn::Watch::new(target, accepted_at));
        let mut watch_sample = |now: std::time::Instant, running: bool| {
            let w = watch.as_mut()?;
            w.sample(now, running, crate::migconn::connected_to(w.target))
        };
        let outcome = match (events, cursor) {
            (Some(stream), Some(cursor)) => {
                let info = swift_ch_client::ApiClient::new(api_socket)
                    .with_timeout(Duration::from_secs(5));
                let w = crate::migevents::wait_send(
                    stream,
                    cursor,
                    deadline,
                    &crate::migevents::Timing::default(),
                    || info.vm_info(),
                    &mut watch_sample,
                    // Cloud Hypervisor >= v54 can stop the migration, so a
                    // deadline ends it rather than abandoning it running.
                    || {
                        ch_major.is_some_and(|m| m >= 54)
                            && matches!(
                                crate::migevents::cancel_send(|| info.cancel_migration()),
                                Ok(crate::migevents::CancelResult::Requested)
                            )
                    },
                    // A cancel this launcher delivered, confirmed without
                    // events: no migration is in progress any more.
                    || {
                        crate::migevents::cancel_delivered()
                            && matches!(
                                info.cancel_migration(),
                                Ok(swift_ch_client::CancelMigration::NotActive)
                            )
                    },
                );
                log::info!(
                    "migration_send_wait id={} evidence={} iterations={} vm_info_calls={}",
                    action.id,
                    w.evidence.as_str(),
                    w.iterations,
                    w.info_calls
                );
                evidence = Some(w.evidence);
                w.outcome
            }
            _ => client.wait_for_send_migration_terminal_until(
                deadline,
                MIGRATION_SEND_POLL_INTERVAL,
                |sample| {
                    let running = matches!(sample, Ok(info) if info.state == "Running");
                    watch_sample(std::time::Instant::now(), running)
                },
            ),
        };
        if matches!(outcome, swift_ch_client::SendMigrationOutcome::Failed(_)) {
            // Migration did not complete — the source guest is still Running
            // (v53 auto-resumed it) and CH did NOT exit, so main.rs's
            // observer never fires. Undo the optimistic flag so any later
            // unrelated CH exit is reported as VmStopped rather than
            // silently suppressed as a migration success.
            MIGRATION_SEND_COMPLETED.store(false, Ordering::SeqCst);
        }
        outcome
    } else {
        match client.vm_info() {
            Err(_) => swift_ch_client::SendMigrationOutcome::Completed,
            Ok(info) => swift_ch_client::SendMigrationOutcome::Failed(format!(
                "w1_violation: send_migration returned 0 but CH state={}",
                info.state
            )),
        }
    };

    match terminal {
        swift_ch_client::SendMigrationOutcome::Completed => {
            let elapsed_ms = started.elapsed().as_millis().min(u64::MAX as u128) as u64;
            // W22: mark migration-send as cleanly completed so main.rs's
            // post-launch path suppresses the VmStopped write that would
            // race the dst-side W16 GuestRunning=True write. Set BEFORE
            // logging so any future observer sees a consistent state.
            MIGRATION_SEND_COMPLETED.store(true, Ordering::SeqCst);
            log::info!(
                "dispatch_migration_send_complete id={} elapsed_ms={} non_blocking={} w22_send_completed_flag=set",
                action.id,
                elapsed_ms,
                non_blocking
            );
            let detail = match evidence {
                Some(e) => format!(
                    "sent to {} ({}ms, evidence={})",
                    args.target_url,
                    elapsed_ms,
                    e.as_str()
                ),
                None => format!("sent to {} ({}ms)", args.target_url, elapsed_ms),
            };
            Ok(ActionOutcome {
                detail: Some(detail),
                pause_window_ms: Some(elapsed_ms),
                // Source-side migration success verb per design §3.1:
                // "complete" (CH gone, guest now running on destination).
                success_status: Some("complete"),
                suppress_status: false,
            })
        }
        swift_ch_client::SendMigrationOutcome::Failed(detail) => {
            log::warn!(
                "migration_send_failed id={} non_blocking={} detail={}",
                action.id,
                non_blocking,
                detail
            );
            Err(detail)
        }
    }
}

/// Destination-side migration handler. Invokes `vm.receive-migration`
/// against the local empty CH and returns the outcome.
///
/// Blocking semantics: blocks until source connects + transfers state,
/// or until CH's TCP retransmit timeout (~3-5 s of network silence —
/// F4 finding). The action loop's current-thread runtime cannot
/// process the cancel verb while this handler is in flight; cancel's
/// dst-kill primitive (PR-C) will need to bypass the action loop
/// (e.g., a sibling thread that watches a separate cancel annotation
/// and SIGKILLs CH directly). Phase 2 PR-B does NOT implement cancel.
async fn dispatch_migration_receive(
    action: &PendingAction,
    api_socket: &Path,
) -> Result<ActionOutcome, String> {
    // SECURITY-S1: listen_url is read from the operator-writable pod
    // annotation args. Phase 3c PR 4 validates it is loopback below under
    // secured mode (same mitigation as the send path).
    let args: MigrationReceiveArgs = serde_json::from_value(action.args.clone())
        .map_err(|e| format!("parse migration_receive args: {}", e))?;

    // S1 (secured mode): same as the send path — the listen_url must bind a
    // loopback address (CH receives behind the local stunnel server);
    // refuse anything else so a tampered annotation cannot make CH accept a
    // cleartext connection over the pod network.
    if secured_migration_mode() {
        if let Err(e) = validate_loopback_url(&args.listen_url) {
            return Err(format!("receive_migration: {}", e));
        }
    }

    log::info!(
        "dispatch_migration_receive id={} listen={}",
        action.id,
        args.listen_url
    );

    let timeout =
        std::time::Duration::from_secs(args.timeout_seconds.unwrap_or(DEFAULT_ACTION_TIMEOUT_SECS));
    let client = swift_ch_client::ApiClient::new(api_socket).with_timeout(timeout);

    // Hot-plugged volumes: their device nodes must exist before the VM, whose
    // config opens them by path, arrives.
    match tokio::task::spawn_blocking(crate::hotplug::prepare_receive).await {
        Ok(Ok(0)) => {}
        Ok(Ok(n)) => log::info!(
            "migration_receive_hotplug_ready id={} volumes={}",
            action.id,
            n
        ),
        Ok(Err(e)) => return Err(format!("receive_migration: {}", e)),
        Err(e) => return Err(format!("receive_migration: hot-plugged volumes: {}", e)),
    }

    let started = std::time::Instant::now();
    if let Err(e) = client.receive_migration(&args.listen_url) {
        return Err(format!(
            "receive_migration: {}",
            sanitize_ch_error(&format!("{:?}", e))
        ));
    }

    // W1 completion-gate (load-bearing item C, walkthrough W1).
    // `receive_migration` exit=0 is necessary but not sufficient;
    // the destination CH must actually be Running (Q1c — auto-resume
    // on receive completion). Probe vm_info; require state=Running.
    match client.vm_info() {
        Ok(info) if info.state == "Running" => {
            let elapsed_ms = started.elapsed().as_millis().min(u64::MAX as u128) as u64;
            log::info!(
                "dispatch_migration_receive_complete id={} state=Running elapsed_ms={}",
                action.id,
                elapsed_ms
            );
            // Phase 3a D3: propagate guest IP to dst pod annotation.
            // Best-effort; failure is non-fatal — the migration itself
            // succeeded and the controller has a fallback path
            // (post-Resuming reconcile reads src pod's guest-ip if
            // dst's is absent).
            if let Some(ip) = &args.guest_ip {
                propagate_guest_ip_annotation(ip).await;
            }
            // This pod is the guest's launcher from cutover on, and the
            // source of its next migration: say what it supports. A receiver
            // reports no runtime at start (it has no VM then), so this is
            // the first time it can.
            propagate_launcher_runtime(&client).await;
            // W16: flip SwiftGuest's GuestRunning condition to True on
            // the destination side. Without this, the controller's
            // Resuming-live handler waits indefinitely for a signal
            // that never arrives (the src-side swiftletd wrote
            // GuestRunning=False/VmStopped at cutover step 1 when its
            // CH exited; receiver-mode swiftletd never overwrites it
            // because main.rs's on_socket_ready callback is skipped in
            // receiver mode and the launcher's post-launch report path
            // only fires when CH exits). Best-effort with the same
            // posture as D3 — if the patch fails, the controller's
            // spec.timeout is the floor.
            //
            // Reads the SwiftGuest name from the dst pod's
            // swift.kubeswift.io/guest label (LabelGuestName from
            // dst_pod.go); the SwiftGuest is named guest.Name throughout
            // its lifetime (canonical pod is dst post-cutover, but the
            // SwiftGuest CR's name is invariant).
            report_guest_running_post_receive().await;
            Ok(ActionOutcome {
                detail: Some(format!(
                    "received on {} ({}ms)",
                    args.listen_url, elapsed_ms
                )),
                pause_window_ms: Some(elapsed_ms),
                // Destination-side migration success verb per design §3.1:
                // "running" (CH state=Running with the migrated guest).
                success_status: Some("running"),
                suppress_status: false,
            })
        }
        Ok(info) => {
            log::warn!(
                "migration_receive_w1_violation id={} state={}",
                action.id,
                info.state
            );
            Err(format!(
                "w1_violation: receive_migration returned 0 but CH state={}",
                info.state
            ))
        }
        Err(e) => {
            log::warn!(
                "migration_receive_vm_info_failed id={} err={:?}",
                action.id,
                e
            );
            Err(format!(
                "w1_violation: receive_migration returned 0 but vm_info: {}",
                sanitize_ch_error(&format!("{:?}", e))
            ))
        }
    }
}

/// Destination-side cancel handler — Phase 3a D1.
///
/// Cancel primitive on the destination is **SIGKILL the receiver CH**.
/// Cloud Hypervisor v51.1 has no `vm.cancel-migration` API (Phase 2
/// spike F4 + direct audit of `swift-ch-client::methods`). Closing the
/// dst CH process is what unwinds the in-flight `vm.send-migration`
/// HTTP call on the source side: the TCP stream closes, src CH errors
/// out, src swiftletd writes terminal `migration-status: failed`.
///
/// Mechanism:
///
/// 1. Read CH PID from `<runtime_dir>/ch.pid` (written by
///    `launch::run_ch_receive` immediately after spawn).
/// 2. Defense-in-depth: confirm `/proc/<pid>/exe` resolves to a
///    `cloud-hypervisor` binary. Guards against PID reuse if the
///    receiver CH already exited and the kernel reassigned the PID
///    to an unrelated process.
/// 3. `kill(pid, SIGKILL)`. Synchronous; `EAGAIN`/`ESRCH`/`EPERM`
///    surface as a cancel failure.
/// 4. Return `Err("cancelled")` so the action loop's natural Err
///    branch writes `migration-status: failed` with the cancel
///    action-id and detail `"cancelled"` (the controller's match
///    string per design §2.3 and §4.1).
///
/// The write-once race between this handler's failed-write and D2's
/// watchdog-on-CH-exit failed-write is resolved by D2's
/// already-terminal guard (D2's responsibility, not D1's). D1 just
/// kills + returns Err.
///
/// Cancel is **one-shot per migration**: re-firing the same cancel
/// action-id is idempotent (action loop's `last_completed_id` gate);
/// re-firing with a new cancel action-id while the receiver CH is
/// already gone returns `Err("cancel kill failed: ESRCH")` which the
/// controller treats the same as a successful cancel (the migration
/// is already in a terminal state).
async fn dispatch_migration_cancel(
    action: &PendingAction,
    api_socket: &Path,
) -> Result<ActionOutcome, String> {
    log::info!("dispatch_migration_cancel id={}", action.id);

    // Never kill a destination that has finished receiving. Once the receive
    // completes, this VM is the only running copy of the guest: the source's
    // Cloud Hypervisor exits after a successful send. The controller writes a
    // cancel only before the commit point, but the receive can complete
    // between that write and this dispatch, and the controller then ignores
    // the cancel and completes the migration. Killing here would destroy the
    // guest it is about to cut over to. A Running VM means the receive is
    // done; anything else (no VM yet, mid-receive, or an API that does not
    // answer because it is busy receiving) is still cancellable.
    let probe = swift_ch_client::ApiClient::new(api_socket).with_timeout(CANCEL_PROBE_TIMEOUT);
    if let Ok(info) = probe.vm_info() {
        if info.state == "Running" {
            log::warn!(
                "dispatch_migration_cancel_refused id={} reason=destination_running",
                action.id
            );
            return Ok(ActionOutcome {
                detail: Some(
                    "cancel refused: the destination guest is already running (the migration completed)"
                        .to_string(),
                ),
                pause_window_ms: None,
                success_status: None,
                suppress_status: true,
            });
        }
    }

    // ch.pid lives next to ch.sock in <runtime_dir>.
    let pid_path = api_socket
        .parent()
        .map(|p| p.join("ch.pid"))
        .ok_or_else(|| "cancel kill failed: api_socket has no parent dir".to_string())?;

    let pid = read_ch_pid(&pid_path).map_err(|e| format!("cancel kill failed: {}", e))?;

    if let Err(e) = verify_pid_is_cloud_hypervisor(pid) {
        // PID reuse, /proc unreadable, or CH already gone. Treat as
        // cancel failure; operator can fall back to kubectl delete pod.
        return Err(format!("cancel kill failed: {}", e));
    }

    sigkill(pid).map_err(|e| format!("cancel kill failed: {}", e))?;

    log::info!(
        "dispatch_migration_cancel_killed id={} pid={}",
        action.id,
        pid
    );
    // Err triggers write_migration_status(Failed, detail="cancelled")
    // via handle_namespace's existing Err path.
    Err(CANCELLED.to_string())
}

/// Source-side cancel: `vm.cancel-migration` on this launcher's send (see
/// [`crate::migevents::cancel_send`]). Runs beside the send it cancels, in the
/// cancel slot; with no send in progress it reports `not-active` without
/// asking Cloud Hypervisor.
fn dispatch_migration_cancel_send(
    action: &PendingAction,
    api_socket: &Path,
) -> Result<ActionOutcome, String> {
    log::info!("dispatch_migration_cancel_send id={}", action.id);
    let client = swift_ch_client::ApiClient::new(api_socket).with_timeout(Duration::from_secs(5));
    let result = crate::migevents::cancel_send(|| client.cancel_migration())?;
    Ok(ActionOutcome {
        detail: Some(match result {
            crate::migevents::CancelResult::Requested => {
                "Cloud Hypervisor accepted the cancel; the send reports how the migration ended"
                    .to_string()
            }
            crate::migevents::CancelResult::NotActive => {
                "no migration is in progress on the source".to_string()
            }
        }),
        pause_window_ms: None,
        success_status: Some(result.as_str()),
        suppress_status: false,
    })
}

/// The error a migration cancel returns once it has killed the destination:
/// written as the `failed` status detail the controller matches for its
/// cancel acknowledgement.
pub const CANCELLED: &str = "cancelled";

/// How long a cancel waits for the destination's VM state before acting. A
/// Cloud Hypervisor busy receiving may not answer; that is treated as
/// cancellable, so this bounds how long a cancel is delayed by the probe.
const CANCEL_PROBE_TIMEOUT: Duration = Duration::from_secs(3);

/// Read CH's PID from `<runtime_dir>/ch.pid`. Used by the cancel
/// handler. Returned errors are user-facing strings (no source-error
/// chain leaked).
fn read_ch_pid(path: &Path) -> Result<i32, String> {
    let raw =
        std::fs::read_to_string(path).map_err(|e| format!("read {}: {}", path.display(), e))?;
    raw.trim()
        .parse::<i32>()
        .map_err(|e| format!("parse pid from {}: {}", path.display(), e))
}

/// Defense-in-depth: confirm the PID at `pid_path` is actually a
/// `cloud-hypervisor` process via `readlink /proc/<pid>/exe` +
/// basename match. Linux kernel may reuse PIDs; catching reuse here
/// prevents an errant SIGKILL of an unrelated process if the
/// receiver CH already exited.
///
/// `comm` (15-char truncation) is NOT used: "cloud-hypervisor" is 16
/// chars and currently fits; a future rename or wrapper script would
/// silently bypass a comm-based check. `/proc/<pid>/exe` symlink
/// derefs to the real binary path inside the launcher pod's mount
/// namespace, which is reliable here.
fn verify_pid_is_cloud_hypervisor(pid: i32) -> Result<(), String> {
    let exe_link = format!("/proc/{}/exe", pid);
    let target =
        std::fs::read_link(&exe_link).map_err(|e| format!("readlink {}: {}", exe_link, e))?;
    let basename = target
        .file_name()
        .and_then(|s| s.to_str())
        .ok_or_else(|| format!("exe target has no basename: {}", target.display()))?;
    if basename != "cloud-hypervisor" {
        return Err(format!(
            "pid {} exe={} (expected cloud-hypervisor); refusing to SIGKILL",
            pid, basename
        ));
    }
    Ok(())
}

/// Send SIGKILL to `pid`. Wraps `libc::kill` with a Rust-friendly
/// error string. Synchronous; the kernel does not block on signal
/// delivery (the target may take additional time to actually exit
/// and be reaped, but that is the receiver-mode supervisor's
/// concern, not the cancel handler's).
fn sigkill(pid: i32) -> Result<(), String> {
    // SAFETY: libc::kill is FFI; pid_t == i32 on Linux. SIGKILL
    // (signal 9) is well-defined. Return value 0 = success;
    // -1 = error with errno.
    let rc = unsafe { libc::kill(pid, libc::SIGKILL) };
    if rc == 0 {
        Ok(())
    } else {
        let err = std::io::Error::last_os_error();
        Err(format!("kill({}, SIGKILL): {}", pid, err))
    }
}

/// Phase 3a D3: write
/// the migrated guest's IP to the dst pod's `kubeswift.io/guest-ip`
/// annotation post-resume. Reuses the same annotation key Phase 1's
/// first-boot lease discovery uses (`lease::ANNOTATION_GUEST_IP`).
///
/// Best-effort: any kube-rs failure is logged at WARN and ignored.
/// The migration itself has succeeded by the time we get here (W1
/// gate cleared); IP propagation is informational. The controller's
/// Resuming-phase reconcile observes this annotation and reflects
/// the value into `SwiftMigration.status.targetIP` for operator
/// visibility (PR 1 controller integration).
///
/// Reads `POD_NAMESPACE` / `POD_NAME` from the env (set by the pod
/// spec via downward API, same as `main::report_running`'s env
/// reads). If either is absent, the propagation is skipped — same
/// best-effort posture.
async fn propagate_guest_ip_annotation(ip: &str) {
    let (namespace, pod_name) = match (
        std::env::var("POD_NAMESPACE").ok(),
        std::env::var("POD_NAME").ok(),
    ) {
        (Some(ns), Some(name)) if !ns.is_empty() && !name.is_empty() => (ns, name),
        _ => {
            log::warn!("d3_guest_ip_propagation_skipped reason=POD_NAMESPACE_or_POD_NAME_unset");
            return;
        }
    };
    let client = match crate::kube_client::create_client().await {
        Ok(c) => c,
        Err(e) => {
            log::warn!("d3_kube_client_unavailable: {}", e);
            return;
        }
    };
    let api: Api<k8s_openapi::api::core::v1::Pod> = Api::namespaced(client, &namespace);
    let mut annotations = BTreeMap::new();
    annotations.insert(
        crate::lease::ANNOTATION_GUEST_IP.to_string(),
        ip.to_string(),
    );
    let patch = json!({"metadata": {"annotations": annotations}});
    let pp = PatchParams::default();
    match api.patch(&pod_name, &pp, &Patch::Merge(&patch)).await {
        Ok(_) => log::info!("d3_guest_ip_propagated ip={}", ip),
        Err(e) => log::warn!("d3_guest_ip_patch_failed: {}", e),
    }
}

/// The annotations a migration destination writes on its pod after a
/// receive: its launcher features (report::launcher_features) and, when
/// known, its Cloud Hypervisor version (report::HYPERVISOR_VERSION_ANNOTATION).
/// A receiver skips the socket-ready report that writes both on a normal boot.
fn post_receive_annotations(
    version: Option<&swift_ch_client::VmmVersion>,
) -> BTreeMap<&'static str, String> {
    let major = version
        .and_then(|v| v.major_minor())
        .map(|(major, _)| major);
    let mut annotations = BTreeMap::new();
    annotations.insert(
        crate::report::LAUNCHER_FEATURES_ANNOTATION,
        crate::report::launcher_features(major),
    );
    if let Some(v) = version.filter(|v| !v.build_version.is_empty()) {
        annotations.insert(
            crate::report::HYPERVISOR_VERSION_ANNOTATION,
            v.build_version.clone(),
        );
    }
    annotations
}

/// Write this launcher's features and Cloud Hypervisor version on its pod
/// after a receive. Best-effort: without the features the next migration uses
/// the destination-kill cancel, as for any older launcher; without the version
/// a snapshot of the migrated guest records none.
async fn propagate_launcher_runtime(ch: &swift_ch_client::ApiClient) {
    let annotations = post_receive_annotations(probe_ch_version(ch).as_ref());
    let (namespace, pod_name) = match (
        std::env::var("POD_NAMESPACE").ok(),
        std::env::var("POD_NAME").ok(),
    ) {
        (Some(ns), Some(name)) if !ns.is_empty() && !name.is_empty() => (ns, name),
        _ => return,
    };
    let client = match crate::kube_client::create_client().await {
        Ok(c) => c,
        Err(e) => {
            log::warn!("launcher_features_kube_client_unavailable: {}", e);
            return;
        }
    };
    let api: Api<k8s_openapi::api::core::v1::Pod> = Api::namespaced(client, &namespace);
    let patch = json!({"metadata": {"annotations": &annotations}});
    match api
        .patch(&pod_name, &PatchParams::default(), &Patch::Merge(&patch))
        .await
    {
        Ok(_) => log::info!("launcher_runtime_reported annotations={:?}", annotations),
        Err(e) => log::warn!("launcher_features_patch_failed: {}", e),
    }
}

/// W16: post-receive SwiftGuest GuestRunning condition flip on dst.
///
/// In receiver mode, main.rs skips the on_socket_ready callback (CH
/// has no VM at socket-ready time; reporting "guest running" before
/// receive_migration completes would be a lie). The post-launch
/// report path in main.rs only fires when CH exits — which on a
/// successful migration only happens when the guest itself shuts
/// down, not at receive-completion time.
///
/// This helper closes the gap. Called from
/// `dispatch_migration_receive`'s success branch, after the W1 gate
/// confirmed CH state=Running with the migrated guest. It:
///
///   1. Reads `POD_NAMESPACE` / `POD_NAME` from env (downward API).
///   2. Fetches the dst pod and reads `swift.kubeswift.io/guest`
///      label to get the SwiftGuest's name (the canonical-pod name
///      changed at cutover step 1, but the SwiftGuest CR name is
///      invariant; dst pod construction in B2.2 preserves the
///      guest label).
///   3. Patches `SwiftGuest.status.conditions[GuestRunning] = True`
///      via the same `report::report_guest_running` helper used by
///      main.rs's on_socket_ready callback in non-receiver mode.
///
/// Best-effort like D3: any failure (kube client unavailable,
/// missing env, missing label, API error) is logged but doesn't
/// affect the migration outcome — the controller's spec.timeout is
/// the floor for stall detection.
async fn report_guest_running_post_receive() {
    // Same gate as the terminal/socket-ready reports in main.rs: when there is no
    // SwiftGuest CR, do not patch one. This path cannot produce the sandbox 403 of
    // #519 — it only runs on migration-receive, which sandboxes never take, and the
    // guest-label lookup below would bail first — but every SwiftGuest-CR write
    // should honour the same switch rather than each one guarding differently.
    if !crate::report::report_guest_cr_enabled(
        std::env::var("KUBESWIFT_REPORT_GUEST_CR").ok().as_deref(),
    ) {
        log::info!("w16_guest_running_skipped reason=guest_cr_reporting_disabled");
        return;
    }
    let (namespace, pod_name) = match (
        std::env::var("POD_NAMESPACE").ok(),
        std::env::var("POD_NAME").ok(),
    ) {
        (Some(ns), Some(name)) if !ns.is_empty() && !name.is_empty() => (ns, name),
        _ => {
            log::warn!("w16_guest_running_skipped reason=POD_NAMESPACE_or_POD_NAME_unset");
            return;
        }
    };
    let client = match crate::kube_client::create_client().await {
        Ok(c) => c,
        Err(e) => {
            log::warn!("w16_kube_client_unavailable: {}", e);
            return;
        }
    };
    // Fetch the dst pod to read the swift.kubeswift.io/guest label.
    let pod_api: Api<k8s_openapi::api::core::v1::Pod> = Api::namespaced(client.clone(), &namespace);
    let pod = match pod_api.get(&pod_name).await {
        Ok(p) => p,
        Err(e) => {
            log::warn!("w16_pod_get_failed: {}", e);
            return;
        }
    };
    let guest_name = match extract_guest_name_from_labels(pod.metadata.labels.as_ref()) {
        Some(g) => g,
        None => {
            log::warn!("w16_guest_label_missing pod={}/{}", namespace, pod_name);
            return;
        }
    };
    match crate::report::report_guest_running(&client, &namespace, &guest_name, true, None).await {
        Ok(()) => log::info!(
            "w16_guest_running_reported guest={}/{}",
            namespace,
            guest_name
        ),
        Err(e) => log::warn!(
            "w16_guest_running_patch_failed guest={}/{} err={}",
            namespace,
            guest_name,
            e
        ),
    }
}

/// W16 helper: extract the SwiftGuest's name from a launcher pod's
/// labels. Pure function (no I/O); unit-testable in isolation.
///
/// The label key (`swift.kubeswift.io/guest`) is set on the dst pod
/// at construction time in B2.2's `mergeLabelsForDst`. The
/// SwiftGuest CR's name is invariant through cutover (canonical pod
/// changes; SwiftGuest CR doesn't), so this is the source of truth
/// for "which SwiftGuest does this dst launcher pod represent."
///
/// Returns `None` if labels are absent, the key is missing, or the
/// value is empty — caller logs and returns without patching.
fn extract_guest_name_from_labels(
    labels: Option<&std::collections::BTreeMap<String, String>>,
) -> Option<String> {
    labels
        .and_then(|l| l.get("swift.kubeswift.io/guest"))
        .filter(|v| !v.is_empty())
        .cloned()
}

/// Sanitize a CH error string into a category. Defensive against
/// future failure modes that could leak partial guest state through
/// error strings — Phase 2 spike S3 finding. Conservative default:
/// pattern-match on the leading error variant; collapse longer
/// messages into a category token.
pub(crate) fn sanitize_ch_error(raw: &str) -> &'static str {
    // Match against the leading variant produced by ApiError's
    // Debug impl. The variants are stable in swift-ch-client.
    if raw.contains("Connect") {
        "connection_refused"
    } else if raw.contains("Configure") {
        "socket_configure_failed"
    } else if raw.contains("Status") {
        if raw.contains("400") {
            "bad_request"
        } else if raw.contains("500") {
            "internal_server_error"
        } else {
            "ch_status_error"
        }
    } else if raw.contains("Read") || raw.contains("Write") {
        "transport_error"
    } else if raw.contains("Malformed") {
        "malformed_response"
    } else {
        "ch_error"
    }
}

/// The local Cloud Hypervisor's major version, asked up to three times.
pub(crate) fn probe_ch_major(client: &swift_ch_client::ApiClient) -> Option<u32> {
    probe_ch_version(client)
        .and_then(|v| v.major_minor())
        .map(|(major, _)| major)
}

/// The local Cloud Hypervisor's version (`vmm.ping`), asked up to three times;
/// only a version that parses is returned.
pub(crate) fn probe_ch_version(
    client: &swift_ch_client::ApiClient,
) -> Option<swift_ch_client::VmmVersion> {
    for attempt in 0..3 {
        if attempt > 0 {
            std::thread::sleep(std::time::Duration::from_millis(200));
        }
        if let Some(v) = client.version().ok().filter(|v| v.major_minor().is_some()) {
            return Some(v);
        }
    }
    None
}

/// Args parsed from `kubeswift.io/snapshot-action-args` for the
/// capture verb. Defaults match the controller's documented behavior
/// so that empty/missing fields don't surprise the operator.
#[derive(Debug, serde::Deserialize)]
struct CaptureArgs {
    /// `file:///<absolute-path>/` — destination directory CH writes
    /// `config.json`, `state.json`, and `memory-ranges` into. The
    /// directory must already exist and be writable by the launcher
    /// (the controller pre-seeds it on the source node).
    destination_url: String,
    /// Override for the per-call HTTP timeout in seconds. The
    /// controller derives this from VM RAM size (≈2.8s/GiB on
    /// Longhorn per the Phase 0 spike) and a generosity factor. If
    /// missing, [`DEFAULT_ACTION_TIMEOUT_SECS`] applies.
    #[serde(default)]
    timeout_seconds: Option<u64>,
    /// If true (default), resume the VM after the snapshot completes.
    /// `false` leaves the VM Paused for operator inspection — the
    /// controller still considers the SwiftSnapshot Ready in this
    /// case.
    #[serde(default = "default_true")]
    resume_after_snapshot: bool,
}

fn default_true() -> bool {
    true
}

/// Node directory every snapshot capture lands under (the launcher's
/// `kubeswift-snapshots` hostPath mount).
const SNAPSHOT_ROOT: &str = "/var/lib/kubeswift/snapshots/";

#[cfg(not(test))]
fn snapshot_root() -> String {
    SNAPSHOT_ROOT.to_string()
}

#[cfg(test)]
thread_local! {
    /// Tests capture into a tempdir; this stands in for [`SNAPSHOT_ROOT`].
    static TEST_SNAPSHOT_ROOT: std::cell::RefCell<Option<String>> =
        const { std::cell::RefCell::new(None) };
}

#[cfg(test)]
fn snapshot_root() -> String {
    TEST_SNAPSHOT_ROOT
        .with(|r| r.borrow().clone())
        .unwrap_or_else(|| SNAPSHOT_ROOT.to_string())
}

/// The directory a capture may wipe and write: `file://` + the snapshot root
/// ([`SNAPSHOT_ROOT`]) + one segment of `[A-Za-z0-9._-]` starting
/// alphanumeric, the same rule the controller applies to every snapshot
/// directory (the derived `<namespace>_<name>`, and the local hostPath or
/// `<namespace>-<name>` of a snapshot an earlier version captured). Anything
/// else -- the root itself, a nested path, `..`, another scheme -- is refused.
fn capture_dest_dir(url: &str) -> Result<&str, String> {
    dest_dir_under(&snapshot_root(), url)
}

/// The directory a capture or suspend may wipe and write: `file://` + `root`
/// + one segment of `[A-Za-z0-9._-]` starting alphanumeric (see
/// [`capture_dest_dir`]).
pub(crate) fn dest_dir_under<'a>(root: &str, url: &'a str) -> Result<&'a str, String> {
    let refuse = || {
        format!(
            "destination_url must be file://{}<name>/ with <name> a single [A-Za-z0-9._-] segment starting alphanumeric (got {:?})",
            root, url
        )
    };
    let path = url.strip_prefix("file://").ok_or_else(refuse)?;
    let seg = path
        .strip_prefix(root)
        .ok_or_else(refuse)?
        .trim_end_matches('/');
    let first_alnum = seg
        .chars()
        .next()
        .is_some_and(|c| c.is_ascii_alphanumeric());
    let safe = seg
        .chars()
        .all(|c| c.is_ascii_alphanumeric() || c == '.' || c == '_' || c == '-');
    if !first_alnum || !safe {
        return Err(refuse());
    }
    Ok(path.trim_end_matches('/'))
}

/// Capture handler: pause → snapshot → (optional) resume.
///
/// Sequence in detail:
///
///   1. `t1 = now()`; issue pause(). On error, no state to roll back —
///      the VM is still Running and the controller will retry.
///   2. `t2 = now()`. The VM is now in Paused state.
///   3. Issue snapshot(destination_url). On error, attempt resume()
///      best-effort so the VM doesn't sit Paused forever; the action
///      still reports failed.
///   4. `t3 = now()`. The snapshot dir contains config.json / state.json
///      / memory-ranges.
///   5. If `resume_after_snapshot`: issue resume(); `t4 = now()`. On
///      error, log and continue — the controller decides what to do
///      with a paused-but-snapshot-complete state.
///   6. Return ActionOutcome with `pause_window_ms = t4 - t2` (or
///      `t3 - t2` when resume_after_snapshot=false).
async fn dispatch_capture(
    action: &PendingAction,
    api_socket: &Path,
) -> Result<ActionOutcome, String> {
    let args: CaptureArgs = serde_json::from_value(action.args.clone())
        .map_err(|e| format!("parse capture args: {}", e))?;

    log::info!(
        "dispatch_snapshot_capture id={} dest={} resume_after={}",
        action.id,
        args.destination_url,
        args.resume_after_snapshot
    );

    // CH's vm.snapshot endpoint requires the destination directory to
    // exist AND be empty. It writes config.json, state.json, and
    // memory-ranges into the dir without auto-creating it, and refuses
    // when those files already exist with "File exists (os error 17)".
    //
    // The SwiftSnapshot controller owns naming the path (under
    // /var/lib/kubeswift/snapshots/<ns>_<name>/) but cannot mkdir or
    // rm on the source node's filesystem itself; the launcher pod has
    // the hostPath mount and is the only place this can happen.
    //
    // We wipe-and-recreate before each capture so:
    //   - A stale prior attempt that didn't get cleaned (cleanup
    //     finalizer didn't run, partial failure left files) doesn't
    //     block the new capture.
    //   - An idempotent retry (same action-id, same destination) gets
    //     a fresh empty dir each time.
    //
    // This is safe because the action loop is single-threaded per
    // launcher pod (one capture-action in flight at a time, gated by
    // action-id) and across launchers each SwiftSnapshot owns a
    // unique destination subdirectory.
    //
    // The path comes from a pod annotation, which anyone who can patch the
    // pod can write, and every launcher mounts the node-wide snapshot root
    // read-write. So it is checked here, not only in the controller: a
    // destination of the root itself (or one reaching outside it) would wipe
    // every namespace's snapshots on the node.
    let local_path = capture_dest_dir(&args.destination_url)?;

    let timeout =
        std::time::Duration::from_secs(args.timeout_seconds.unwrap_or(DEFAULT_ACTION_TIMEOUT_SECS));
    let client = swift_ch_client::ApiClient::new(api_socket).with_timeout(timeout);

    // Refuse before touching the destination or pausing the guest: Cloud
    // Hypervisor would snapshot a passed-through device without its state.
    let info = client
        .vm_info_value()
        .map_err(|e| format!("vm.info before capture: {}", e))?;
    if let Some(reason) =
        crate::vfio_guard::snapshot_refusal(&info, crate::vfio_guard::sysfs_driver)
    {
        log::warn!("snapshot_refused_vfio id={}: {}", action.id, reason);
        return Err(reason);
    }

    // remove_dir_all on a missing path returns an error we ignore;
    // the create_dir_all below is the only authoritative step.
    let _ = std::fs::remove_dir_all(local_path);
    if let Err(e) = std::fs::create_dir_all(local_path) {
        return Err(format!("create destination dir {}: {}", local_path, e));
    }

    // Pause and stamp the start of the pause window.
    client.pause().map_err(|e| format!("pause: {}", e))?;
    let pause_started = std::time::Instant::now();

    // Take the snapshot. If it fails, best-effort resume so the VM
    // doesn't sit Paused forever, then surface the original error.
    if let Err(e) = client.snapshot(&args.destination_url) {
        log::warn!(
            "snapshot_failed id={}: {} — attempting resume to recover VM",
            action.id,
            e
        );
        if let Err(re) = client.resume() {
            log::error!(
                "resume_after_snapshot_failure_failed id={}: {}",
                action.id,
                re
            );
        }
        return Err(format!("snapshot: {}", e));
    }

    // Resume (or not, per args). pause_window includes the resume call
    // itself when we resume — that's the time the VM is actually frozen
    // from the guest's point of view.
    let pause_window = if args.resume_after_snapshot {
        client.resume().map_err(|e| format!("resume: {}", e))?;
        pause_started.elapsed()
    } else {
        // Caller wants the VM left Paused for inspection. Capture the
        // pause window up to snapshot completion only.
        pause_started.elapsed()
    };
    let pause_window_ms = pause_window.as_millis().min(u64::MAX as u128) as u64;
    log::info!(
        "dispatch_snapshot_capture_complete id={} pause_window_ms={} resumed={}",
        action.id,
        pause_window_ms,
        args.resume_after_snapshot
    );

    let detail = if args.resume_after_snapshot {
        format!(
            "captured to {} ({}ms pause window, resumed)",
            args.destination_url, pause_window_ms
        )
    } else {
        format!(
            "captured to {} ({}ms pause window, left paused per resume_after_snapshot=false)",
            args.destination_url, pause_window_ms
        )
    };
    Ok(ActionOutcome {
        detail: Some(detail),
        pause_window_ms: Some(pause_window_ms),
        success_status: None, // Snapshot uses the default StatusKind::Ready ("ready").
        suppress_status: false,
    })
}

/// Args for the standalone resume action. Used by the restore flow
/// (commit 7) to bring a Paused VM up after `--restore` completes.
#[derive(Debug, serde::Deserialize)]
struct ResumeArgs {
    #[serde(default)]
    timeout_seconds: Option<u64>,
}

/// Standalone resume handler. Idempotent at the CH level — resuming
/// an already-running VM is a no-op (CH treats this gracefully).
async fn dispatch_resume(
    action: &PendingAction,
    api_socket: &Path,
) -> Result<ActionOutcome, String> {
    let args: ResumeArgs = if action.args.is_null() {
        ResumeArgs {
            timeout_seconds: None,
        }
    } else {
        serde_json::from_value(action.args.clone())
            .map_err(|e| format!("parse resume args: {}", e))?
    };
    log::info!("dispatch_snapshot_resume id={}", action.id);
    let timeout =
        std::time::Duration::from_secs(args.timeout_seconds.unwrap_or(DEFAULT_ACTION_TIMEOUT_SECS));
    let client = swift_ch_client::ApiClient::new(api_socket).with_timeout(timeout);
    client.resume().map_err(|e| format!("resume: {}", e))?;
    Ok(ActionOutcome::detail("resumed"))
}

/// Patch the launcher pod's status annotations for the snapshot
/// namespace. Always merge-patches the four keys together so a status
/// rewrite never leaves stale detail or stale pause-window from a
/// prior status. The pause-window key is snapshot-specific.
///
/// The migration namespace has its own writer
/// ([`write_migration_status`]) — keeping the writers separate avoids
/// parameterizing across namespace-specific status fields.
pub async fn write_status(
    client: &Client,
    namespace: &str,
    pod_name: &str,
    action_id: &str,
    status: StatusKind,
    detail: Option<&str>,
    pause_window_ms: Option<u64>,
) -> Result<(), kube::Error> {
    let api: Api<k8s_openapi::api::core::v1::Pod> = Api::namespaced(client.clone(), namespace);
    let mut annotations = BTreeMap::new();
    annotations.insert(STATUS_KEY.to_string(), status.as_str().to_string());
    annotations.insert(STATUS_ID_KEY.to_string(), action_id.to_string());
    // Detail and pause-window are overwritten on every write so they
    // never lag the status. Empty string is sent rather than omitted
    // so the merge-patch actually clears any prior value.
    annotations.insert(
        STATUS_DETAIL_KEY.to_string(),
        detail.unwrap_or("").to_string(),
    );
    annotations.insert(
        STATUS_PAUSE_WINDOW_MS_KEY.to_string(),
        pause_window_ms.map(|n| n.to_string()).unwrap_or_default(),
    );
    let patch = json!({
        "metadata": {
            "annotations": annotations
        }
    });
    let pp = PatchParams::default();
    api.patch(pod_name, &pp, &Patch::Merge(&patch)).await?;
    Ok(())
}

/// Patch the launcher pod's status annotations for the migration
/// namespace. Mirrors [`write_status`] but writes the migration keys
/// (action-id-mirror, status, status-detail, pause-window-ms in the
/// migration namespace).
///
/// Status-id-paired-write discipline: all four annotations land in a
/// single Patch::Merge call, so
/// the controller never observes a `migration-status` without its
/// associated `migration-status-id`. This is the snapshot Phase 2
/// Bug 14 precedent applied prophylactically.
pub async fn write_migration_status(
    client: &Client,
    namespace: &str,
    pod_name: &str,
    action_id: &str,
    status: StatusKind,
    detail: Option<&str>,
    pause_window_ms: Option<u64>,
) -> Result<(), kube::Error> {
    let api: Api<k8s_openapi::api::core::v1::Pod> = Api::namespaced(client.clone(), namespace);
    let mut annotations = BTreeMap::new();
    annotations.insert(
        MIGRATION_STATUS_KEY.to_string(),
        status.as_str().to_string(),
    );
    annotations.insert(MIGRATION_STATUS_ID_KEY.to_string(), action_id.to_string());
    annotations.insert(
        MIGRATION_STATUS_DETAIL_KEY.to_string(),
        detail.unwrap_or("").to_string(),
    );
    annotations.insert(
        MIGRATION_PAUSE_WINDOW_MS_KEY.to_string(),
        pause_window_ms.map(|n| n.to_string()).unwrap_or_default(),
    );
    let patch = json!({
        "metadata": {
            "annotations": annotations
        }
    });
    let pp = PatchParams::default();
    api.patch(pod_name, &pp, &Patch::Merge(&patch)).await?;
    Ok(())
}

/// Annotations a `cancel-send` reports on, apart from the migration status:
/// that belongs to the send it cancelled, whose outcome it is.
#[cfg_attr(test, allow(dead_code))]
pub const MIGRATION_CANCEL_RESULT_KEY: &str = "kubeswift.io/migration-cancel-result";
#[cfg_attr(test, allow(dead_code))]
pub const MIGRATION_CANCEL_RESULT_ID_KEY: &str = "kubeswift.io/migration-cancel-result-id";
#[cfg_attr(test, allow(dead_code))]
pub const MIGRATION_CANCEL_RESULT_DETAIL_KEY: &str = "kubeswift.io/migration-cancel-result-detail";

#[cfg(not(test))]
async fn report_cancel_result(
    client: &Client,
    namespace: &str,
    pod_name: &str,
    action_id: &str,
    result: &'static str,
    detail: &str,
) {
    if let Err(e) =
        write_cancel_result(client, namespace, pod_name, action_id, result, detail).await
    {
        log::error!("action_status_write_failed: {}", e);
    }
}

#[cfg(test)]
async fn report_cancel_result(
    _: &Client,
    _: &str,
    _: &str,
    action_id: &str,
    result: &'static str,
    detail: &str,
) {
    loop_tests::record_cancel_result(action_id, result, detail);
}

/// Write a `cancel-send`'s result: `requested`, `not-active` or `failed`.
#[cfg_attr(test, allow(dead_code))]
pub async fn write_cancel_result(
    client: &Client,
    namespace: &str,
    pod_name: &str,
    action_id: &str,
    result: &str,
    detail: &str,
) -> Result<(), kube::Error> {
    let api: Api<k8s_openapi::api::core::v1::Pod> = Api::namespaced(client.clone(), namespace);
    let mut annotations = BTreeMap::new();
    annotations.insert(MIGRATION_CANCEL_RESULT_KEY, result);
    annotations.insert(MIGRATION_CANCEL_RESULT_ID_KEY, action_id);
    annotations.insert(MIGRATION_CANCEL_RESULT_DETAIL_KEY, detail);
    let patch = json!({ "metadata": { "annotations": annotations } });
    api.patch(pod_name, &PatchParams::default(), &Patch::Merge(&patch))
        .await?;
    log::info!("migration_cancel_result id={} result={}", action_id, result);
    Ok(())
}

/// Patch the launcher pod's status annotations for the identity namespace.
/// Mirrors [`write_status`] (status / status-id / status-detail), written
/// together in a single Patch::Merge so the controller never sees a status
/// without its id. The `_pause_window_ms` parameter is unused (identity has no
/// pause window — the new IP arrives via the lease poller); it is present only
/// to satisfy the shared `StatusWriter` fn-pointer signature.
pub async fn write_identity_status(
    client: &Client,
    namespace: &str,
    pod_name: &str,
    action_id: &str,
    status: StatusKind,
    detail: Option<&str>,
    _pause_window_ms: Option<u64>,
) -> Result<(), kube::Error> {
    let api: Api<k8s_openapi::api::core::v1::Pod> = Api::namespaced(client.clone(), namespace);
    let mut annotations = BTreeMap::new();
    annotations.insert(IDENTITY_STATUS_KEY.to_string(), status.as_str().to_string());
    annotations.insert(IDENTITY_STATUS_ID_KEY.to_string(), action_id.to_string());
    annotations.insert(
        IDENTITY_STATUS_DETAIL_KEY.to_string(),
        detail.unwrap_or("").to_string(),
    );
    let patch = json!({
        "metadata": {
            "annotations": annotations
        }
    });
    let pp = PatchParams::default();
    api.patch(pod_name, &pp, &Patch::Merge(&patch)).await?;
    Ok(())
}

/// Write the sandbox-exec status annotations (mirrors `write_identity_status`). The
/// controller reads `sandbox-exec-status` + `-detail` (the exit code) to drive a
/// checked-out sandbox to its terminal phase.
pub async fn write_sandbox_status(
    client: &Client,
    namespace: &str,
    pod_name: &str,
    action_id: &str,
    status: StatusKind,
    detail: Option<&str>,
    _pause_window_ms: Option<u64>,
) -> Result<(), kube::Error> {
    let api: Api<k8s_openapi::api::core::v1::Pod> = Api::namespaced(client.clone(), namespace);
    let mut annotations = BTreeMap::new();
    annotations.insert(
        SANDBOX_EXEC_STATUS_KEY.to_string(),
        status.as_str().to_string(),
    );
    annotations.insert(
        SANDBOX_EXEC_STATUS_ID_KEY.to_string(),
        action_id.to_string(),
    );
    annotations.insert(
        SANDBOX_EXEC_STATUS_DETAIL_KEY.to_string(),
        detail.unwrap_or("").to_string(),
    );
    let patch = json!({
        "metadata": {
            "annotations": annotations
        }
    });
    api.patch(pod_name, &PatchParams::default(), &Patch::Merge(&patch))
        .await?;
    Ok(())
}

// ─── Phase 3a D2 ─────────────────────────────────────────────────────────────
//
// Auto-write `migration-status: failed` on abnormal CH listener exit.
//
// Without this, if the dst CH listener process exits abnormally during
// migration (panic, SIGKILL by something inside the pod, kernel OOM),
// the controller waits indefinitely on a terminal annotation that
// never arrives. D2 closes the gap: when `launch::run` returns
// abnormally and we were a migration receiver, swiftletd patches the
// dst pod's migration-status to `failed` paired with the last-observed
// migration-action-id and a detail string describing the exit.
//
// D2 is the canonical write-once guard for the D1+D2 race: D1's
// SIGKILL-then-Err path also produces a `migration-status: failed`
// write, and the two writes race on the apiserver. D2's `decide_watchdog`
// inspects the freshly-fetched annotations and skips when a terminal
// failure is already recorded for the same action-id (the LWW
// scenario the architect-discipline review accepted as good-enough
// for Phase 3a).

/// Output of [`decide_watchdog`] — what `write_migration_failed_on_abnormal_exit`
/// should do given the current pod annotations.
#[derive(Debug, Clone, PartialEq)]
pub enum WatchdogDecision {
    /// Skip the watchdog write. Carries a human-readable reason for
    /// logging.
    Skip(&'static str),
    /// Write `migration-status: failed` paired with this action-id and
    /// detail string.
    WriteFailed { action_id: String, detail: String },
}

/// Pure-function watchdog decision logic. Tested in isolation — no
/// kube-rs dependency, no I/O. The kube wrapper
/// [`write_migration_failed_on_abnormal_exit`] calls this with
/// freshly-fetched pod annotations.
///
/// `exit_detail` is appended to the human-readable detail string
/// (typically the `exit_status.code()` or launch::run error message).
///
/// Skip rules:
///
/// 1. No `migration-action-id` annotation, or empty — there's no
///    active migration action to fail. Skip.
/// 2. `migration-status` is already `failed` for the SAME action-id —
///    a terminal failure was already recorded (D1 won the race, or a
///    prior dispatch's Err path wrote it). Skip to preserve write-once
///    semantics.
///
/// Otherwise: emit a write paired with the last-observed action-id.
/// This handles the post-success-then-CH-death case (`status: running`
/// with matching id, then CH died) — D2 surfaces a NEW failure event
/// because the dst guest is now dead and the migration's effect has
/// been undone. Operationally correct.
pub fn decide_watchdog(
    annotations: &BTreeMap<String, String>,
    exit_detail: &str,
) -> WatchdogDecision {
    let action_id = match annotations.get(MIGRATION_ACTION_ID_KEY) {
        Some(id) if !id.is_empty() => id.clone(),
        _ => return WatchdogDecision::Skip("no active migration-action-id"),
    };

    let status = annotations
        .get(MIGRATION_STATUS_KEY)
        .map(String::as_str)
        .unwrap_or("");
    let status_id = annotations
        .get(MIGRATION_STATUS_ID_KEY)
        .map(String::as_str)
        .unwrap_or("");

    if status == "failed" && status_id == action_id {
        return WatchdogDecision::Skip("terminal failed status already present for action-id");
    }

    // The pending action is a cancel: this exit is (in all likelihood) its
    // SIGKILL, and the action loop's own acknowledgement may never be
    // written -- swiftletd exits once the watchdog is done. Write the
    // acknowledgement the controller waits for (`failed` with `cancelled` in
    // the detail), not a generic abnormal exit, which it would not accept
    // and would answer, 30 seconds later, by force-deleting the pod.
    if annotations.get(MIGRATION_ACTION_KEY).map(String::as_str) == Some("cancel") {
        return WatchdogDecision::WriteFailed {
            action_id,
            detail: format!(
                "{}: destination listener exited ({})",
                CANCELLED, exit_detail
            ),
        };
    }

    WatchdogDecision::WriteFailed {
        action_id,
        detail: format!("destination listener exited abnormally: {}", exit_detail),
    }
}

/// kube wrapper: read pod annotations, run [`decide_watchdog`], and
/// write `migration-status: failed` when the decision says to.
///
/// Called from `main.rs` after `launch::run` returns abnormally on a
/// migration-receiver pod. Best-effort: a kube client failure here is
/// logged and ignored — the controller's `spec.timeout` is the floor
/// and will eventually transition the SwiftMigration to Failed even
/// if D2's write doesn't land.
pub async fn write_migration_failed_on_abnormal_exit(
    namespace: &str,
    pod_name: &str,
    exit_detail: &str,
) {
    let client = match crate::kube_client::create_client().await {
        Ok(c) => c,
        Err(e) => {
            log::warn!(
                "watchdog_kube_client_unavailable: {} (controller's spec.timeout is the floor)",
                e
            );
            return;
        }
    };
    let api: Api<k8s_openapi::api::core::v1::Pod> = Api::namespaced(client.clone(), namespace);
    let pod = match api.get(pod_name).await {
        Ok(p) => p,
        Err(e) => {
            log::warn!("watchdog_pod_get_failed: {}", e);
            return;
        }
    };
    let annotations: BTreeMap<String, String> = pod
        .metadata
        .annotations
        .clone()
        .unwrap_or_default()
        .into_iter()
        .collect();

    match decide_watchdog(&annotations, exit_detail) {
        WatchdogDecision::Skip(reason) => {
            log::info!("watchdog_skip reason={}", reason);
        }
        WatchdogDecision::WriteFailed { action_id, detail } => {
            log::warn!("watchdog_write_failed id={} detail={}", action_id, detail);
            if let Err(e) = write_migration_status(
                &client,
                namespace,
                pod_name,
                &action_id,
                StatusKind::Failed,
                Some(&detail),
                None,
            )
            .await
            {
                log::error!("watchdog_status_write_failed: {}", e);
            }
        }
    }
}

/// Spawn the action loop on a dedicated thread with its own tokio
/// runtime. Mirrors the lease-poller pattern in [`crate::lease`].
pub fn spawn_action_loop(namespace: String, pod_name: String, api_socket: PathBuf) {
    std::thread::spawn(move || {
        let rt = match tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
        {
            Ok(r) => r,
            Err(e) => {
                log::error!("action_loop_runtime_failed: {}", e);
                return;
            }
        };
        rt.block_on(action_loop(namespace, pod_name, api_socket));
    });
}

async fn action_loop(namespace: String, pod_name: String, api_socket: PathBuf) {
    let client = match kube_client::create_client().await {
        Ok(c) => c,
        Err(e) => {
            log::warn!(
                "action_loop_kube_client_unavailable: {} — disabling annotation handler",
                e
            );
            return;
        }
    };
    let feed = PodFeed::new(KubePodSource::new(client.clone(), &namespace, &pod_name));
    let (done_tx, done_rx) = tokio::sync::mpsc::unbounded_channel();
    let dispatcher = Dispatch {
        done: done_tx,
        run: dispatch_on_own_runtime,
    };
    log::info!("action_loop_started pod={}/{}", namespace, pod_name);
    let end = run_action_loop(
        feed,
        &client,
        &namespace,
        &pod_name,
        &api_socket,
        &dispatcher,
        done_rx,
        writer_for,
        std::future::pending::<()>(),
    )
    .await;
    if end == LoopEnd::Replaced {
        std::process::exit(0);
    }
}

/// Why [`run_action_loop`] returned.
#[derive(Debug, PartialEq, Eq)]
pub(crate) enum LoopEnd {
    /// This launcher's pod was replaced by another under its name.
    Replaced,
    /// `stop` completed.
    Stopped,
}

/// The action loop: reconcile every snapshot of the pod the feed hands out,
/// and settle every dispatch that finishes. Returns when `stop` completes or
/// the pod is replaced.
#[allow(clippy::too_many_arguments)]
pub(crate) async fn run_action_loop<S: PodSource>(
    mut feed: PodFeed<S>,
    client: &Client,
    namespace: &str,
    pod_name: &str,
    api_socket: &Path,
    dispatcher: &Dispatch,
    mut done_rx: tokio::sync::mpsc::UnboundedReceiver<Completion>,
    writers: fn(Ns) -> StatusWriter,
    stop: impl std::future::Future<Output = ()>,
) -> LoopEnd {
    let mut state = ActionState::default();
    let mut own_uid: Option<String> = None;
    // A pass whose rejection could not be written is made again after a
    // poll interval, as the 2 s poll used to.
    let mut retry_at: Option<tokio::time::Instant> = None;
    tokio::pin!(stop);
    loop {
        // Dispatches run on their own threads (Dispatch::start), so the loop
        // keeps reading the pod while one runs: a cancel reaches the receive
        // it cancels, and a long action in one namespace does not hold up the
        // others. Their terminal statuses are written here, in completion
        // order.
        let snapshot = tokio::select! {
            biased;
            _ = &mut stop => return LoopEnd::Stopped,
            Some(done) = done_rx.recv() => {
                finish(client, namespace, pod_name, &mut state, done, writers).await;
                // Decide again from the pod as it is now, so an action
                // waiting for this dispatch starts at once, not at the next
                // change.
                feed.refresh();
                continue;
            }
            _ = async {
                match retry_at {
                    Some(at) => tokio::time::sleep_until(at).await,
                    None => std::future::pending().await,
                }
            } => {
                retry_at = None;
                feed.refresh();
                continue;
            }
            snapshot = feed.next() => snapshot,
        };
        if is_successor(&mut own_uid, snapshot.uid.as_deref()) {
            // This launcher's pod was deleted and another created under its
            // name: an in-place restore force-deletes the launcher and starts
            // a restore-receive pod, and this process lives on until the
            // kubelet kills it. The successor's actions are not ours. Acting
            // on them resumed this, the replaced, VM and reported it done on
            // the successor, which then booted cold.
            log::error!(
                "pod_replaced pod={}/{} uid={} successor_uid={}: exiting",
                namespace,
                pod_name,
                own_uid.as_deref().unwrap_or(""),
                snapshot.uid.as_deref().unwrap_or("")
            );
            return LoopEnd::Replaced;
        }
        crate::hotplug::observe(&snapshot.annotations);
        let retry = handle_pod_state(
            client,
            namespace,
            pod_name,
            api_socket,
            &mut state,
            &snapshot.annotations,
            dispatcher,
            writers,
        )
        .await;
        retry_at = retry.then(|| tokio::time::Instant::now() + crate::podwatch::POLL_INTERVAL);
    }
}

/// Whether the pod just read is another pod under this launcher's name. The
/// first UID read is this launcher's own: the loop starts with the process,
/// long before anything could replace its pod. A pod's UID never changes, so
/// a different one is a different pod.
fn is_successor(own: &mut Option<String>, seen: Option<&str>) -> bool {
    match (own.as_deref(), seen) {
        (_, None) => false,
        (None, Some(uid)) => {
            *own = Some(uid.to_string());
            false
        }
        (Some(o), Some(uid)) => o != uid,
    }
}

/// The action namespaces, to route a finished dispatch back to its state and
/// status writer.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum Ns {
    Snapshot,
    Migration,
    Identity,
    Sandbox,
}

/// Which of a namespace's two slots a dispatch ran in: its action, or a
/// migration cancel interrupting that action.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum Slot {
    Main,
    Cancel,
}

/// A dispatch that finished on its worker thread, handed back to the loop.
#[derive(Debug)]
pub(crate) struct Completion {
    ns: Ns,
    slot: Slot,
    pending: PendingAction,
    result: Result<ActionOutcome, String>,
}

/// Runs one action to completion on the calling thread.
pub(crate) type Dispatcher = fn(&PendingAction, &Path) -> Result<ActionOutcome, String>;

/// Starts dispatches on their own threads and reports them on `done`.
pub(crate) struct Dispatch {
    done: tokio::sync::mpsc::UnboundedSender<Completion>,
    run: Dispatcher,
}

impl Dispatch {
    /// Run `pending` on a thread of its own. Every dispatch blocks its thread
    /// for as long as the action takes -- Cloud Hypervisor's API is
    /// synchronous, and a receive lasts the whole migration -- which is why
    /// it does not run on the loop's.
    fn start(&self, ns: Ns, slot: Slot, pending: PendingAction, api_socket: &Path) {
        let done = self.done.clone();
        let run = self.run;
        let socket = api_socket.to_path_buf();
        let for_thread = pending.clone();
        // A fixed name: the action id is annotation text, and a thread name
        // with a NUL byte in it panics.
        let spawned = std::thread::Builder::new()
            .name("swiftletd-action".to_string())
            .spawn(move || {
                let result = run(&for_thread, &socket);
                let _ = done.send(Completion {
                    ns,
                    slot,
                    pending: for_thread,
                    result,
                });
            });
        if let Err(e) = spawned {
            let _ = self.done.send(Completion {
                ns,
                slot,
                pending,
                result: Err(format!("could not start the action: {}", e)),
            });
        }
    }
}

/// The production [`Dispatcher`]: [`dispatch`] on a runtime of its own.
fn dispatch_on_own_runtime(
    pending: &PendingAction,
    api_socket: &Path,
) -> Result<ActionOutcome, String> {
    let rt = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .map_err(|e| format!("action runtime: {}", e))?;
    rt.block_on(dispatch(pending, api_socket))
}

/// The status writer of each namespace.
fn writer_for(ns: Ns) -> StatusWriter {
    match ns {
        Ns::Snapshot => write_status_fn,
        Ns::Migration => write_migration_status_fn,
        Ns::Identity => write_identity_status_fn,
        Ns::Sandbox => write_sandbox_status_fn,
    }
}

impl ActionState {
    fn ns_mut(&mut self, ns: Ns) -> &mut NamespaceState {
        match ns {
            Ns::Snapshot => &mut self.snapshot,
            Ns::Migration => &mut self.migration,
            Ns::Identity => &mut self.identity,
            Ns::Sandbox => &mut self.sandbox,
        }
    }

    /// The id of an action running in a namespace other than `ns` that
    /// `ns` must not run alongside. Snapshot, migration and identity all act
    /// on the same VM (a capture pauses it, a migration moves it, identity
    /// regeneration talks to its agent), so one waits while another runs:
    /// the order the loop has always run them in, when every dispatch held
    /// it. A sandbox exec is independent.
    fn blocking(&self, ns: Ns) -> Option<String> {
        let exclusive = [
            (Ns::Snapshot, &self.snapshot),
            (Ns::Migration, &self.migration),
            (Ns::Identity, &self.identity),
        ];
        if !exclusive.iter().any(|(n, _)| *n == ns) {
            return None;
        }
        exclusive
            .iter()
            .filter(|(n, _)| *n != ns)
            .find_map(|(_, st)| st.in_flight.as_ref().map(|p| p.id.clone()))
    }
}

/// Write a finished dispatch's terminal status and settle its namespace.
///
/// A cancel's completion is written as it arrives. The interrupted action's
/// completion waits for its cancel to finish, and is not written if the
/// cancel killed the destination: the cancel's `failed`/`cancelled` is the
/// acknowledgement the controller waits for, and the interrupted receive's
/// own failure, arriving after, would replace it.
pub(crate) async fn finish(
    client: &Client,
    namespace: &str,
    pod_name: &str,
    state: &mut ActionState,
    done: Completion,
    writers: fn(Ns) -> StatusWriter,
) {
    let write = writers(done.ns);
    let st = state.ns_mut(done.ns);
    match done.slot {
        Slot::Cancel => {
            write_terminal(client, namespace, pod_name, &done, write).await;
            st.cancel_running = false;
            st.cancel_killed = matches!(&done.result, Err(e) if e == CANCELLED);
            if let Some(main) = st.deferred.take() {
                finish_main(client, namespace, pod_name, st, main, write).await;
            }
        }
        Slot::Main if st.cancel_running => {
            log::info!(
                "action_complete_deferred namespace={:?} id={} until its cancel finishes",
                done.ns,
                done.pending.id
            );
            st.deferred = Some(done);
        }
        Slot::Main => finish_main(client, namespace, pod_name, st, done, write).await,
    }
}

async fn finish_main(
    client: &Client,
    namespace: &str,
    pod_name: &str,
    st: &mut NamespaceState,
    done: Completion,
    write: StatusWriter,
) {
    if st.cancel_killed {
        log::info!(
            "action_status_skipped id={}: cancelled by {:?}, whose status stands",
            done.pending.id,
            st.cancel_id
        );
    } else {
        write_terminal(client, namespace, pod_name, &done, write).await;
    }
    // W23: signal main.rs that the terminal write for a
    // MigrationSend action has completed (success or failure).
    // main.rs's W22 success branch awaits this before exiting,
    // ensuring the apiserver actually received the
    // `migration-status: complete` annotation patch before the
    // process exits and kills this thread mid-flight.
    //
    // Fired AFTER the write call returns — the whole point is
    // ensuring the write lands. Send-failure on the channel is
    // benign (notify_one stores at most one permit; idempotent
    // if no awaiter is parked yet).
    //
    // Scoped to MigrationSend only because that's the action
    // whose completion triggers main's exit. Other actions
    // (snapshot, restore, MigrationReceive, MigrationCancel)
    // don't have main.rs exiting on their completion so they
    // don't need the signal. Defensive completeness: fire on
    // both success ("complete") and failure paths since a
    // future code change might add an exit-on-send-failure
    // path; cheap to fire either way.
    //
    // Only a send that completed releases main
    // (MIGRATION_SEND_COMPLETE_WRITTEN): a failed or cancelled send's
    // signal must not let a later completed send's exit skip its write.
    if done.pending.kind == ActionKind::MigrationSend {
        crate::migevents::send_settled_by_loop();
        let completed = done.result.is_ok();
        if completed {
            MIGRATION_SEND_COMPLETE_WRITTEN.store(true, Ordering::SeqCst);
        }
        migration_send_terminal_signal().notify_one();
        log::info!(
            "w23_terminal_write_signal_fired id={} completed={}",
            done.pending.id,
            completed
        );
    }
    st.in_flight = None;
    // The id the annotations now carry: the cancel's, if one came.
    st.last_completed_id = st.cancel_id.take().or(Some(done.pending.id));
    st.cancel_killed = false;
}

/// Write the status a finished dispatch reports, unless it asks for none.
async fn write_terminal(
    client: &Client,
    namespace: &str,
    pod_name: &str,
    done: &Completion,
    write: StatusWriter,
) {
    if done.pending.kind == ActionKind::MigrationCancelSend {
        let (result, detail) = match &done.result {
            Ok(outcome) => (
                outcome.success_status.unwrap_or("requested"),
                outcome.detail.clone().unwrap_or_default(),
            ),
            Err(d) => ("failed", d.clone()),
        };
        report_cancel_result(
            client,
            namespace,
            pod_name,
            &done.pending.id,
            result,
            &detail,
        )
        .await;
        return;
    }
    let (status, detail, pause_window_ms) = match &done.result {
        Ok(outcome) if outcome.suppress_status => {
            log::info!(
                "action_status_suppressed id={}: {}",
                done.pending.id,
                outcome.detail.as_deref().unwrap_or("")
            );
            return;
        }
        // `success_status` is None for snapshot (defaults to
        // StatusKind::Ready → "ready"); migration source
        // sets Some("complete"); migration destination sets
        // Some("running"). See ActionOutcome.success_status.
        Ok(outcome) => (
            outcome
                .success_status
                .map_or(StatusKind::Ready, StatusKind::Custom),
            outcome.detail.clone(),
            outcome.pause_window_ms,
        ),
        Err(d) => (StatusKind::Failed, Some(d.clone()), None),
    };
    if let Err(e) = write(
        client,
        namespace,
        pod_name,
        &done.pending.id,
        status,
        detail.as_deref(),
        pause_window_ms,
    )
    .await
    {
        log::error!("action_status_write_failed: {}", e);
    }
}

/// Detect whether a namespace has an active action annotation
/// (non-empty `action_key`). Used to detect concurrent snapshot +
/// migration actions for mutual rejection.
fn is_namespace_active(annotations: &BTreeMap<String, String>, keys: &KeySet) -> bool {
    matches!(annotations.get(keys.action_key), Some(v) if !v.is_empty())
}

/// Read the action-id for a namespace if both action and id are set.
/// Returns None if either is missing (the malformed case decide()
/// would surface separately).
fn namespace_action_id<'a>(
    annotations: &'a BTreeMap<String, String>,
    keys: &KeySet,
) -> Option<&'a str> {
    let id = annotations.get(keys.action_id_key)?.as_str();
    if id.is_empty() {
        None
    } else {
        Some(id)
    }
}

/// Whether the pod already carries `status` (and `detail`) for action `id`.
/// A rejection is decided again on every pass while its cause lasts. Each
/// write is a change of the pod that the watch delivers as a new pass, so an
/// unconditional write would feed itself; one that changes nothing is skipped.
fn status_written(
    annotations: &BTreeMap<String, String>,
    keys: &KeySet,
    id: &str,
    status: StatusKind,
    detail: Option<&str>,
) -> bool {
    annotations.get(keys.status_id_key).map(String::as_str) == Some(id)
        && annotations.get(keys.status_key).map(String::as_str) == Some(status.as_str())
        && annotations
            .get(keys.status_detail_key)
            .map(String::as_str)
            .unwrap_or("")
            == detail.unwrap_or("")
}

#[allow(clippy::too_many_arguments)]
/// Returns whether a rejection could not be written: the pass must be made
/// again later, since the pod may not change to bring another.
async fn handle_pod_state(
    client: &Client,
    namespace: &str,
    pod_name: &str,
    api_socket: &Path,
    state: &mut ActionState,
    annotations: &BTreeMap<String, String>,
    dispatcher: &Dispatch,
    writers: fn(Ns) -> StatusWriter,
) -> bool {
    let mut retry = false;
    let snap_active = is_namespace_active(annotations, &SNAPSHOT_KEYS);
    let mig_active = is_namespace_active(annotations, &MIGRATION_KEYS);

    // Mutual rejection across namespaces: if both namespaces have
    // non-empty action annotations
    // AND neither has an in-flight action of its own (which would
    // mean we already accepted one before the other arrived), reject
    // BOTH. The controller learns immediately that one operation
    // must complete before the other starts. Rejection is per-tick:
    // when the conflicting annotation clears, the next tick's
    // `decide` accepts normally — controllers MUST NOT clear
    // annotations on observed `rejected` status.
    if snap_active
        && mig_active
        && state.snapshot.in_flight.is_none()
        && state.migration.in_flight.is_none()
    {
        let mig_keys = migration_keys();
        const SNAP_DETAIL: &str = "concurrent action with migration rejected";
        const MIG_DETAIL: &str = "concurrent action with snapshot rejected";
        if let Some(id) = namespace_action_id(annotations, &SNAPSHOT_KEYS).filter(|id| {
            !status_written(
                annotations,
                &SNAPSHOT_KEYS,
                id,
                StatusKind::Rejected,
                Some(SNAP_DETAIL),
            )
        }) {
            log::warn!("action_reject_concurrent namespace=snapshot id={}", id);
            if let Err(e) = (writers(Ns::Snapshot))(
                client,
                namespace,
                pod_name,
                id,
                StatusKind::Rejected,
                Some(SNAP_DETAIL),
                None,
            )
            .await
            {
                log::error!("action_status_write_failed: {}", e);
                retry = true;
            }
        }
        if let Some(id) = namespace_action_id(annotations, &MIGRATION_KEYS).filter(|id| {
            !status_written(
                annotations,
                &mig_keys,
                id,
                StatusKind::Rejected,
                Some(MIG_DETAIL),
            )
        }) {
            log::warn!("action_reject_concurrent namespace=migration id={}", id);
            if let Err(e) = (writers(Ns::Migration))(
                client,
                namespace,
                pod_name,
                id,
                StatusKind::Rejected,
                Some(MIG_DETAIL),
                None,
            )
            .await
            {
                log::error!("action_status_write_failed: {}", e);
                retry = true;
            }
        }
        return retry;
    }

    // Per-namespace processing. Each namespace's state is its own, and
    // decisions are made here, on the loop's thread; only dispatches run
    // elsewhere (Dispatch::start), so this sequence stays race-free.
    //
    // Secured mode drops the ack-gate from the migration KeySet (PR 4 §6.2):
    // under mTLS the plaintext-ack escape-hatch is moot, so decide() must
    // not reject the secured flow for a missing ack.
    //
    // Identity (in-guest agent over vsock) is NOT part of the
    // snapshot<->migration mutual rejection above: identity-regen fires once
    // on a fresh cloneFromSnapshot clone (post GuestRunning) and does not
    // overlap a snapshot/migration of the same guest in the controller-driven
    // flow (PR 4); see clone-identity-vsock-agent.md. It does wait for one
    // that is running (ActionState::blocking).
    //
    // Sandbox-exec (checked-out warm-slot workload over vsock,
    // SwiftSandboxPool checkout) is independent of the other three.
    let mig_keys = migration_keys();
    for (ns, keys) in [
        (Ns::Snapshot, &SNAPSHOT_KEYS),
        (Ns::Migration, &mig_keys),
        (Ns::Identity, &IDENTITY_KEYS),
        (Ns::Sandbox, &SANDBOX_KEYS),
    ] {
        let blocking = state.blocking(ns);
        retry |= handle_namespace(
            client,
            namespace,
            pod_name,
            api_socket,
            ns,
            state.ns_mut(ns),
            keys,
            annotations,
            writers(ns),
            blocking.as_deref(),
            dispatcher,
        )
        .await;
    }
    retry
}

/// Type alias for the namespace-specific status writer used by
/// `handle_namespace`. Callers pass either `write_status_fn` (snapshot)
/// or `write_migration_status_fn` (migration).
type StatusWriter = for<'a> fn(
    &'a Client,
    &'a str,
    &'a str,
    &'a str,
    StatusKind,
    Option<&'a str>,
    Option<u64>,
) -> std::pin::Pin<
    Box<dyn std::future::Future<Output = Result<(), kube::Error>> + Send + 'a>,
>;

fn write_status_fn<'a>(
    client: &'a Client,
    ns: &'a str,
    pod: &'a str,
    id: &'a str,
    status: StatusKind,
    detail: Option<&'a str>,
    pause: Option<u64>,
) -> std::pin::Pin<Box<dyn std::future::Future<Output = Result<(), kube::Error>> + Send + 'a>> {
    Box::pin(write_status(client, ns, pod, id, status, detail, pause))
}

fn write_migration_status_fn<'a>(
    client: &'a Client,
    ns: &'a str,
    pod: &'a str,
    id: &'a str,
    status: StatusKind,
    detail: Option<&'a str>,
    pause: Option<u64>,
) -> std::pin::Pin<Box<dyn std::future::Future<Output = Result<(), kube::Error>> + Send + 'a>> {
    Box::pin(write_migration_status(
        client, ns, pod, id, status, detail, pause,
    ))
}

fn write_identity_status_fn<'a>(
    client: &'a Client,
    ns: &'a str,
    pod: &'a str,
    id: &'a str,
    status: StatusKind,
    detail: Option<&'a str>,
    pause: Option<u64>,
) -> std::pin::Pin<Box<dyn std::future::Future<Output = Result<(), kube::Error>> + Send + 'a>> {
    Box::pin(write_identity_status(
        client, ns, pod, id, status, detail, pause,
    ))
}

fn write_sandbox_status_fn<'a>(
    client: &'a Client,
    ns: &'a str,
    pod: &'a str,
    id: &'a str,
    status: StatusKind,
    detail: Option<&'a str>,
    pause: Option<u64>,
) -> std::pin::Pin<Box<dyn std::future::Future<Output = Result<(), kube::Error>> + Send + 'a>> {
    Box::pin(write_sandbox_status(
        client, ns, pod, id, status, detail, pause,
    ))
}

/// Pre-dispatch status verb for a freshly-accepted action.
///
/// `handle_namespace` writes a status annotation between
/// `ActionDecision::Accept` and the dispatcher returning. For most
/// actions (snapshot, restore, migration-send, migration-cancel) the
/// generic `StatusKind::Running` ("running") is the right pre-dispatch
/// verb — operationally meaning "swiftletd has accepted the action and
/// is now executing it."
///
/// For `MigrationReceive` we override to `Custom("receive-ready")`
/// per Phase 3b design doc §5.1: the controller's PreparingLive
/// phase gate-observes this annotation to know it can safely patch
/// `migration-action: send` on the source pod. The annotation fires
/// here (a few microseconds before `client.receive_migration()` is
/// issued to CH) rather than from inside the dispatcher because
/// threading the kube client into `dispatch()` would have grown the
/// signature churn past the operator-set sanity-check budget
/// (see Phase 3b PR 1 prompt; ~20 test-site callers of
/// `dispatch()`). Operationally the few-microsecond gap between
/// the annotation write and the actual TCP listener open is dwarfed
/// by the controller's ~540ms reconcile→patch-send round-trip
/// (Phase 3b spike Q1), so no race surfaces on cluster timing.
///
/// Commit D extended the match with
/// `MigrationSend => Custom("sending")` per design doc §5.2.
///
/// A sandbox workload (`SandboxExec`) gets none: the controller acts only on
/// its final status, and on a warm slot this write would be a second pod
/// change right after the claim. The kubelet then waits for its next PLEG
/// relist before it applies the workload's readiness gate, which delays the
/// pod's Ready by up to a second. The workload starts without it.
fn pre_dispatch_status(kind: &ActionKind) -> Option<StatusKind> {
    match kind {
        ActionKind::MigrationReceive => Some(StatusKind::Custom("receive-ready")),
        ActionKind::MigrationSend => Some(StatusKind::Custom("sending")),
        ActionKind::SandboxExec => None,
        // Writes its own result annotation; the send's status must stand.
        ActionKind::MigrationCancelSend => None,
        _ => Some(StatusKind::Running),
    }
}

/// Compute the heuristic progress percentage per Phase 3b design doc
/// §5.4. Pure function — no I/O, no state. The emitter task wraps
/// this with annotation patching at ~5s intervals.
///
///   raw = 100 * elapsed_s / expected_s
///   capped = clamp(raw, 0, 95)
///
/// The cap at 95% (NOT 100%) is intentional: the transition from "95%
/// from the heuristic" to "vm.send-migration RPC returned successfully"
/// is the next discrete observable event, and we don't want operators
/// seeing "100% complete" while the RPC is still in finalize. The
/// floor at 0 is defensive against clock drift on swiftletd startup.
///
/// Defensive: if `expected_s` is non-positive (e.g., guest RAM
/// unavailable, controller didn't set the args), return 0 — the
/// emitter task should also skip emission entirely in this case;
/// the helper's defensive zero is the fall-through.
pub fn compute_progress_estimate(elapsed_s: f64, expected_s: f64) -> i64 {
    if expected_s <= 0.0 || !expected_s.is_finite() || !elapsed_s.is_finite() {
        return 0;
    }
    let raw = 100.0 * elapsed_s / expected_s;
    raw.clamp(0.0, 95.0) as i64
}

#[allow(clippy::too_many_arguments)]
async fn handle_namespace(
    client: &Client,
    namespace: &str,
    pod_name: &str,
    api_socket: &Path,
    ns: Ns,
    state: &mut NamespaceState,
    keys: &KeySet,
    annotations: &BTreeMap<String, String>,
    write: StatusWriter,
    blocking: Option<&str>,
    dispatcher: &Dispatch,
) -> bool {
    // Once a cancel is accepted for the running action the annotations carry
    // its id: count it as done, or it would be dispatched again every tick.
    let last = state
        .cancel_id
        .as_deref()
        .or(state.last_completed_id.as_deref());
    let in_flight = state.in_flight.as_ref().map(|p| p.id.as_str());
    match decide(annotations, keys, last, in_flight) {
        ActionDecision::Idle | ActionDecision::Idempotent { .. } => {}
        ActionDecision::RejectMalformed(reason) => {
            log::warn!(
                "action_reject_malformed namespace={}: {}",
                keys.namespace,
                reason
            );
            // No action-id to mirror — we can't write a meaningful
            // status. Surface in logs only; the controller will learn
            // from the absent status and time out.
        }
        ActionDecision::RejectInFlight {
            incoming_id,
            current_id,
        } => {
            // Waits, and is decided again every tick: it starts once the
            // running action finishes. That is what has always happened --
            // while a dispatch held the loop, the next action was simply not
            // seen until it returned -- and a controller treats `rejected`
            // as a failure, so writing one would newly fail, say, a second
            // snapshot of a guest taken mid-capture.
            log::debug!(
                "action_wait namespace={} incoming={} running={}",
                keys.namespace,
                incoming_id,
                current_id
            );
        }
        ActionDecision::RejectAckMissing { incoming_id, .. }
            if status_written(
                annotations,
                keys,
                &incoming_id,
                StatusKind::Rejected,
                Some("phase2_plaintext_ack_missing"),
            ) => {}
        ActionDecision::RejectAckMissing {
            incoming_id,
            ack_key,
        } => {
            // Phase 2 plaintext-transport ack gate fired (S2 mitigation).
            // The action-id IS present; emit a Rejected status so the
            // controller can correlate the rejection to its specific
            // attempt (mirror-write order from §8.2.1: status-id is
            // written paired with the status in the same Patch::Merge).
            log::warn!(
                "action_reject_ack_missing namespace={} incoming={} ack_key={}",
                keys.namespace,
                incoming_id,
                ack_key
            );
            if let Err(e) = write(
                client,
                namespace,
                pod_name,
                &incoming_id,
                StatusKind::Rejected,
                Some("phase2_plaintext_ack_missing"),
                None,
            )
            .await
            {
                log::error!("action_status_write_failed: {}", e);
                return true;
            }
        }
        ActionDecision::Accept(pending) => {
            let mut slot = Slot::Main;
            if matches!(
                pending.kind,
                ActionKind::MigrationCancel | ActionKind::MigrationCancelSend
            ) {
                if let Some(running) = &state.in_flight {
                    // Each cancel interrupts only the action it is defined
                    // against: a destination cancel the receive (it SIGKILLs
                    // the receiving Cloud Hypervisor), a source cancel the
                    // send (vm.cancel-migration). Anything else it waits for,
                    // as before.
                    let target = if pending.kind == ActionKind::MigrationCancel {
                        ActionKind::MigrationReceive
                    } else {
                        ActionKind::MigrationSend
                    };
                    if running.kind != target || state.cancel_id.is_some() {
                        log::debug!(
                            "action_wait namespace={} cancel={} running={}",
                            keys.namespace,
                            pending.id,
                            running.id
                        );
                        return false;
                    }
                    slot = Slot::Cancel;
                }
            } else if let Some(other) = blocking {
                log::debug!(
                    "action_wait namespace={} incoming={} running_elsewhere={}",
                    keys.namespace,
                    pending.id,
                    other
                );
                return false;
            }
            log::info!(
                "action_accept namespace={} kind={:?} id={} slot={:?}",
                keys.namespace,
                pending.kind,
                pending.id,
                slot
            );
            if pending.kind == ActionKind::MigrationSend {
                crate::migevents::send_accepted_by_loop();
            }
            match slot {
                Slot::Main => state.in_flight = Some(pending.clone()),
                Slot::Cancel => {
                    state.cancel_id = Some(pending.id.clone());
                    state.cancel_running = true;
                }
            }
            if let Some(status) = pre_dispatch_status(&pending.kind) {
                if let Err(e) =
                    write(client, namespace, pod_name, &pending.id, status, None, None).await
                {
                    log::error!("action_status_write_failed: {}", e);
                }
            }
            dispatcher.start(ns, slot, pending, api_socket);
        }
    }
    false
}

#[cfg(test)]
mod tests {

    fn ver(v: &str) -> swift_ch_client::VmmVersion {
        serde_json::from_value(serde_json::json!({"build_version": v})).unwrap()
    }

    #[test]
    fn post_receive_annotations_carry_hypervisor_version() {
        let a = post_receive_annotations(Some(&ver("v55.0")));
        assert_eq!(
            a.get(crate::report::HYPERVISOR_VERSION_ANNOTATION)
                .map(String::as_str),
            Some("v55.0")
        );
        assert_eq!(
            a.get(crate::report::LAUNCHER_FEATURES_ANNOTATION),
            Some(&crate::report::launcher_features(Some(55)))
        );
    }

    #[test]
    fn post_receive_annotations_without_a_version() {
        let a = post_receive_annotations(None);
        assert!(!a.contains_key(crate::report::HYPERVISOR_VERSION_ANNOTATION));
        assert_eq!(
            a.get(crate::report::LAUNCHER_FEATURES_ANNOTATION),
            Some(&crate::report::launcher_features(None))
        );
    }

    // A capture may only wipe one snapshot's own directory under the node's
    // snapshot root: the path is annotation-supplied and the root is shared by
    // every namespace on the node.
    #[test]
    fn capture_dest_dir_accepts_one_segment_under_the_root_only() {
        TEST_SNAPSHOT_ROOT.with(|r| *r.borrow_mut() = None);
        assert_eq!(
            capture_dest_dir("file:///var/lib/kubeswift/snapshots/ns-snap/"),
            Ok("/var/lib/kubeswift/snapshots/ns-snap")
        );
        assert_eq!(
            capture_dest_dir("file:///var/lib/kubeswift/snapshots/db.v1_2"),
            Ok("/var/lib/kubeswift/snapshots/db.v1_2")
        );
        for bad in [
            "file:///var/lib/kubeswift/snapshots/",
            "file:///var/lib/kubeswift/snapshots",
            "file:///var/lib/kubeswift/snapshots/../kernels/",
            "file:///var/lib/kubeswift/snapshots/..",
            "file:///var/lib/kubeswift/snapshots/a/b/",
            "file:///var/lib/kubeswift/snapshots/.hidden/",
            "file:///var/lib/kubeswift/snapshots/-x/",
            "file:///var/lib/kubeswift/snapshots/a b/",
            "file:///etc/",
            "file:///var/lib/kubeswift/snapshotsX/a/",
            "/var/lib/kubeswift/snapshots/a/",
            "http://example.com/var/lib/kubeswift/snapshots/a/",
        ] {
            assert!(capture_dest_dir(bad).is_err(), "{bad} must be refused");
        }
    }
    use super::*;

    fn ann(kvs: &[(&str, &str)]) -> BTreeMap<String, String> {
        kvs.iter()
            .map(|(k, v)| (k.to_string(), v.to_string()))
            .collect()
    }

    #[test]
    fn no_action_annotation_is_idle() {
        let a = ann(&[]);
        assert_eq!(decide(&a, &SNAPSHOT_KEYS, None, None), ActionDecision::Idle);
    }

    #[test]
    fn empty_action_value_is_idle() {
        let a = ann(&[(ACTION_KEY, "")]);
        assert_eq!(decide(&a, &SNAPSHOT_KEYS, None, None), ActionDecision::Idle);
    }

    #[test]
    fn action_without_id_is_malformed() {
        let a = ann(&[(ACTION_KEY, "capture")]);
        match decide(&a, &SNAPSHOT_KEYS, None, None) {
            ActionDecision::RejectMalformed(_) => {}
            other => panic!("expected RejectMalformed, got {:?}", other),
        }
    }

    #[test]
    fn action_with_id_no_state_is_accepted() {
        let a = ann(&[(ACTION_KEY, "capture"), (ACTION_ID_KEY, "snap1-r42")]);
        match decide(&a, &SNAPSHOT_KEYS, None, None) {
            ActionDecision::Accept(p) => {
                assert_eq!(p.kind, ActionKind::SnapshotCapture);
                assert_eq!(p.id, "snap1-r42");
            }
            other => panic!("expected Accept, got {:?}", other),
        }
    }

    #[test]
    fn action_with_id_matching_last_completed_is_idempotent() {
        let a = ann(&[(ACTION_KEY, "capture"), (ACTION_ID_KEY, "snap1-r42")]);
        match decide(&a, &SNAPSHOT_KEYS, Some("snap1-r42"), None) {
            ActionDecision::Idempotent { id } => assert_eq!(id, "snap1-r42"),
            other => panic!("expected Idempotent, got {:?}", other),
        }
    }

    #[test]
    fn action_with_id_matching_in_flight_is_idempotent() {
        let a = ann(&[(ACTION_KEY, "capture"), (ACTION_ID_KEY, "snap1-r42")]);
        match decide(&a, &SNAPSHOT_KEYS, None, Some("snap1-r42")) {
            ActionDecision::Idempotent { id } => assert_eq!(id, "snap1-r42"),
            other => panic!("expected Idempotent, got {:?}", other),
        }
    }

    #[test]
    fn different_id_while_in_flight_is_rejected() {
        let a = ann(&[(ACTION_KEY, "capture"), (ACTION_ID_KEY, "snap2-r99")]);
        match decide(&a, &SNAPSHOT_KEYS, None, Some("snap1-r42")) {
            ActionDecision::RejectInFlight {
                incoming_id,
                current_id,
            } => {
                assert_eq!(incoming_id, "snap2-r99");
                assert_eq!(current_id, "snap1-r42");
            }
            other => panic!("expected RejectInFlight, got {:?}", other),
        }
    }

    #[test]
    fn unknown_action_verb_accepted_for_dispatch_to_reject() {
        let a = ann(&[(ACTION_KEY, "frobnicate"), (ACTION_ID_KEY, "x-1")]);
        match decide(&a, &SNAPSHOT_KEYS, None, None) {
            ActionDecision::Accept(p) => {
                assert_eq!(p.kind, ActionKind::Unknown("frobnicate".to_string()));
            }
            other => panic!("expected Accept of Unknown, got {:?}", other),
        }
    }

    #[test]
    fn args_parsed_when_present() {
        let a = ann(&[
            (ACTION_KEY, "capture"),
            (ACTION_ID_KEY, "snap1-r42"),
            (
                ACTION_ARGS_KEY,
                r#"{"destination_url":"file:///snap1","include_memory":true}"#,
            ),
        ]);
        match decide(&a, &SNAPSHOT_KEYS, None, None) {
            ActionDecision::Accept(p) => {
                assert_eq!(p.args["destination_url"], "file:///snap1");
                assert_eq!(p.args["include_memory"], true);
            }
            other => panic!("expected Accept, got {:?}", other),
        }
    }

    #[test]
    fn malformed_args_become_null_not_error() {
        let a = ann(&[
            (ACTION_KEY, "capture"),
            (ACTION_ID_KEY, "snap1-r42"),
            (ACTION_ARGS_KEY, "this is not json"),
        ]);
        match decide(&a, &SNAPSHOT_KEYS, None, None) {
            ActionDecision::Accept(p) => {
                assert_eq!(p.args, serde_json::Value::Null);
            }
            other => panic!("expected Accept with null args, got {:?}", other),
        }
    }

    #[test]
    fn from_verb_maps_known_and_unknown() {
        assert_eq!(
            ActionKind::from_verb("capture"),
            ActionKind::SnapshotCapture
        );
        assert_eq!(ActionKind::from_verb("resume"), ActionKind::SnapshotResume);
        assert_eq!(ActionKind::from_verb("prepare"), ActionKind::RestorePrepare);
        assert_eq!(
            ActionKind::from_verb("xyz"),
            ActionKind::Unknown("xyz".to_string())
        );
    }

    #[test]
    fn status_kind_strings_are_lowercase() {
        assert_eq!(StatusKind::Running.as_str(), "running");
        assert_eq!(StatusKind::Ready.as_str(), "ready");
        assert_eq!(StatusKind::Failed.as_str(), "failed");
        assert_eq!(StatusKind::Rejected.as_str(), "rejected");
    }

    // Phase 3b PR 1 Commit C — pre-dispatch annotation verb-
    // specialization. Per design doc §5.1, the controller's
    // PreparingLive phase gate-observes `migration-status:
    // receive-ready` before patching `migration-action: send` on the
    // source pod. This helper is the emission site.
    #[test]
    fn pre_dispatch_status_receive_emits_receive_ready() {
        assert_eq!(
            pre_dispatch_status(&ActionKind::MigrationReceive)
                .unwrap()
                .as_str(),
            "receive-ready"
        );
    }

    #[test]
    fn pre_dispatch_status_send_emits_sending() {
        // Phase 3b PR 1 Commit D extends the match with a `sending`
        // arm per design doc §5.2. The controller's StopAndCopyLive
        // phase gate-observes this annotation as the substateSrcSending
        // entry signal.
        assert_eq!(
            pre_dispatch_status(&ActionKind::MigrationSend)
                .unwrap()
                .as_str(),
            "sending"
        );
    }

    #[test]
    fn pre_dispatch_status_other_actions_unchanged() {
        // Snapshot + restore + cancel actions retain the
        // pre-Phase-3b semantics; only the receive + send verbs get
        // specialized pre-dispatch annotations.
        assert_eq!(
            pre_dispatch_status(&ActionKind::SnapshotCapture)
                .unwrap()
                .as_str(),
            "running"
        );
        assert_eq!(
            pre_dispatch_status(&ActionKind::SnapshotResume)
                .unwrap()
                .as_str(),
            "running"
        );
        assert_eq!(
            pre_dispatch_status(&ActionKind::RestorePrepare)
                .unwrap()
                .as_str(),
            "running"
        );
        assert_eq!(
            pre_dispatch_status(&ActionKind::MigrationCancel)
                .unwrap()
                .as_str(),
            "running"
        );
    }

    #[test]
    fn pre_dispatch_status_none_for_a_sandbox_workload() {
        // A second pod write after a warm slot's claim would make the
        // kubelet wait for a PLEG relist before it applies the workload's
        // readiness gate.
        assert!(pre_dispatch_status(&ActionKind::SandboxExec).is_none());
    }

    // Phase 3b PR 1 Commit D — progress-estimate computation per
    // design doc §5.4. The pure function is testable in isolation;
    // the I/O wrapper (spawn_progress_emitter) is exercised in the
    // manual demo walkthrough (Commit F) where annotation emission
    // and the ~5s cadence can be observed on a real cluster.

    #[test]
    fn compute_progress_estimate_at_one_quarter() {
        // 4096 MB guest at PROGRESS_BASELINE_MBPS=108.0:
        //   expected_s = 4096 / 108 ≈ 37.93s
        //   elapsed_s = 10s → raw ≈ 26.36%
        //   capped at 26 (truncation, not rounding — `as i64`).
        let expected_s = 4096.0 / PROGRESS_BASELINE_MBPS;
        assert_eq!(compute_progress_estimate(10.0, expected_s), 26);
    }

    #[test]
    fn compute_progress_estimate_caps_at_95() {
        // 4096 MB guest at PROGRESS_BASELINE_MBPS=108.0, elapsed=60s:
        //   expected_s ≈ 37.93s
        //   raw ≈ 158% → capped to 95.
        // Operators see 95 (never 100) until vm.send-migration returns;
        // the transition to send-complete is the next discrete event.
        let expected_s = 4096.0 / PROGRESS_BASELINE_MBPS;
        assert_eq!(compute_progress_estimate(60.0, expected_s), 95);
    }

    #[test]
    fn compute_progress_estimate_handles_degenerate_inputs() {
        // expected_s = 0 (e.g., guest_ram_mib was 0): defensive 0.
        assert_eq!(compute_progress_estimate(10.0, 0.0), 0);
        // expected_s negative (impossible from the production path
        // but cheap to defend): defensive 0.
        assert_eq!(compute_progress_estimate(10.0, -1.0), 0);
        // elapsed_s = 0 (called at t=0): clamps to 0.
        assert_eq!(compute_progress_estimate(0.0, 38.0), 0);
        // NaN / infinity (defensive against clock-drift or panic-into-
        // f64-conversion): 0.
        assert_eq!(compute_progress_estimate(f64::NAN, 38.0), 0);
        assert_eq!(compute_progress_estimate(10.0, f64::INFINITY), 0);
    }

    #[test]
    fn compute_progress_estimate_baseline_matches_spike_q4_constant() {
        // PROGRESS_BASELINE_MBPS is the spike Q4 empirical baseline
        // (107.2 MB/s rounded to 108.0). If a future spike measurement
        // adjusts the constant, this assertion fails loud so the
        // companion test data (and operator docs) get updated.
        assert!(
            (PROGRESS_BASELINE_MBPS - 108.0).abs() < f64::EPSILON,
            "PROGRESS_BASELINE_MBPS changed to {}; update tests + docs",
            PROGRESS_BASELINE_MBPS
        );
    }

    // Note: spawn_progress_emitter's thread + drop-guard behaviour
    // is not unit-tested here. The emitter requires POD_NAMESPACE
    // / POD_NAME env vars and a working kube client to fire
    // annotation patches; both are present on cluster but absent
    // in the test harness. Cluster validation lands in the Commit F
    // manual-demo walkthrough doc, where the operator reads
    // `kubeswift.io/migration-progress-estimate` at 5s intervals
    // during a real send_migration. The drop-guard's cancel-on-drop
    // semantics ARE exercised by every test that calls
    // dispatch_migration_send (the guard is constructed before
    // send_migration and dropped on return).

    #[test]
    fn status_kind_custom_emits_verbatim() {
        // Migration source uses StatusKind::Custom("complete"); migration
        // destination uses StatusKind::Custom("running"). The string
        // is written verbatim to the migration-status annotation per
        // design §3.1.
        assert_eq!(StatusKind::Custom("complete").as_str(), "complete");
        assert_eq!(StatusKind::Custom("running").as_str(), "running");
        assert_eq!(StatusKind::Custom("listening").as_str(), "listening");
        assert_eq!(StatusKind::Custom("precopy").as_str(), "precopy");
    }

    #[tokio::test]
    async fn dispatch_restore_prepare_is_skeleton_no_op() {
        // Phase 2 commit 7 wires this in; for now it's still a no-op.
        let api_socket = PathBuf::from("/run/foo/ch.sock");
        let action = PendingAction {
            kind: ActionKind::RestorePrepare,
            id: "id-1".to_string(),
            args: serde_json::Value::Null,
        };
        let outcome = dispatch(&action, &api_socket).await.unwrap();
        assert!(outcome
            .detail
            .as_deref()
            .unwrap_or("")
            .contains("not yet wired"));
        assert_eq!(outcome.pause_window_ms, None);
    }

    #[tokio::test]
    async fn dispatch_unknown_kind_returns_err() {
        let api_socket = PathBuf::from("/run/foo/ch.sock");
        let action = PendingAction {
            kind: ActionKind::Unknown("bogus".to_string()),
            id: "id-2".to_string(),
            args: serde_json::Value::Null,
        };
        match dispatch(&action, &api_socket).await {
            Err(detail) => assert!(detail.contains("unknown action verb")),
            other => panic!("expected Err, got {:?}", other),
        }
    }

    // -------- Capture/resume tests using a multi-request mock UDS --------

    use std::io::{Read, Write};
    use std::os::unix::net::UnixListener;
    use std::sync::mpsc;
    use std::thread;

    /// Multi-request mock UDS that handles N sequential requests on
    /// the same socket path, each on a fresh accept (we send
    /// Connection: close from the client). For each request, the
    /// server records the raw bytes it received and replies with the
    /// next response from the supplied list.
    struct MultiMockServer {
        path: PathBuf,
        _tmp: tempfile::TempDir,
        handle: Option<thread::JoinHandle<Vec<Vec<u8>>>>,
    }

    impl MultiMockServer {
        fn spawn(responses: Vec<Vec<u8>>) -> Self {
            let tmp = tempfile::tempdir().unwrap();
            let path = tmp.path().join("ch.sock");
            let listener = UnixListener::bind(&path).unwrap();
            let (ready_tx, ready_rx) = mpsc::channel::<()>();
            let handle = thread::spawn(move || {
                ready_tx.send(()).unwrap();
                let mut got = Vec::new();
                for response in responses {
                    let (mut conn, _) = listener.accept().expect("accept");
                    let mut buf = vec![0u8; 4096];
                    let mut req = Vec::new();
                    loop {
                        let n = conn.read(&mut buf).unwrap();
                        if n == 0 {
                            break;
                        }
                        req.extend_from_slice(&buf[..n]);
                        if let Some(_pos) = find_subseq(&req, b"\r\n\r\n") {
                            if let Some(cl) = parse_content_length(&req) {
                                let header_end = find_subseq(&req, b"\r\n\r\n").unwrap() + 4;
                                if req.len() - header_end >= cl {
                                    break;
                                }
                            } else {
                                break;
                            }
                        }
                    }
                    conn.write_all(&response).unwrap();
                    drop(conn);
                    got.push(req);
                }
                got
            });
            ready_rx.recv().unwrap();
            Self {
                path,
                _tmp: tmp,
                handle: Some(handle),
            }
        }

        fn collect(mut self) -> Vec<Vec<u8>> {
            self.handle.take().unwrap().join().unwrap()
        }
    }

    fn find_subseq(haystack: &[u8], needle: &[u8]) -> Option<usize> {
        haystack.windows(needle.len()).position(|w| w == needle)
    }

    fn parse_content_length(req: &[u8]) -> Option<usize> {
        let s = std::str::from_utf8(req).ok()?;
        for line in s.lines() {
            let lower = line.to_ascii_lowercase();
            if let Some(rest) = lower.strip_prefix("content-length:") {
                return rest.trim().parse().ok();
            }
        }
        None
    }

    fn no_content() -> Vec<u8> {
        b"HTTP/1.1 204 No Content\r\n\r\n".to_vec()
    }

    /// A `vmm.ping` 200 response advertising the given build version (e.g.
    /// "v52.0" or "v53.0"). Drives the send-migration version gate in the
    /// dispatch tests: the mock is sequence-based, so this is queued as the
    /// FIRST response because `dispatch_migration_send` pings before it
    /// sends.
    fn vmm_ping(build_version: &str) -> Vec<u8> {
        let body = format!(
            r#"{{"build_version":"{}","version":"{}","pid":4242}}"#,
            build_version,
            build_version.trim_start_matches('v')
        );
        let mut full =
            format!("HTTP/1.1 200 OK\r\nContent-Length: {}\r\n\r\n", body.len()).into_bytes();
        full.extend_from_slice(body.as_bytes());
        full
    }

    /// `vm.info` for a VM with no passed-through device: capture's first call.
    fn vm_info_no_devices() -> Vec<u8> {
        json_200(r#"{"state":"Running","config":{"devices":null}}"#)
    }

    fn json_200(body: &str) -> Vec<u8> {
        let mut full =
            format!("HTTP/1.1 200 OK\r\nContent-Length: {}\r\n\r\n", body.len()).into_bytes();
        full.extend_from_slice(body.as_bytes());
        full
    }

    #[tokio::test]
    async fn capture_refuses_vm_with_vfio_device_before_pausing() {
        // Only vm.info is answered: a pause or snapshot would hang the test.
        let server = MultiMockServer::spawn(vec![json_200(
            r#"{"state":"Running","config":{"devices":[{"id":"_vfio4","path":"/sys/bus/pci/devices/0000:01:00.0/"}]}}"#,
        )]);
        let dest_tmp = tempfile::tempdir().unwrap();
        let dest_url = tmp_dest_url(&dest_tmp, "gpu-snap");
        let stale = dest_tmp.path().join("gpu-snap");
        std::fs::create_dir_all(&stale).unwrap();
        std::fs::write(stale.join("keep"), b"x").unwrap();
        let action = capture_action(serde_json::json!({"destination_url": dest_url}));
        let err = dispatch(&action, &server.path).await.unwrap_err();
        assert!(err.contains("memory snapshot refused"), "got {}", err);
        assert!(err.contains("0000:01:00.0"), "got {}", err);
        let reqs = server.collect();
        assert_eq!(reqs.len(), 1);
        assert!(String::from_utf8_lossy(&reqs[0]).starts_with("GET /api/v1/vm.info "));
        // Refused before the destination was wiped.
        assert!(stale.join("keep").exists());
    }

    fn capture_action(args: serde_json::Value) -> PendingAction {
        PendingAction {
            kind: ActionKind::SnapshotCapture,
            id: "snap1-r42".to_string(),
            args,
        }
    }

    /// Build a destination_url whose path is inside a tempdir so the
    /// dispatch_capture mkdir step (added when CH started rejecting
    /// non-existent destination dirs at runtime) succeeds in tests
    /// without root permissions.
    fn tmp_dest_url(tmp: &tempfile::TempDir, sub: &str) -> String {
        use_snapshot_root(tmp);
        format!("file://{}/{}/", tmp.path().display(), sub)
    }

    /// Point capture's snapshot root at tmp for this test thread.
    fn use_snapshot_root(tmp: &tempfile::TempDir) {
        let root = format!("{}/", tmp.path().display());
        TEST_SNAPSHOT_ROOT.with(|r| *r.borrow_mut() = Some(root));
    }

    #[tokio::test]
    async fn capture_drives_pause_then_snapshot_then_resume() {
        // Three responses for three sequential calls.
        let server = MultiMockServer::spawn(vec![
            vm_info_no_devices(),
            no_content(),
            no_content(),
            no_content(),
        ]);
        let dest_tmp = tempfile::tempdir().unwrap();
        let dest_url = tmp_dest_url(&dest_tmp, "default-snap1");
        let action = capture_action(serde_json::json!({
            "destination_url": dest_url,
        }));
        let outcome = dispatch(&action, &server.path).await.unwrap();
        let reqs = server.collect();
        assert_eq!(reqs.len(), 4);
        assert!(String::from_utf8_lossy(&reqs[0]).starts_with("GET /api/v1/vm.info "));
        let r0 = String::from_utf8_lossy(&reqs[1]);
        let r1 = String::from_utf8_lossy(&reqs[2]);
        let r2 = String::from_utf8_lossy(&reqs[3]);
        assert!(r0.starts_with("PUT /api/v1/vm.pause "), "got {}", r0);
        assert!(r1.starts_with("PUT /api/v1/vm.snapshot "), "got {}", r1);
        // Snapshot body must carry the destination_url.
        let (_, body) = r1.split_once("\r\n\r\n").unwrap();
        let parsed: serde_json::Value = serde_json::from_str(body).unwrap();
        assert_eq!(parsed["destination_url"], dest_url);
        assert!(r2.starts_with("PUT /api/v1/vm.resume "), "got {}", r2);
        // pause_window_ms is set on success.
        assert!(outcome.pause_window_ms.is_some());
        let detail = outcome.detail.unwrap();
        assert!(detail.contains(&format!("captured to {}", dest_url)));
        assert!(detail.contains("resumed"));
        // mkdir created the destination directory.
        assert!(std::path::Path::new(dest_tmp.path())
            .join("default-snap1")
            .is_dir());
    }

    #[tokio::test]
    async fn capture_with_resume_after_snapshot_false_skips_resume() {
        // Only two responses — pause and snapshot. If dispatch tried a
        // third call (resume) the test would hang on accept; we cap
        // the test runtime via the action-handler's own timeout.
        let server = MultiMockServer::spawn(vec![vm_info_no_devices(), no_content(), no_content()]);
        let dest_tmp = tempfile::tempdir().unwrap();
        let action = capture_action(serde_json::json!({
            "destination_url": tmp_dest_url(&dest_tmp, "snap1"),
            "resume_after_snapshot": false,
        }));
        let outcome = dispatch(&action, &server.path).await.unwrap();
        let reqs = server.collect();
        assert_eq!(reqs.len(), 3);
        assert!(String::from_utf8_lossy(&reqs[1]).starts_with("PUT /api/v1/vm.pause "));
        assert!(String::from_utf8_lossy(&reqs[2]).starts_with("PUT /api/v1/vm.snapshot "));
        assert!(outcome.pause_window_ms.is_some());
        assert!(outcome
            .detail
            .as_deref()
            .unwrap_or("")
            .contains("left paused"));
    }

    #[tokio::test]
    async fn capture_attempts_resume_on_snapshot_failure() {
        // Pause ok, snapshot fails (4xx), then capture must still try
        // to resume so the VM doesn't sit Paused forever.
        let server = MultiMockServer::spawn(vec![
            vm_info_no_devices(),
            no_content(),
            b"HTTP/1.1 400 Bad Request\r\nContent-Length: 21\r\n\r\nVM not in Paused state"
                .to_vec(),
            no_content(),
        ]);
        let dest_tmp = tempfile::tempdir().unwrap();
        let action = capture_action(serde_json::json!({
            "destination_url": tmp_dest_url(&dest_tmp, "snap1"),
        }));
        let err = dispatch(&action, &server.path).await.unwrap_err();
        assert!(err.contains("snapshot:"), "got {}", err);
        let reqs = server.collect();
        assert_eq!(reqs.len(), 4, "must have attempted recovery resume");
        assert!(String::from_utf8_lossy(&reqs[3]).starts_with("PUT /api/v1/vm.resume "));
    }

    #[tokio::test]
    async fn capture_fails_on_pause_error_without_resume_attempt() {
        // Pause fails; we have no Paused VM to recover, so we must
        // NOT call resume — calling resume on a Running VM is a no-op
        // at CH but burns an API call we shouldn't make.
        let server = MultiMockServer::spawn(vec![
            vm_info_no_devices(),
            b"HTTP/1.1 500 Internal\r\nContent-Length: 0\r\n\r\n".to_vec(),
        ]);
        let dest_tmp = tempfile::tempdir().unwrap();
        let action = capture_action(serde_json::json!({
            "destination_url": tmp_dest_url(&dest_tmp, "snap1"),
        }));
        let err = dispatch(&action, &server.path).await.unwrap_err();
        assert!(err.contains("pause:"), "got {}", err);
        let reqs = server.collect();
        assert_eq!(reqs.len(), 2);
        assert!(String::from_utf8_lossy(&reqs[1]).starts_with("PUT /api/v1/vm.pause "));
    }

    #[tokio::test]
    async fn capture_creates_destination_dir_idempotently() {
        // Re-running the action handler with the same destination must
        // be a no-op on the directory (mkdir -p semantics): the dir
        // already exists, no error, snapshot proceeds.
        let server = MultiMockServer::spawn(vec![
            vm_info_no_devices(),
            no_content(),
            no_content(),
            no_content(),
        ]);
        let dest_tmp = tempfile::tempdir().unwrap();
        use_snapshot_root(&dest_tmp);
        let pre_existing = dest_tmp.path().join("preexisting");
        std::fs::create_dir_all(&pre_existing).unwrap();
        let dest_url = format!("file://{}/", pre_existing.display());
        let action = capture_action(serde_json::json!({"destination_url": dest_url}));
        dispatch(&action, &server.path).await.unwrap();
    }

    #[tokio::test]
    async fn capture_wipes_stale_files_in_destination() {
        // CH refuses to vm.snapshot when config.json / state.json /
        // memory-ranges already exist. The handler wipes the dir
        // before snapshotting so a stale prior attempt (cleanup
        // finalizer didn't fire, controller-driven retry, etc.)
        // doesn't block the new capture.
        let server = MultiMockServer::spawn(vec![
            vm_info_no_devices(),
            no_content(),
            no_content(),
            no_content(),
        ]);
        let dest_tmp = tempfile::tempdir().unwrap();
        use_snapshot_root(&dest_tmp);
        let snap_dir = dest_tmp.path().join("stale-snap");
        std::fs::create_dir_all(&snap_dir).unwrap();
        // Pre-populate with the three known CH outputs.
        std::fs::write(snap_dir.join("config.json"), b"{stale}").unwrap();
        std::fs::write(snap_dir.join("state.json"), b"{stale}").unwrap();
        std::fs::write(snap_dir.join("memory-ranges"), vec![0u8; 1024]).unwrap();
        let dest_url = format!("file://{}/", snap_dir.display());
        let action = capture_action(serde_json::json!({"destination_url": dest_url}));
        dispatch(&action, &server.path).await.unwrap();
        // Snapshot completed; mkdir-after-wipe gave CH a clean dir.
        // (CH itself is mocked here so it doesn't write files; the
        // assertion is that the wipe + mkdir didn't error.)
        assert!(snap_dir.is_dir());
        // The stale files we pre-populated are gone (wiped).
        assert!(!snap_dir.join("config.json").exists());
        assert!(!snap_dir.join("state.json").exists());
        assert!(!snap_dir.join("memory-ranges").exists());
    }

    // The snapshot root itself is refused before anything is wiped or the VM
    // is paused: every namespace's snapshots on the node live under it.
    #[tokio::test]
    async fn capture_refuses_the_snapshot_root_and_wipes_nothing() {
        let dest_tmp = tempfile::tempdir().unwrap();
        use_snapshot_root(&dest_tmp);
        let other = dest_tmp.path().join("other-tenant-snap");
        std::fs::create_dir_all(&other).unwrap();
        std::fs::write(other.join("state.json"), b"{}").unwrap();
        let action = capture_action(serde_json::json!({
            "destination_url": format!("file://{}/", dest_tmp.path().display()),
        }));
        let err = dispatch(&action, Path::new("/does/not/matter"))
            .await
            .unwrap_err();
        assert!(err.contains("destination_url must be"), "{err}");
        assert!(
            other.join("state.json").exists(),
            "another snapshot was wiped"
        );
    }

    #[tokio::test]
    async fn capture_args_missing_destination_url_is_error() {
        // No mock server needed — we fail before any API call.
        let action = capture_action(serde_json::json!({}));
        let err = dispatch(&action, Path::new("/does/not/matter"))
            .await
            .unwrap_err();
        assert!(err.contains("parse capture args"), "got {}", err);
    }

    #[tokio::test]
    async fn resume_action_calls_vm_resume() {
        let server = MultiMockServer::spawn(vec![no_content()]);
        let action = PendingAction {
            kind: ActionKind::SnapshotResume,
            id: "resume-1".to_string(),
            args: serde_json::Value::Null,
        };
        let outcome = dispatch(&action, &server.path).await.unwrap();
        let reqs = server.collect();
        assert_eq!(reqs.len(), 1);
        assert!(String::from_utf8_lossy(&reqs[0]).starts_with("PUT /api/v1/vm.resume "));
        assert_eq!(outcome.pause_window_ms, None);
    }

    #[tokio::test]
    async fn resume_action_propagates_4xx_from_ch() {
        let server = MultiMockServer::spawn(vec![
            b"HTTP/1.1 400 Bad Request\r\nContent-Length: 4\r\n\r\nnope".to_vec(),
        ]);
        let action = PendingAction {
            kind: ActionKind::SnapshotResume,
            id: "resume-1".to_string(),
            args: serde_json::Value::Null,
        };
        let err = dispatch(&action, &server.path).await.unwrap_err();
        assert!(err.contains("resume:"), "got {}", err);
    }

    // -------- Migration namespace decide() tests (PR-B) --------

    #[test]
    fn migration_no_action_annotation_is_idle() {
        let a = ann(&[]);
        assert_eq!(
            decide(&a, &MIGRATION_KEYS, None, None),
            ActionDecision::Idle
        );
    }

    #[test]
    fn migration_action_without_id_is_malformed() {
        let a = ann(&[(MIGRATION_ACTION_KEY, "send")]);
        match decide(&a, &MIGRATION_KEYS, None, None) {
            ActionDecision::RejectMalformed(_) => {}
            other => panic!("expected RejectMalformed, got {:?}", other),
        }
    }

    #[test]
    fn migration_send_without_ack_is_rejected() {
        // The Phase 2 plaintext-transport ack gate (S2 mitigation): a
        // migration action without `migration-phase2-unsafe-plaintext: ack`
        // is rejected at decide() time. The action-id IS present so the
        // controller can correlate the rejection.
        let a = ann(&[
            (MIGRATION_ACTION_KEY, "send"),
            (MIGRATION_ACTION_ID_KEY, "mig-001"),
        ]);
        match decide(&a, &MIGRATION_KEYS, None, None) {
            ActionDecision::RejectAckMissing {
                incoming_id,
                ack_key,
            } => {
                assert_eq!(incoming_id, "mig-001");
                assert_eq!(ack_key, MIGRATION_PHASE2_ACK_KEY);
            }
            other => panic!("expected RejectAckMissing, got {:?}", other),
        }
    }

    #[test]
    fn migration_send_with_invalid_ack_value_is_rejected() {
        // Anything other than the literal "ack" string is treated as
        // not-acked — including "true", "yes", empty string, etc.
        for invalid in ["", "true", "ACK", "yes", "1"] {
            let a = ann(&[
                (MIGRATION_ACTION_KEY, "send"),
                (MIGRATION_ACTION_ID_KEY, "mig-001"),
                (MIGRATION_PHASE2_ACK_KEY, invalid),
            ]);
            match decide(&a, &MIGRATION_KEYS, None, None) {
                ActionDecision::RejectAckMissing { .. } => {}
                other => panic!(
                    "expected RejectAckMissing for ack={:?}, got {:?}",
                    invalid, other
                ),
            }
        }
    }

    #[test]
    fn migration_send_with_ack_is_accepted() {
        let a = ann(&[
            (MIGRATION_ACTION_KEY, "send"),
            (MIGRATION_ACTION_ID_KEY, "mig-001"),
            (MIGRATION_PHASE2_ACK_KEY, "ack"),
        ]);
        match decide(&a, &MIGRATION_KEYS, None, None) {
            ActionDecision::Accept(p) => {
                assert_eq!(p.kind, ActionKind::MigrationSend);
                assert_eq!(p.id, "mig-001");
            }
            other => panic!("expected Accept, got {:?}", other),
        }
    }

    #[test]
    fn migration_cancel_with_ack_is_accepted() {
        let a = ann(&[
            (MIGRATION_ACTION_KEY, "cancel"),
            (MIGRATION_ACTION_ID_KEY, "mig-cancel-001"),
            (MIGRATION_PHASE2_ACK_KEY, "ack"),
        ]);
        match decide(&a, &MIGRATION_KEYS, None, None) {
            ActionDecision::Accept(p) => {
                assert_eq!(p.kind, ActionKind::MigrationCancel);
            }
            other => panic!("expected Accept, got {:?}", other),
        }
    }

    #[test]
    fn migration_cancel_bypasses_in_flight_gate() {
        // Cancel verbs bypass the RejectInFlight gate so they can
        // interrupt a running migration. Q1d-F2 documents that the
        // dst-kill is the cancel primitive — cancel must reach
        // dispatch even when receive is in flight.
        let a = ann(&[
            (MIGRATION_ACTION_KEY, "cancel"),
            (MIGRATION_ACTION_ID_KEY, "mig-cancel-001"),
            (MIGRATION_PHASE2_ACK_KEY, "ack"),
        ]);
        match decide(&a, &MIGRATION_KEYS, None, Some("mig-receive-999")) {
            ActionDecision::Accept(p) => {
                assert_eq!(p.kind, ActionKind::MigrationCancel);
            }
            other => panic!("cancel must bypass in-flight gate, got {:?}", other),
        }
    }

    #[test]
    fn migration_send_with_in_flight_other_id_is_rejected() {
        // Non-cancel verbs follow the normal RejectInFlight rule
        // even with ack present.
        let a = ann(&[
            (MIGRATION_ACTION_KEY, "send"),
            (MIGRATION_ACTION_ID_KEY, "mig-002"),
            (MIGRATION_PHASE2_ACK_KEY, "ack"),
        ]);
        match decide(&a, &MIGRATION_KEYS, None, Some("mig-001")) {
            ActionDecision::RejectInFlight {
                incoming_id,
                current_id,
            } => {
                assert_eq!(incoming_id, "mig-002");
                assert_eq!(current_id, "mig-001");
            }
            other => panic!("expected RejectInFlight, got {:?}", other),
        }
    }

    #[test]
    fn migration_idempotent_when_id_matches_last_completed() {
        let a = ann(&[
            (MIGRATION_ACTION_KEY, "send"),
            (MIGRATION_ACTION_ID_KEY, "mig-001"),
            (MIGRATION_PHASE2_ACK_KEY, "ack"),
        ]);
        match decide(&a, &MIGRATION_KEYS, Some("mig-001"), None) {
            ActionDecision::Idempotent { id } => assert_eq!(id, "mig-001"),
            other => panic!("expected Idempotent, got {:?}", other),
        }
    }

    #[test]
    fn parse_migration_verb_maps_known_and_unknown() {
        assert_eq!(parse_migration_verb("send"), ActionKind::MigrationSend);
        assert_eq!(
            parse_migration_verb("receive"),
            ActionKind::MigrationReceive
        );
        assert_eq!(parse_migration_verb("cancel"), ActionKind::MigrationCancel);
        assert_eq!(
            parse_migration_verb("cancel-send"),
            ActionKind::MigrationCancelSend
        );
        assert_eq!(
            parse_migration_verb("xyz"),
            ActionKind::Unknown("xyz".to_string())
        );
    }

    #[test]
    fn parse_identity_verb_maps_known_and_unknown() {
        assert_eq!(
            parse_identity_verb("regenerate"),
            ActionKind::IdentityRegenerate
        );
        assert_eq!(
            parse_identity_verb("xyz"),
            ActionKind::Unknown("xyz".to_string())
        );
    }

    #[test]
    fn parse_sandbox_verb_maps_known_and_unknown() {
        assert_eq!(parse_sandbox_verb("run"), ActionKind::SandboxExec);
        assert_eq!(
            parse_sandbox_verb("xyz"),
            ActionKind::Unknown("xyz".to_string())
        );
    }

    #[test]
    fn sandbox_keyset_no_ack_gate_and_accepts_run() {
        let a = ann(&[
            (SANDBOX_EXEC_ACTION_KEY, "run"),
            (SANDBOX_EXEC_ACTION_ID_KEY, "sbx-1"),
        ]);
        match decide(&a, &SANDBOX_KEYS, None, None) {
            ActionDecision::Accept(p) => {
                assert_eq!(p.kind, ActionKind::SandboxExec);
                assert_eq!(p.id, "sbx-1");
            }
            other => panic!("expected Accept, got {:?}", other),
        }
    }

    #[test]
    fn sandbox_exec_args_parse_argv_env_cwd() {
        let args: SandboxExecArgs = serde_json::from_str(
            r#"{"argv":["sh","-c","echo hi"],"env":["FOO=bar"],"cwd":"/tmp","timeoutSeconds":42}"#,
        )
        .unwrap();
        assert_eq!(args.argv, vec!["sh", "-c", "echo hi"]);
        assert_eq!(args.env, vec!["FOO=bar"]);
        assert_eq!(args.cwd, "/tmp");
        assert_eq!(args.timeout_seconds, Some(42));
    }

    #[test]
    fn sandbox_exec_args_carry_the_workload_user() {
        let args: SandboxExecArgs = serde_json::from_str(
            r#"{"argv":["/app"],"user":{"user":"65532","explicit":false,"noNewPrivs":true}}"#,
        )
        .unwrap();
        let u = args.user.unwrap();
        assert_eq!(u.user, "65532");
        assert!(!u.explicit && u.no_new_privs && !u.non_root);
    }

    #[test]
    fn sandbox_exec_args_carry_the_checkouts_probes() {
        // As the controller writes them (stampExecAction + probesIntent).
        let args: SandboxExecArgs = serde_json::from_str(
            r#"{"argv":["/srv"],"probes":{"readiness":{"kind":"http","port":3000,"path":"/healthz",
                "headers":[{"name":"X-Probe","value":"1"}],"initialDelaySeconds":2,"periodSeconds":5,
                "timeoutSeconds":1,"successThreshold":1,"failureThreshold":3}}}"#,
        )
        .unwrap();
        let probes = args.probes.expect("probes");
        let r = probes.readiness.expect("readiness");
        assert_eq!(
            (r.kind.as_str(), r.port, r.path.as_str()),
            ("http", 3000, "/healthz")
        );
        assert_eq!(r.headers[0].name, "X-Probe");
        assert_eq!(
            (
                r.initial_delay_seconds,
                r.period_seconds,
                r.failure_threshold
            ),
            (2, 5, 3)
        );
        assert!(probes.liveness.is_none());
        assert!(args.termination.is_none());
        let with_drain: SandboxExecArgs =
            serde_json::from_str(r#"{"argv":["/srv"],"termination":{"drainMs":5000}}"#).unwrap();
        assert_eq!(with_drain.termination.map(|t| t.drain_ms), Some(5000));
        // Args from before probes existed still parse.
        let old: SandboxExecArgs = serde_json::from_str(r#"{"argv":["/srv"]}"#).unwrap();
        assert!(old.probes.is_none());
    }

    #[test]
    fn identity_keyset_no_ack_gate_and_accepts_regenerate() {
        // Identity is a host<->guest vsock channel — no plaintext-ack gate.
        assert!(IDENTITY_KEYS.ack_key.is_none());
        let mut a = BTreeMap::new();
        a.insert(IDENTITY_ACTION_KEY.to_string(), "regenerate".to_string());
        a.insert(IDENTITY_ACTION_ID_KEY.to_string(), "id-1".to_string());
        a.insert(
            IDENTITY_ACTION_ARGS_KEY.to_string(),
            r#"{"items":["machineId"],"renewLease":true}"#.to_string(),
        );
        match decide(&a, &IDENTITY_KEYS, None, None) {
            ActionDecision::Accept(p) => {
                assert_eq!(p.kind, ActionKind::IdentityRegenerate);
                assert_eq!(p.id, "id-1");
            }
            other => panic!("expected Accept, got {:?}", other),
        }
    }

    #[test]
    fn migration_keyset_carries_ack_gate() {
        // Snapshot's KeySet has no ack gate; migration's does.
        // This is the structural signal that ack-gate enforcement is
        // namespace-specific and Phase 3 will turn it off when mTLS
        // lands.
        assert!(SNAPSHOT_KEYS.ack_key.is_none());
        assert_eq!(MIGRATION_KEYS.ack_key, Some(MIGRATION_PHASE2_ACK_KEY));
    }

    // --- Phase 3c PR 4: secured-mode (mTLS) ----------------------------

    #[test]
    fn plaintext_url_accepts_only_the_controllers_shape() {
        assert!(validate_plaintext_url("tcp:10.244.1.7:6789").is_ok());
        assert!(validate_plaintext_url("tcp:[fd00::7]:6789").is_ok());
        assert!(validate_plaintext_url("tcp:fd00::7:6789").is_ok());
        for bad in [
            "unix:/tmp/x.sock",
            "tcp:attacker.example.com:6789",
            "tcp:10.244.1.7:443",
            "tcp:127.0.0.1:6789",
            "tcp:0.0.0.0:6789",
            "tcp:10.244.1.7",
            "tcp:fd00::7:22",
            "tcp:::1:6789",
            "http://10.244.1.7:6789",
            "",
        ] {
            assert!(validate_plaintext_url(bad).is_err(), "{bad} accepted");
        }
    }

    #[test]
    fn secured_from_recognises_truthy_values() {
        assert!(secured_from(Some("1")));
        assert!(secured_from(Some("true")));
        assert!(!secured_from(Some("0")));
        assert!(!secured_from(Some("false")));
        assert!(!secured_from(Some("")));
        assert!(!secured_from(Some("yes")));
        assert!(!secured_from(None));
    }

    #[test]
    fn migration_keys_for_drops_ack_gate_when_secured() {
        // Plaintext: ack gate present. Secured: ack gate bypassed.
        assert_eq!(
            migration_keys_for(false).ack_key,
            Some(MIGRATION_PHASE2_ACK_KEY)
        );
        assert!(migration_keys_for(true).ack_key.is_none());
        // All other fields are untouched by the flip.
        assert_eq!(
            migration_keys_for(true).action_key,
            MIGRATION_KEYS.action_key
        );
        assert_eq!(migration_keys_for(true).namespace, MIGRATION_KEYS.namespace);
    }

    #[test]
    fn validate_loopback_url_accepts_loopback() {
        for url in [
            "tcp:127.0.0.1:6790",
            "tcp:127.5.5.5:6790",
            "tcp:localhost:6790",
            "tcp:[::1]:6790",
            "unix:/var/run/ch/migration.sock",
        ] {
            assert!(
                validate_loopback_url(url).is_ok(),
                "expected {} to be accepted as loopback",
                url
            );
        }
    }

    #[test]
    fn validate_loopback_url_rejects_remote_and_bad_scheme() {
        for url in [
            "tcp:1.2.3.4:6789",
            "tcp:10.0.0.9:6789",
            "tcp:example.com:6789",
            "tcp:[2001:db8::1]:6789",
            "http://127.0.0.1:6790",
        ] {
            let res = validate_loopback_url(url);
            assert!(res.is_err(), "expected {} to be rejected", url);
            // The rejection detail must NOT contain a connection_refused
            // token (the controller must not retry an S1 rejection).
            assert!(
                !res.unwrap_err().contains("connection_refused"),
                "S1 rejection detail must not look retryable: {}",
                url
            );
        }
    }

    #[test]
    fn migration_keyset_namespace_field() {
        assert_eq!(SNAPSHOT_KEYS.namespace, "snapshot");
        assert_eq!(MIGRATION_KEYS.namespace, "migration");
    }

    // -------- Sanitize_ch_error (S3 detail-string sanitization) --------

    #[test]
    fn sanitize_ch_error_categorizes_status_codes() {
        // The sanitizer must NOT pass through raw error bodies — only
        // category tokens. This protects against future failure modes
        // that could leak partial guest state through error strings
        // (S3 finding from the spike).
        assert_eq!(
            sanitize_ch_error("Status(ApiResponse { status: 400, body: ... })"),
            "bad_request"
        );
        assert_eq!(
            sanitize_ch_error("Status(ApiResponse { status: 500, body: ... })"),
            "internal_server_error"
        );
        assert_eq!(
            sanitize_ch_error("Connect { path: ..., source: ... }"),
            "connection_refused"
        );
        assert_eq!(
            sanitize_ch_error("Configure(...)"),
            "socket_configure_failed"
        );
        assert_eq!(sanitize_ch_error("Read(...)"), "transport_error");
        assert_eq!(sanitize_ch_error("Write(...)"), "transport_error");
        assert_eq!(sanitize_ch_error("Malformed(...)"), "malformed_response");
        assert_eq!(sanitize_ch_error("totally novel error"), "ch_error");
    }

    #[test]
    fn sanitize_ch_error_does_not_pass_through_payload() {
        // Defensive: even if a future ApiError variant carries an
        // unexpected structure, the sanitizer must return one of the
        // hardcoded categories. The output is a `&'static str` so by
        // construction no payload bytes can leak.
        let raw = "Status(ApiResponse { status: 503, body: [secret guest memory bytes] })";
        let category = sanitize_ch_error(raw);
        assert_eq!(category, "ch_status_error");
        assert!(!category.contains("secret"));
        assert!(!category.contains("body"));
    }

    // -------- Migration dispatch tests --------

    fn migration_send_action(args: serde_json::Value) -> PendingAction {
        PendingAction {
            kind: ActionKind::MigrationSend,
            id: "mig-001".to_string(),
            args,
        }
    }

    fn migration_receive_action(args: serde_json::Value) -> PendingAction {
        PendingAction {
            kind: ActionKind::MigrationReceive,
            id: "mig-recv-001".to_string(),
            args,
        }
    }

    #[tokio::test]
    async fn migration_send_returns_complete_when_ch_exits() {
        // Phase 2 spike Q1c: on CH <= v52 send-migration BLOCKS, and the
        // source CH auto-exits cleanly on success. The dispatch handler
        // probes vm_info once post-send; ConnectionRefused is the expected
        // outcome (CH gone).
        //
        // Sequence (mock is response-ordered): vmm.ping → v52 (pins the
        // single-probe blocking path), send-migration → 204, then the
        // vm_info probe finds the mock exhausted → Connect error → W1 gate
        // accepts as "CH gone clean".
        let server = MultiMockServer::spawn(vec![vmm_ping("v52.0"), no_content()]);
        let action = migration_send_action(serde_json::json!({ "target_url": "tcp:1.2.3.4:6789" }));
        let outcome = dispatch(&action, &server.path).await.unwrap();
        let detail = outcome.detail.unwrap();
        assert!(
            detail.contains("sent to tcp:1.2.3.4:6789"),
            "got {}",
            detail
        );
        assert!(outcome.pause_window_ms.is_some());
        // Source-side migration success verb per design §3.1.
        assert_eq!(outcome.success_status, Some("complete"));
    }

    #[tokio::test]
    async fn migration_send_v53_polls_until_source_exits() {
        // CH v53 (#8021): send-migration is non-blocking, so dispatch must
        // POLL vm.info rather than probe once. Sequence: vmm.ping → v53,
        // send-migration → 204 (accepted), then the first vm.info poll
        // finds the mock exhausted → Connect error → source gone →
        // Completed. Mirrors the hardware-confirmed v53 spike contract.
        let server = MultiMockServer::spawn(vec![vmm_ping("v53.0"), no_content()]);
        let action = migration_send_action(serde_json::json!({ "target_url": "tcp:1.2.3.4:6789" }));
        let outcome = dispatch(&action, &server.path).await.unwrap();
        assert!(outcome.detail.unwrap().contains("sent to tcp:1.2.3.4:6789"));
        // Same source-side success verb as the blocking path.
        assert_eq!(outcome.success_status, Some("complete"));
    }

    #[tokio::test]
    async fn migration_send_w1_violates_when_ch_still_running() {
        // W1 gate (load-bearing item C): if send_migration returns 0
        // but vm_info still reports state=Running, that's abnormal —
        // CH should have exited. Surface as failure with the
        // w1_violation category.
        let body = br#"{"config":{},"state":"Running"}"#;
        let info_response = format!("HTTP/1.1 200 OK\r\nContent-Length: {}\r\n\r\n", body.len());
        let mut info_full = info_response.into_bytes();
        info_full.extend_from_slice(body);
        // vmm.ping → v52 pins the single-probe path; then send-migration →
        // 204 and vm_info → 200 Running triggers the historic W1 violation.
        let server = MultiMockServer::spawn(vec![vmm_ping("v52.0"), no_content(), info_full]);
        let action = migration_send_action(serde_json::json!({ "target_url": "tcp:1.2.3.4:6789" }));
        let err = dispatch(&action, &server.path).await.unwrap_err();
        assert!(err.contains("w1_violation"), "got {}", err);
        assert!(err.contains("state=Running"), "got {}", err);
    }

    #[tokio::test]
    async fn migration_send_propagates_send_failure_with_sanitized_detail() {
        // F2/F3 in spike: send-migration fails when destination is
        // gone or network drops. The sanitizer converts the raw error
        // into a category token; raw bytes never reach the
        // status-detail annotation.
        // vmm.ping is consumed first (v52); send-migration then returns the
        // 500, which the sanitizer converts to a category token.
        let server = MultiMockServer::spawn(vec![
            vmm_ping("v52.0"),
            b"HTTP/1.1 500 Internal\r\nContent-Length: 25\r\n\r\nguest secret memory bytes"
                .to_vec(),
        ]);
        let action = migration_send_action(serde_json::json!({ "target_url": "tcp:1.2.3.4:6789" }));
        let err = dispatch(&action, &server.path).await.unwrap_err();
        assert!(err.contains("internal_server_error"), "got {}", err);
        // Critical: raw body bytes must not be in the error detail
        // (S3 sanitization invariant).
        assert!(
            !err.contains("guest secret memory bytes"),
            "raw body leaked into error: {}",
            err
        );
    }

    #[tokio::test]
    async fn migration_receive_post_dispatch_status_is_running_when_state_running() {
        // Phase 2 spike Q1c: destination CH auto-resumes after
        // receive-migration completes. The dispatch handler probes
        // vm_info post-receive and requires state=Running.
        //
        // Note: this asserts the POST-dispatch terminal status verb
        // (`outcome.success_status == Some("running")`, the
        // destination-side success verb per design §3.1). It is NOT
        // the Phase 3b pre-dispatch `receive-ready` annotation, which
        // is covered by pre_dispatch_status_receive_emits_receive_ready.
        // The test name was clarified in Phase 3b PR 1 Commit D to
        // make the distinction unambiguous.
        let body = br#"{"config":{},"state":"Running"}"#;
        let info_response = format!("HTTP/1.1 200 OK\r\nContent-Length: {}\r\n\r\n", body.len());
        let mut info_full = info_response.into_bytes();
        info_full.extend_from_slice(body);
        let server = MultiMockServer::spawn(vec![no_content(), info_full]);
        let action =
            migration_receive_action(serde_json::json!({ "listen_url": "tcp:0.0.0.0:6789" }));
        let outcome = dispatch(&action, &server.path).await.unwrap();
        let detail = outcome.detail.unwrap();
        assert!(
            detail.contains("received on tcp:0.0.0.0:6789"),
            "got {}",
            detail
        );
        // Destination-side migration success verb per design §3.1.
        assert_eq!(outcome.success_status, Some("running"));
    }

    #[tokio::test]
    async fn migration_receive_w1_violates_when_state_not_running() {
        // If receive_migration returns 0 but vm_info reports Paused
        // (or any non-Running state), the W1 gate fires.
        let body = br#"{"config":{},"state":"Paused"}"#;
        let info_response = format!("HTTP/1.1 200 OK\r\nContent-Length: {}\r\n\r\n", body.len());
        let mut info_full = info_response.into_bytes();
        info_full.extend_from_slice(body);
        let server = MultiMockServer::spawn(vec![no_content(), info_full]);
        let action =
            migration_receive_action(serde_json::json!({ "listen_url": "tcp:0.0.0.0:6789" }));
        let err = dispatch(&action, &server.path).await.unwrap_err();
        assert!(err.contains("w1_violation"), "got {}", err);
        assert!(err.contains("state=Paused"), "got {}", err);
    }

    // ─── Phase 3a D1 ─────────────────────────────────────────────────────────
    //
    // Cancel handler tests: the placeholder shipped in Phase 2 PR-B is
    // now the real SIGKILL-via-PID-file implementation. Tests cover the
    // failure paths that don't require a live CH child (no-pid-file,
    // unparseable pid, exe-symlink-mismatch). The actual SIGKILL path
    // is exercised by the D1 cluster integration test (manual demo
    // re-run in PR description) — unit-testing libc::kill against a
    // real process requires a fork+exec harness disproportionate to
    // the bug-surface of three lines of code.

    fn vm_info_response(state: &str) -> Vec<u8> {
        let body = format!(r#"{{"config":{{}},"state":"{}"}}"#, state);
        let mut full =
            format!("HTTP/1.1 200 OK\r\nContent-Length: {}\r\n\r\n", body.len()).into_bytes();
        full.extend_from_slice(body.as_bytes());
        full
    }

    fn cancel_action() -> PendingAction {
        PendingAction {
            kind: ActionKind::MigrationCancel,
            id: "cancel-1".to_string(),
            args: serde_json::Value::Null,
        }
    }

    // A destination whose receive has completed holds the only running copy
    // of the guest. The cancel must leave it alone, and write no status: a
    // `failed` for the cancel id would read as its acknowledgement.
    #[tokio::test]
    async fn migration_cancel_refuses_a_running_destination() {
        let server = MultiMockServer::spawn(vec![vm_info_response("Running")]);
        let outcome = dispatch(&cancel_action(), &server.path).await.unwrap();
        assert!(outcome.suppress_status, "refusal must write no status");
        assert!(
            outcome
                .detail
                .as_deref()
                .unwrap_or("")
                .contains("cancel refused"),
            "got {:?}",
            outcome.detail
        );
        // Only the state probe reached Cloud Hypervisor.
        assert_eq!(server.collect().len(), 1);
    }

    // Not running yet (still receiving, or no VM): the cancel goes ahead to
    // the kill, which here fails for want of a pid file -- the pre-existing
    // path.
    #[tokio::test]
    async fn migration_cancel_proceeds_when_the_destination_is_not_running() {
        let server = MultiMockServer::spawn(vec![vm_info_response("Paused")]);
        let err = dispatch(&cancel_action(), &server.path).await.unwrap_err();
        assert!(err.contains("cancel kill failed"), "got {}", err);
    }

    #[tokio::test]
    async fn migration_cancel_no_pid_file_is_error() {
        // No `<runtime_dir>/ch.pid` (CH never started, or the
        // launcher failed to write the pid file). Cancel returns
        // an error; controller falls back to kubectl delete pod.
        let tmp = tempfile::tempdir().unwrap();
        let api_socket = tmp.path().join("ch.sock");
        let action = PendingAction {
            kind: ActionKind::MigrationCancel,
            id: "mig-cancel-no-pid".to_string(),
            args: serde_json::Value::Null,
        };
        let err = dispatch(&action, &api_socket).await.unwrap_err();
        assert!(
            err.starts_with("cancel kill failed:"),
            "expected cancel-kill-failed prefix, got {}",
            err
        );
        assert!(err.contains("ch.pid"), "got {}", err);
    }

    #[tokio::test]
    async fn migration_cancel_unparseable_pid_is_error() {
        // Garbage in ch.pid (corrupted file, race with launcher
        // truncating it). Cancel returns an error.
        let tmp = tempfile::tempdir().unwrap();
        std::fs::write(tmp.path().join("ch.pid"), "not-a-pid").unwrap();
        let api_socket = tmp.path().join("ch.sock");
        let action = PendingAction {
            kind: ActionKind::MigrationCancel,
            id: "mig-cancel-bad-pid".to_string(),
            args: serde_json::Value::Null,
        };
        let err = dispatch(&action, &api_socket).await.unwrap_err();
        assert!(err.contains("parse pid"), "got {}", err);
    }

    #[tokio::test]
    async fn migration_cancel_pid_reuse_check_rejects_unrelated_process() {
        // ch.pid points at a real PID but it's not cloud-hypervisor
        // (PID reuse: the receiver CH already exited and the kernel
        // reassigned the PID). The /proc/<pid>/exe check catches it
        // before the SIGKILL fires. Use the test process's own PID,
        // whose /proc/<pid>/exe basename is the test binary, NOT
        // cloud-hypervisor.
        let tmp = tempfile::tempdir().unwrap();
        let our_pid = std::process::id();
        std::fs::write(tmp.path().join("ch.pid"), our_pid.to_string()).unwrap();
        let api_socket = tmp.path().join("ch.sock");
        let action = PendingAction {
            kind: ActionKind::MigrationCancel,
            id: "mig-cancel-reuse".to_string(),
            args: serde_json::Value::Null,
        };
        let err = dispatch(&action, &api_socket).await.unwrap_err();
        assert!(err.starts_with("cancel kill failed:"), "got {}", err);
        assert!(
            err.contains("expected cloud-hypervisor"),
            "expected exe-mismatch reason, got {}",
            err
        );
        // Critically: the test process is still alive (we did NOT
        // SIGKILL ourselves). If the verify step were skipped, this
        // test would terminate with SIGKILL instead of asserting.
    }

    #[test]
    fn read_ch_pid_strips_trailing_newline() {
        let tmp = tempfile::tempdir().unwrap();
        let p = tmp.path().join("ch.pid");
        // launch.rs writes pid via write(&p, pid.to_string()) — no
        // trailing newline. Operators or tooling editing the file
        // may add one; trim() handles both.
        std::fs::write(&p, "12345\n").unwrap();
        assert_eq!(read_ch_pid(&p).unwrap(), 12345);
        std::fs::write(&p, "67890").unwrap();
        assert_eq!(read_ch_pid(&p).unwrap(), 67890);
    }

    #[test]
    fn verify_pid_is_cloud_hypervisor_rejects_self() {
        // /proc/self/exe basename is the test binary, NOT
        // cloud-hypervisor. Defense-in-depth check rejects.
        let our_pid = std::process::id() as i32;
        let err = verify_pid_is_cloud_hypervisor(our_pid).unwrap_err();
        assert!(err.contains("expected cloud-hypervisor"), "got {}", err);
    }

    #[test]
    fn verify_pid_is_cloud_hypervisor_rejects_dead_pid() {
        // PID 1 in a non-init namespace would be /sbin/init or
        // similar; we use a pid that almost certainly doesn't exist
        // (max u16 + 1). readlink fails; the verify step returns
        // err — caller treats as cancel failure.
        let err = verify_pid_is_cloud_hypervisor(99_999_999).unwrap_err();
        assert!(err.contains("readlink"), "got {}", err);
    }

    // ─── Phase 3a D2 watchdog ──────────────────────────────────────────────────

    #[test]
    fn watchdog_skips_when_no_action_id() {
        // No active migration; CH may have died for unrelated reasons
        // (eg pod-shutdown after a graceful stop). Nothing to fail.
        let a = ann(&[]);
        match decide_watchdog(&a, "code=1") {
            WatchdogDecision::Skip(reason) => {
                assert!(
                    reason.contains("no active migration-action-id"),
                    "got {}",
                    reason
                );
            }
            other => panic!("expected Skip, got {:?}", other),
        }
    }

    #[test]
    fn watchdog_skips_when_action_id_is_empty_string() {
        // Annotation present but empty — same as absent for our purposes.
        let a = ann(&[(MIGRATION_ACTION_ID_KEY, "")]);
        match decide_watchdog(&a, "code=1") {
            WatchdogDecision::Skip(_) => {}
            other => panic!("expected Skip, got {:?}", other),
        }
    }

    #[test]
    fn watchdog_skips_when_terminal_failed_already_present_for_same_id() {
        // D1 race winner: D1's cancel handler returned Err, the action
        // loop wrote `migration-status: failed` paired with CANCEL_ID
        // before CH's child.wait() unblocked in main.rs. D2's watchdog
        // observes the existing terminal failure and skips, preserving
        // write-once semantics so the controller sees D1's "cancelled"
        // detail rather than D2's "destination listener exited
        // abnormally".
        let a = ann(&[
            (MIGRATION_ACTION_ID_KEY, "mig-cancel-001"),
            (MIGRATION_STATUS_KEY, "failed"),
            (MIGRATION_STATUS_ID_KEY, "mig-cancel-001"),
            (MIGRATION_STATUS_DETAIL_KEY, "cancelled"),
        ]);
        match decide_watchdog(&a, "code=signal:9") {
            WatchdogDecision::Skip(reason) => {
                assert!(reason.contains("terminal failed"), "got {}", reason);
            }
            other => panic!("expected Skip, got {:?}", other),
        }
    }

    #[test]
    fn watchdog_acknowledges_a_pending_cancel() {
        // The receiver died under a cancel: the watchdog's write must be the
        // acknowledgement the controller matches (failed + the cancel's id +
        // "cancelled" in the detail), since swiftletd may exit before the
        // action loop writes its own.
        let mut a = BTreeMap::new();
        a.insert(MIGRATION_ACTION_KEY.to_string(), "cancel".to_string());
        a.insert(MIGRATION_ACTION_ID_KEY.to_string(), "cxl-9".to_string());
        a.insert(MIGRATION_STATUS_KEY.to_string(), "running".to_string());
        a.insert(MIGRATION_STATUS_ID_KEY.to_string(), "cxl-9".to_string());
        match decide_watchdog(&a, "signal:9") {
            WatchdogDecision::WriteFailed { action_id, detail } => {
                assert_eq!(action_id, "cxl-9");
                assert!(detail.contains(CANCELLED), "detail: {}", detail);
            }
            other => panic!("expected WriteFailed, got {:?}", other),
        }
    }

    #[test]
    fn watchdog_writes_failed_when_no_status_yet() {
        // CH died abnormally before any status was written for the
        // current action (eg listener crash before recv-accept).
        // Watchdog writes failed paired with the action-id.
        let a = ann(&[(MIGRATION_ACTION_ID_KEY, "mig-recv-042")]);
        match decide_watchdog(&a, "code=1") {
            WatchdogDecision::WriteFailed { action_id, detail } => {
                assert_eq!(action_id, "mig-recv-042");
                assert!(detail.contains("destination listener exited abnormally"));
                assert!(detail.contains("code=1"));
            }
            other => panic!("expected WriteFailed, got {:?}", other),
        }
    }

    #[test]
    fn watchdog_writes_failed_when_intermediate_running_for_same_id() {
        // recv accepted by action loop ("running" intermediate written),
        // CH died mid-receive. No terminal status yet → watchdog writes
        // failed. Note: dispatch_migration_receive's success path also
        // writes `running` as success_status; D2 cannot disambiguate
        // intermediate from terminal-success "running", so D2 will
        // also fire post-success-then-CH-death — operationally correct
        // because the dst guest is now dead.
        let a = ann(&[
            (MIGRATION_ACTION_ID_KEY, "mig-recv-042"),
            (MIGRATION_STATUS_KEY, "running"),
            (MIGRATION_STATUS_ID_KEY, "mig-recv-042"),
        ]);
        match decide_watchdog(&a, "signal:9") {
            WatchdogDecision::WriteFailed { action_id, .. } => {
                assert_eq!(action_id, "mig-recv-042");
            }
            other => panic!("expected WriteFailed, got {:?}", other),
        }
    }

    #[test]
    fn watchdog_writes_failed_when_terminal_failed_was_for_different_id() {
        // Status carries a stale terminal from a prior migration
        // attempt (different action-id). The current action has no
        // matching terminal status; watchdog writes failed for the
        // current action-id.
        let a = ann(&[
            (MIGRATION_ACTION_ID_KEY, "mig-recv-002"),
            (MIGRATION_STATUS_KEY, "failed"),
            (MIGRATION_STATUS_ID_KEY, "mig-recv-001"),
            (MIGRATION_STATUS_DETAIL_KEY, "stale"),
        ]);
        match decide_watchdog(&a, "code=137") {
            WatchdogDecision::WriteFailed { action_id, .. } => {
                assert_eq!(action_id, "mig-recv-002");
            }
            other => panic!("expected WriteFailed, got {:?}", other),
        }
    }

    #[test]
    fn watchdog_writes_failed_when_terminal_complete_was_for_same_id() {
        // Source-side success status ("complete") for the same id.
        // For dst-side D2 this case is implausible (dst writes
        // "running" not "complete"), but defensively the watchdog
        // would fire because the skip rule only matches "failed",
        // not "complete". A successful-then-CH-death event surfaces
        // as a NEW failure; the controller's interpretation is that
        // the migration succeeded then the dst guest died.
        let a = ann(&[
            (MIGRATION_ACTION_ID_KEY, "mig-recv-007"),
            (MIGRATION_STATUS_KEY, "complete"),
            (MIGRATION_STATUS_ID_KEY, "mig-recv-007"),
        ]);
        match decide_watchdog(&a, "code=1") {
            WatchdogDecision::WriteFailed { action_id, .. } => {
                assert_eq!(action_id, "mig-recv-007");
            }
            other => panic!("expected WriteFailed, got {:?}", other),
        }
    }

    #[tokio::test]
    async fn migration_send_args_missing_target_url_is_error() {
        let action = migration_send_action(serde_json::json!({}));
        let err = dispatch(&action, Path::new("/does/not/matter"))
            .await
            .unwrap_err();
        assert!(err.contains("parse migration_send args"), "got {}", err);
    }

    #[tokio::test]
    async fn migration_receive_args_missing_listen_url_is_error() {
        let action = migration_receive_action(serde_json::json!({}));
        let err = dispatch(&action, Path::new("/does/not/matter"))
            .await
            .unwrap_err();
        assert!(err.contains("parse migration_receive args"), "got {}", err);
    }

    // ─── Phase 3a D3 ─────────────────────────────────────────────────────────
    //
    // Args-parsing tests for the new `guest_ip` field. The actual
    // `propagate_guest_ip_annotation` kube write is exercised by the
    // cluster integration test in the manual demo re-run at PR close
    // — unit-testing it would need a kube client mock and POD_*
    // env-var harness disproportionate to a 50-line reuse of the
    // lease.rs pattern.

    // ─── W16 (Phase 3a PR 1 cluster walkthrough finding) ─────────────
    //
    // Cluster walkthrough surfaced that swiftletd-on-dst's receiver-mode
    // never flips the SwiftGuest's GuestRunning condition to True after
    // receive_migration completes successfully. The
    // `report_guest_running_post_receive` helper added in
    // `dispatch_migration_receive`'s success branch closes the gap.
    //
    // The kube-write path follows the same pattern as
    // propagate_guest_ip_annotation (D3): real kube client +
    // POD_NAMESPACE/POD_NAME env reads + best-effort patch. Cluster
    // integration validates the side effect; unit-testing the kube
    // write would need a kube-client mock harness disproportionate to
    // the 30-line helper.
    //
    // The pure-function piece (label extraction) IS unit-testable:

    // ─── W22 (PR #46 follow-up cluster re-walkthrough) ──────────────
    //
    // Cluster re-walkthrough Scenario 8 surfaced a race between
    // swiftletd-on-src's post-CH-exit VmStopped write and
    // swiftletd-on-dst's W16 GuestRunning=True write. Both target the
    // same SwiftGuest condition; last-write-wins. In S1 happy path
    // dst typically wins (lucky timing); in S8 cancel-during-Resuming
    // src wins because cancel-induced apiserver activity reorders
    // things, leaving the SwiftGuest stuck at GuestRunning=False.
    //
    // The fix: when dispatch_migration_send completes cleanly (W1
    // gate verifies CH is gone post-send), set
    // MIGRATION_SEND_COMPLETED=true. main.rs's post-launch path
    // checks the flag via migration_send_completed_clean() and
    // suppresses the VmStopped report; dst's W16 write becomes the
    // authoritative post-migration state.
    //
    // The full kube-write race is exercised by the cluster re-
    // walkthrough; the unit-testable surface is the flag's
    // behavior.

    // Serialization: the static AtomicBool is process-wide, so tests
    // that mutate it must serialize. Using #[serial_test] would add
    // a dependency; for two tests we sequence via a small helper.

    #[test]
    fn migration_send_completed_clean_default_false() {
        // The flag default is false. Don't mutate; just check the
        // initial-state contract (other W22 tests reset the flag
        // after their assertion).
        // Note: if a prior test leaked state, this assertion catches
        // the regression — the flag must not be set until a real
        // dispatch_migration_send success.
        // We can't unconditionally assert false here because test
        // ordering is undefined; instead we test the helper as a
        // pure read of the AtomicBool's current value, against an
        // explicit set/clear in the same test.
        // First: explicit clear, then read should be false.
        MIGRATION_SEND_COMPLETED.store(false, Ordering::SeqCst);
        assert!(!migration_send_completed_clean());
    }

    #[test]
    fn migration_send_completed_clean_after_set_true() {
        MIGRATION_SEND_COMPLETED.store(true, Ordering::SeqCst);
        assert!(migration_send_completed_clean());
        // Reset so other tests see the default.
        MIGRATION_SEND_COMPLETED.store(false, Ordering::SeqCst);
    }

    // ─── W23 (PR #46 follow-up cluster re-walkthrough, post-W22) ────
    //
    // Cluster re-walkthrough Scenarios 1+8 against the W22 image
    // (sha-8dd1a51) showed src pod's migration-status stuck at
    // "running" because main exited before the action loop's
    // terminal-status write landed. W23 adds graceful shutdown
    // signaling: action loop fires Notify after the terminal
    // write returns; main awaits with 10s bounded timeout before
    // exiting on the W22 success path.
    //
    // Unit-testable surface: the Notify primitive's signal-receive
    // and timeout-expiry contracts. The full kube-write-then-signal
    // shutdown flow is exercised by the cluster re-walkthrough.

    #[tokio::test]
    async fn w23_signal_received_within_timeout() {
        // Two threads (or in this case, two tokio tasks) sharing the
        // singleton Notify: one fires notify_one shortly; the other
        // awaits .notified() with a 10s bound. The await must
        // complete via signal, NOT timeout.
        let signal = migration_send_terminal_signal();
        let firer_signal = signal.clone();
        tokio::spawn(async move {
            tokio::time::sleep(Duration::from_millis(50)).await;
            firer_signal.notify_one();
        });
        let result = tokio::time::timeout(Duration::from_secs(10), signal.notified()).await;
        assert!(result.is_ok(), "signal must be received within 10s timeout");
    }

    #[tokio::test]
    async fn w23_signal_timeout_path_returns_err() {
        // No firer; ensure timeout fires after a short bound.
        // Use a *fresh* Notify (not the singleton) since the
        // singleton may have a stored permit from prior tests.
        let fresh = Arc::new(Notify::new());
        let result = tokio::time::timeout(Duration::from_millis(100), fresh.notified()).await;
        assert!(
            result.is_err(),
            "timeout-expiry path must return Err (Elapsed)"
        );
    }

    // An earlier send on the pod failed or was cancelled and fired the
    // signal with nobody waiting, leaving a permit. It must not release
    // main when a later send completes: main waits for that send's own
    // write (lab validation of v0.15.0, D9).
    #[tokio::test]
    async fn w23_stale_permit_from_an_earlier_send_does_not_release_main() {
        let flag = AtomicBool::new(false);
        let signal = Notify::new();
        signal.notify_one();
        assert!(
            !wait_for_flag(&flag, &signal, Duration::from_millis(200)).await,
            "a stale permit released main before the completed send's write"
        );
    }

    #[tokio::test]
    async fn w23_released_by_the_completed_sends_write() {
        let flag = Arc::new(AtomicBool::new(false));
        let signal = Arc::new(Notify::new());
        signal.notify_one(); // stale, from an earlier send
        let (f, s) = (flag.clone(), signal.clone());
        tokio::spawn(async move {
            tokio::time::sleep(Duration::from_millis(50)).await;
            f.store(true, Ordering::SeqCst);
            s.notify_one();
        });
        assert!(
            wait_for_flag(&flag, &signal, Duration::from_secs(10)).await,
            "the completed send's write must release main"
        );
    }

    // The write can land before main starts waiting.
    #[tokio::test]
    async fn w23_write_before_the_wait_releases_main_at_once() {
        let flag = AtomicBool::new(true);
        let signal = Notify::new();
        assert!(wait_for_flag(&flag, &signal, Duration::from_millis(200)).await);
    }

    #[tokio::test]
    async fn w23_signal_idempotent_notify_one_before_notified() {
        // Notify semantics: notify_one before notified stores at
        // most one permit; the next notified() wakes immediately.
        // This is the load-bearing property for the W23 contract:
        // if the action loop fires before main awaits, main still
        // wakes promptly.
        let fresh = Arc::new(Notify::new());
        fresh.notify_one();
        // Second notify_one is benign (still at most one permit).
        fresh.notify_one();
        let result = tokio::time::timeout(Duration::from_millis(100), fresh.notified()).await;
        assert!(
            result.is_ok(),
            "notify_one before notified must wake the next notified() call"
        );
    }

    #[test]
    fn extract_guest_name_from_labels_returns_value_when_present() {
        use std::collections::BTreeMap;
        let mut labels = BTreeMap::new();
        labels.insert(
            "swift.kubeswift.io/guest".to_string(),
            "faas-s2".to_string(),
        );
        labels.insert("kubeswift.io/migration".to_string(), "s2-mig".to_string());
        assert_eq!(
            extract_guest_name_from_labels(Some(&labels)),
            Some("faas-s2".to_string())
        );
    }

    #[test]
    fn extract_guest_name_from_labels_returns_none_when_missing() {
        use std::collections::BTreeMap;
        let labels = BTreeMap::new();
        assert_eq!(extract_guest_name_from_labels(Some(&labels)), None);
    }

    #[test]
    fn extract_guest_name_from_labels_returns_none_when_labels_absent() {
        assert_eq!(extract_guest_name_from_labels(None), None);
    }

    #[test]
    fn extract_guest_name_from_labels_returns_none_when_value_empty() {
        use std::collections::BTreeMap;
        let mut labels = BTreeMap::new();
        labels.insert("swift.kubeswift.io/guest".to_string(), "".to_string());
        assert_eq!(extract_guest_name_from_labels(Some(&labels)), None);
    }

    #[test]
    fn migration_receive_args_parses_with_guest_ip() {
        // Phase 3a controller-mediated path: controller forwards the
        // src pod's existing kubeswift.io/guest-ip annotation into
        // migration-action-args.guest_ip.
        let raw = serde_json::json!({
            "listen_url": "tcp:0.0.0.0:6789",
            "guest_ip": "192.168.99.42",
        });
        let parsed: MigrationReceiveArgs = serde_json::from_value(raw).unwrap();
        assert_eq!(parsed.listen_url, "tcp:0.0.0.0:6789");
        assert_eq!(parsed.guest_ip.as_deref(), Some("192.168.99.42"));
    }

    #[test]
    fn migration_receive_args_parses_without_guest_ip() {
        // Phase 2 manual-path / pre-D3 callers don't set guest_ip;
        // the field is `#[serde(default)]` so absence parses as
        // None and the propagation step skips with a benign log.
        let raw = serde_json::json!({"listen_url": "tcp:0.0.0.0:6789"});
        let parsed: MigrationReceiveArgs = serde_json::from_value(raw).unwrap();
        assert_eq!(parsed.guest_ip, None);
    }

    #[test]
    fn migration_receive_args_with_explicit_null_guest_ip_is_none() {
        // JSON null also parses as None (consistent with default).
        let raw = serde_json::json!({
            "listen_url": "tcp:0.0.0.0:6789",
            "guest_ip": null,
        });
        let parsed: MigrationReceiveArgs = serde_json::from_value(raw).unwrap();
        assert_eq!(parsed.guest_ip, None);
    }

    #[test]
    fn d3_security_s1_tag_present_at_args_read_site() {
        // Phase 3b's grep-and-delete sweep keys on the literal
        // string `SECURITY-S1` in the swiftletd source. This test
        // pins that the marker is present at the D3 args-read site
        // so a refactor that drops the comment doesn't silently
        // remove the Phase 3b audit signal.
        let source = include_str!("action.rs");
        let count = source.matches("SECURITY-S1").count();
        assert!(
            count >= 3,
            "expected ≥3 SECURITY-S1 markers (D3 args struct + send + receive read sites), found {}",
            count
        );
        // Confirm D3-specific marker text is intact.
        assert!(
            source.contains("// SECURITY-S1: guest_ip is read"),
            "D3 SECURITY-S1 marker text missing or renamed; Phase 3b grep-and-delete sweep depends on it"
        );
    }
}

/// The action loop's scheduling: dispatches run off the loop, a cancel
/// interrupts a receive, and everything else waits its turn. Driven through
/// `handle_namespace` and `finish` with a fake dispatcher (gated per action
/// id) and a status writer that records instead of patching the pod.
#[cfg(test)]
mod loop_tests {
    use super::is_successor;

    // A launcher replaced by another pod of the same name must not act on it.
    #[test]
    fn successor_is_another_uid_under_the_same_name() {
        let mut own = None;
        assert!(
            !is_successor(&mut own, Some("a")),
            "the first pod read is our own"
        );
        assert_eq!(own.as_deref(), Some("a"));
        assert!(!is_successor(&mut own, Some("a")));
        assert!(!is_successor(&mut own, None), "no UID is no evidence");
        assert!(is_successor(&mut own, Some("b")));
        assert_eq!(own.as_deref(), Some("a"), "our own UID is kept");
    }

    use super::*;
    use std::cell::RefCell;
    use std::collections::HashMap;
    use std::sync::Mutex;

    type Gate = std::sync::mpsc::Sender<Result<ActionOutcome, String>>;

    fn gates(
    ) -> &'static Mutex<HashMap<String, std::sync::mpsc::Receiver<Result<ActionOutcome, String>>>>
    {
        static GATES: OnceLock<
            Mutex<HashMap<String, std::sync::mpsc::Receiver<Result<ActionOutcome, String>>>>,
        > = OnceLock::new();
        GATES.get_or_init(|| Mutex::new(HashMap::new()))
    }

    /// The dispatch of action `id` blocks until the returned sender says
    /// how it ends. Ids are unique per test, so tests do not share gates.
    fn gate(id: &str) -> Gate {
        let (tx, rx) = std::sync::mpsc::channel();
        gates().lock().unwrap().insert(id.to_string(), rx);
        tx
    }

    /// Every action the fake dispatcher started, in order. Dispatches run on
    /// their own threads, so this is a process-wide list; test ids are unique.
    fn started() -> &'static Mutex<Vec<String>> {
        static STARTED: OnceLock<Mutex<Vec<String>>> = OnceLock::new();
        STARTED.get_or_init(Default::default)
    }

    /// How many times the action `id` was dispatched.
    fn dispatched(id: &str) -> usize {
        started()
            .lock()
            .unwrap()
            .iter()
            .filter(|s| *s == id)
            .count()
    }

    fn fake_dispatch(p: &PendingAction, _: &Path) -> Result<ActionOutcome, String> {
        started().lock().unwrap().push(p.id.clone());
        let rx = gates().lock().unwrap().remove(&p.id);
        match rx {
            Some(rx) => rx
                .recv()
                .unwrap_or_else(|_| Err("gate dropped".to_string())),
            None => Ok(ActionOutcome::detail("done")),
        }
    }

    thread_local! {
        static WRITES: RefCell<Vec<(String, &'static str, Option<String>)>> = const { RefCell::new(Vec::new()) };
        /// The next this many status writes fail, unrecorded.
        static FAIL_WRITES: RefCell<usize> = const { RefCell::new(0) };
    }

    fn record<'a>(
        _: &'a Client,
        _: &'a str,
        _: &'a str,
        id: &'a str,
        status: StatusKind,
        detail: Option<&'a str>,
        _: Option<u64>,
    ) -> std::pin::Pin<Box<dyn std::future::Future<Output = Result<(), kube::Error>> + Send + 'a>>
    {
        let fail = FAIL_WRITES.with(|f| {
            let mut f = f.borrow_mut();
            let fail = *f > 0;
            *f = f.saturating_sub(1);
            fail
        });
        if fail {
            return Box::pin(async { Err(kube::Error::Service("scripted write failure".into())) });
        }
        WRITES.with(|w| {
            w.borrow_mut()
                .push((id.to_string(), status.as_str(), detail.map(String::from)))
        });
        Box::pin(async { Ok(()) })
    }

    fn recorder(_: Ns) -> StatusWriter {
        record
    }

    /// A `cancel-send`'s result, recorded with the status writes as
    /// `cancel-result:<result>` so their order shows.
    pub(super) fn record_cancel_result(id: &str, result: &'static str, detail: &str) {
        let kind: &'static str = match result {
            "requested" => "cancel-result:requested",
            "not-active" => "cancel-result:not-active",
            _ => "cancel-result:failed",
        };
        WRITES.with(|w| {
            w.borrow_mut()
                .push((id.to_string(), kind, Some(detail.to_string())))
        });
    }

    fn writes() -> Vec<(String, &'static str, Option<String>)> {
        WRITES.with(|w| w.borrow().clone())
    }

    struct Rig {
        client: Client,
        dispatcher: Dispatch,
        done: tokio::sync::mpsc::UnboundedReceiver<Completion>,
        state: ActionState,
        socket: PathBuf,
    }

    impl Rig {
        fn new() -> Self {
            WRITES.with(|w| w.borrow_mut().clear());
            let config = kube::Config::new("http://127.0.0.1:1".parse().unwrap());
            let (tx, rx) = tokio::sync::mpsc::unbounded_channel();
            Rig {
                client: Client::try_from(config).unwrap(),
                dispatcher: Dispatch {
                    done: tx,
                    run: fake_dispatch,
                },
                done: rx,
                state: ActionState::default(),
                socket: PathBuf::from("/nonexistent/ch.sock"),
            }
        }

        /// One tick for namespace `ns` against annotations naming `verb`/`id`.
        async fn tick(&mut self, ns: Ns, verb: &str, id: &str) {
            let keys = match ns {
                Ns::Snapshot => SNAPSHOT_KEYS,
                Ns::Migration => migration_keys_for(true),
                Ns::Identity => IDENTITY_KEYS,
                Ns::Sandbox => SANDBOX_KEYS,
            };
            let mut annotations = BTreeMap::new();
            annotations.insert(keys.action_key.to_string(), verb.to_string());
            annotations.insert(keys.action_id_key.to_string(), id.to_string());
            let blocking = self.state.blocking(ns);
            handle_namespace(
                &self.client,
                "ns",
                "pod",
                &self.socket,
                ns,
                self.state.ns_mut(ns),
                &keys,
                &annotations,
                record,
                blocking.as_deref(),
                &self.dispatcher,
            )
            .await;
        }

        /// Wait for the next dispatch to finish and settle it.
        async fn settle(&mut self) -> Completion {
            let done = tokio::time::timeout(Duration::from_secs(5), self.done.recv())
                .await
                .expect("a dispatch finished")
                .expect("channel open");
            let seen = Completion {
                ns: done.ns,
                slot: done.slot,
                pending: done.pending.clone(),
                result: done.result.clone(),
            };
            finish(&self.client, "ns", "pod", &mut self.state, done, recorder).await;
            seen
        }

        fn nothing_pending(&mut self) -> bool {
            self.done.try_recv().is_err()
        }
    }

    // The loop no longer waits on a dispatch: a receive that lasts the whole
    // migration returns control at once, still recorded as in flight.
    #[tokio::test]
    async fn a_running_receive_does_not_hold_the_loop() {
        let mut rig = Rig::new();
        let _receive = gate("rcv-hold");
        tokio::time::timeout(
            Duration::from_secs(1),
            rig.tick(Ns::Migration, "receive", "rcv-hold"),
        )
        .await
        .expect("tick returned while the receive runs");
        assert_eq!(
            rig.state
                .migration
                .in_flight
                .as_ref()
                .map(|p| p.id.as_str()),
            Some("rcv-hold")
        );
        assert_eq!(
            writes(),
            vec![("rcv-hold".to_string(), "receive-ready", None)]
        );
    }

    // A cancel reaches the receive it cancels. Its failed/cancelled status is
    // the acknowledgement the controller waits for, and the interrupted
    // receive's own failure, arriving after, does not replace it.
    #[tokio::test]
    async fn a_cancel_interrupts_a_receive_and_its_acknowledgement_stands() {
        let mut rig = Rig::new();
        let receive = gate("rcv-1");
        let cancel = gate("cxl-1");
        rig.tick(Ns::Migration, "receive", "rcv-1").await;
        rig.tick(Ns::Migration, "cancel", "cxl-1").await;
        assert!(
            rig.state.migration.cancel_running,
            "the cancel was dispatched mid-receive"
        );

        cancel.send(Err(CANCELLED.to_string())).unwrap();
        assert_eq!(rig.settle().await.slot, Slot::Cancel);
        receive
            .send(Err("receive_migration: connection_reset".to_string()))
            .unwrap();
        assert_eq!(rig.settle().await.slot, Slot::Main);

        assert_eq!(
            writes(),
            vec![
                ("rcv-1".to_string(), "receive-ready", None),
                ("cxl-1".to_string(), "running", None),
                ("cxl-1".to_string(), "failed", Some(CANCELLED.to_string())),
            ],
            "the receive's failure must not overwrite the cancel's acknowledgement"
        );
        let st = &rig.state.migration;
        assert!(st.in_flight.is_none() && st.cancel_id.is_none() && !st.cancel_running);
        assert_eq!(st.last_completed_id.as_deref(), Some("cxl-1"));

        // The cancel is not dispatched again.
        rig.tick(Ns::Migration, "cancel", "cxl-1").await;
        assert!(rig.nothing_pending());
        assert_eq!(writes().len(), 3);
    }

    // The receive finished while its cancel was still deciding, and the
    // cancel then refused (the guest is running). The receive's `running`
    // is written, after the cancel's (suppressed) outcome, so it stands.
    #[tokio::test]
    async fn a_receive_that_completes_under_a_refused_cancel_reports_running() {
        let mut rig = Rig::new();
        let receive = gate("rcv-2");
        let cancel = gate("cxl-2");
        rig.tick(Ns::Migration, "receive", "rcv-2").await;
        rig.tick(Ns::Migration, "cancel", "cxl-2").await;

        receive
            .send(Ok(ActionOutcome {
                detail: Some("received".to_string()),
                success_status: Some("running"),
                ..Default::default()
            }))
            .unwrap();
        rig.settle().await; // held until the cancel finishes
        assert!(rig.state.migration.deferred.is_some());
        cancel
            .send(Ok(ActionOutcome {
                detail: Some("cancel refused".to_string()),
                suppress_status: true,
                ..Default::default()
            }))
            .unwrap();
        rig.settle().await;

        let w = writes();
        assert_eq!(
            w.last(),
            Some(&("rcv-2".to_string(), "running", Some("received".to_string()))),
            "writes: {:?}",
            w
        );
        assert!(!w.iter().any(|(id, s, _)| id == "cxl-2" && *s == "failed"));
        assert!(rig.state.migration.in_flight.is_none());
    }

    // A cancel interrupts only a receive. During a send it waits, as it
    // always has: interrupting would kill the source VM mid-transfer.
    #[tokio::test]
    async fn a_cancel_waits_for_a_send() {
        let mut rig = Rig::new();
        let send = gate("snd-1");
        rig.tick(Ns::Migration, "send", "snd-1").await;
        rig.tick(Ns::Migration, "cancel", "cxl-3").await;
        assert!(rig.state.migration.cancel_id.is_none());
        assert_eq!(writes().len(), 1, "only the send's pre-dispatch status");
        send.send(Ok(ActionOutcome::default())).unwrap();
        rig.settle().await;
    }

    // A source cancel interrupts the send it cancels. It writes only its own
    // result: the send's status -- the controller's evidence of how the
    // migration ended -- is never replaced, and is written after it.
    #[tokio::test]
    async fn a_source_cancel_interrupts_a_send_and_leaves_its_status() {
        let mut rig = Rig::new();
        let send = gate("snd-5");
        let cancel = gate("csd-5");
        rig.tick(Ns::Migration, "send", "snd-5").await;
        rig.tick(Ns::Migration, "cancel-send", "csd-5").await;
        assert!(rig.state.migration.cancel_running, "dispatched mid-send");
        assert_eq!(
            writes(),
            vec![("snd-5".to_string(), "sending", None)],
            "no pre-dispatch status for the cancel"
        );
        cancel
            .send(Ok(ActionOutcome {
                detail: Some("accepted".to_string()),
                success_status: Some("requested"),
                ..Default::default()
            }))
            .unwrap();
        assert_eq!(rig.settle().await.slot, Slot::Cancel);
        send.send(Err("cancelled: stopped".to_string())).unwrap();
        assert_eq!(rig.settle().await.slot, Slot::Main);
        assert_eq!(
            writes(),
            vec![
                ("snd-5".to_string(), "sending", None),
                (
                    "csd-5".to_string(),
                    "cancel-result:requested",
                    Some("accepted".to_string())
                ),
                (
                    "snd-5".to_string(),
                    "failed",
                    Some("cancelled: stopped".to_string())
                ),
            ]
        );
        assert_eq!(
            rig.state.migration.last_completed_id.as_deref(),
            Some("csd-5")
        );
        // Not dispatched again.
        rig.tick(Ns::Migration, "cancel-send", "csd-5").await;
        assert!(rig.nothing_pending());
    }

    // The cancel lost the race: the send completed. Its `complete` is
    // written and stands.
    #[tokio::test]
    async fn a_send_that_completes_under_a_source_cancel_reports_complete() {
        let mut rig = Rig::new();
        let send = gate("snd-6");
        let cancel = gate("csd-6");
        rig.tick(Ns::Migration, "send", "snd-6").await;
        rig.tick(Ns::Migration, "cancel-send", "csd-6").await;
        send.send(Ok(ActionOutcome {
            detail: Some("sent".to_string()),
            success_status: Some("complete"),
            ..Default::default()
        }))
        .unwrap();
        rig.settle().await; // held until the cancel finishes
        cancel
            .send(Ok(ActionOutcome {
                success_status: Some("not-active"),
                ..Default::default()
            }))
            .unwrap();
        rig.settle().await;
        let w = writes();
        assert_eq!(
            w.last(),
            Some(&("snd-6".to_string(), "complete", Some("sent".to_string())))
        );
    }

    // A source cancel with no send in progress runs on its own and reports;
    // during a receive (the destination's action) it waits, as a destination
    // cancel does during a send.
    #[tokio::test]
    async fn a_source_cancel_alone_reports_and_waits_for_a_receive() {
        let mut rig = Rig::new();
        rig.tick(Ns::Migration, "cancel-send", "csd-7").await;
        assert!(
            rig.state.migration.in_flight.is_some(),
            "runs in the main slot"
        );
        rig.settle().await;
        assert_eq!(
            writes(),
            vec![(
                "csd-7".to_string(),
                "cancel-result:requested",
                Some("done".to_string())
            )]
        );

        let mut rig = Rig::new();
        let receive = gate("rcv-8");
        rig.tick(Ns::Migration, "receive", "rcv-8").await;
        rig.tick(Ns::Migration, "cancel-send", "csd-8").await;
        assert!(rig.state.migration.cancel_id.is_none(), "waits");
        receive.send(Ok(ActionOutcome::default())).unwrap();
        rig.settle().await;
    }

    // An action written while another runs in its namespace waits and runs
    // next. It is not rejected: a controller fails an action on `rejected`,
    // and before dispatches ran off the loop such an action simply ran next.
    #[tokio::test]
    async fn a_second_capture_waits_for_the_first_instead_of_failing() {
        let mut rig = Rig::new();
        let first = gate("cap-1");
        rig.tick(Ns::Snapshot, "capture", "cap-1").await;
        rig.tick(Ns::Snapshot, "capture", "cap-2").await;
        assert_eq!(writes().len(), 1, "nothing written for the waiting capture");

        first.send(Ok(ActionOutcome::default())).unwrap();
        rig.settle().await;
        rig.tick(Ns::Snapshot, "capture", "cap-2").await;
        assert_eq!(
            rig.state.snapshot.in_flight.as_ref().map(|p| p.id.as_str()),
            Some("cap-2")
        );
        rig.settle().await;
        assert!(!writes().iter().any(|(_, s, _)| *s == "rejected"));
    }

    // Snapshot, migration and identity act on the same VM, so one waits
    // while another runs; a sandbox exec does not.
    #[tokio::test]
    async fn namespaces_on_the_same_vm_wait_for_each_other() {
        let mut rig = Rig::new();
        let receive = gate("rcv-4");
        rig.tick(Ns::Migration, "receive", "rcv-4").await;
        rig.tick(Ns::Snapshot, "capture", "cap-4").await;
        rig.tick(Ns::Identity, "regenerate", "idn-4").await;
        assert!(rig.state.snapshot.in_flight.is_none());
        assert!(rig.state.identity.in_flight.is_none());

        rig.tick(Ns::Sandbox, "run", "run-4").await;
        assert!(
            rig.state.sandbox.in_flight.is_some(),
            "a sandbox exec is independent"
        );

        receive.send(Ok(ActionOutcome::default())).unwrap();
        rig.settle().await;
        rig.settle().await;
        rig.tick(Ns::Snapshot, "capture", "cap-4").await;
        assert!(
            rig.state.snapshot.in_flight.is_some(),
            "the capture runs once the receive is done"
        );
        rig.settle().await;
    }

    // ---- The action loop driven by a watched pod (crate::podwatch) ----

    use crate::podwatch::tests::{
        change, error_event, exact_feed, pod, send, watchdog, Script, WatchFailure,
    };
    use crate::podwatch::{MIN_STREAM_LIFETIME, POLL_INTERVAL, RESYNC_INTERVAL};
    use kube::api::WatchEvent;
    use tokio::time::Instant;

    fn sandbox_action(id: &str) -> [(&'static str, String); 2] {
        [
            (SANDBOX_KEYS.action_key, "run".to_string()),
            (SANDBOX_KEYS.action_id_key, id.to_string()),
        ]
    }

    fn annotated(
        uid: &str,
        kv: &[(&'static str, String)],
    ) -> kube::core::PartialObjectMeta<k8s_openapi::api::core::v1::Pod> {
        let pairs: Vec<(&str, &str)> = kv.iter().map(|(k, v)| (*k, v.as_str())).collect();
        pod(uid, &pairs)
    }

    fn statuses(id: &str) -> Vec<&'static str> {
        writes()
            .into_iter()
            .filter(|w| w.0 == id)
            .map(|w| w.1)
            .collect()
    }

    /// Wait, without letting the paused clock advance, until `cond` holds.
    /// Dispatches run on real threads, so this also gives them real time.
    async fn until(cond: impl Fn() -> bool) {
        for _ in 0..5000 {
            if cond() {
                return;
            }
            tokio::task::yield_now().await;
            std::thread::sleep(Duration::from_millis(1));
        }
        panic!("condition not reached");
    }

    struct LoopRig {
        client: Client,
        dispatcher: Dispatch,
        done: Option<tokio::sync::mpsc::UnboundedReceiver<Completion>>,
        stop: Option<tokio::sync::oneshot::Sender<()>>,
        stop_rx: Option<tokio::sync::oneshot::Receiver<()>>,
    }

    impl LoopRig {
        fn new() -> Self {
            WRITES.with(|w| w.borrow_mut().clear());
            FAIL_WRITES.with(|f| *f.borrow_mut() = 0);
            let config = kube::Config::new("http://127.0.0.1:1".parse().unwrap());
            let (tx, rx) = tokio::sync::mpsc::unbounded_channel();
            let (stop, stop_rx) = tokio::sync::oneshot::channel();
            LoopRig {
                client: Client::try_from(config).unwrap(),
                dispatcher: Dispatch {
                    done: tx,
                    run: fake_dispatch,
                },
                done: Some(rx),
                stop: Some(stop),
                stop_rx: Some(stop_rx),
            }
        }

        /// Run the loop on `script` while `drive` runs, then stop it.
        async fn run<F: std::future::Future<Output = ()>>(
            &mut self,
            script: &Script,
            drive: F,
        ) -> LoopEnd {
            let stop_rx = self.stop_rx.take().unwrap();
            let stop = self.stop.take().unwrap();
            let socket = PathBuf::from("/nonexistent/ch.sock");
            let looped = run_action_loop(
                exact_feed(script),
                &self.client,
                "ns",
                "pod",
                &socket,
                &self.dispatcher,
                self.done.take().unwrap(),
                recorder,
                async {
                    let _ = stop_rx.await;
                },
            );
            let driven = async {
                drive.await;
                let _ = stop.send(());
            };
            // A loop that never ends fails the test instead of hanging it.
            let (end, ()) = tokio::time::timeout(Duration::from_secs(600), async {
                tokio::join!(looped, driven)
            })
            .await
            .expect("the loop did not stop");
            end
        }
    }

    // Phase 6: an assignment delivered by the watch is dispatched at once:
    // no time passes between the event and the dispatch's `running` write,
    // and the terminal status follows when the workload ends.
    #[tokio::test(start_paused = true)]
    async fn a_watched_assignment_dispatches_without_waiting() {
        let _w = watchdog("a_watched_assignment_dispatches_without_waiting");
        let script = Script::with(pod("u1", &[]));
        let mut rig = LoopRig::new();
        let end = rig
            .run(&script, async {
                let t0 = Instant::now();
                change(&script, annotated("u1", &sandbox_action("sb-1"))).await;
                until(|| dispatched("sb-1") > 0).await;
                assert_eq!(Instant::now(), t0, "dispatched without a poll interval");
                until(|| statuses("sb-1").contains(&"ready")).await;
            })
            .await;
        assert_eq!(end, LoopEnd::Stopped);
        assert_eq!(
            statuses("sb-1"),
            vec!["ready"],
            "acknowledged once, with no write at the dispatch"
        );
        assert_eq!(
            script.gets(),
            1,
            "the first state only: no GET while the watch works"
        );
    }

    // The same assignment seen again, and the loop's own status writes coming
    // back as events, never run the workload twice.
    #[tokio::test(start_paused = true)]
    async fn a_repeated_assignment_runs_once() {
        let _w = watchdog("a_repeated_assignment_runs_once");
        let script = Script::with(pod("u1", &[]));
        let mut rig = LoopRig::new();
        let release = gate("sb-2");
        rig.run(&script, async {
            let assigned = || annotated("u1", &sandbox_action("sb-2"));
            change(&script, assigned()).await;
            change(&script, assigned()).await;
            until(|| dispatched("sb-2") == 1).await;
            let mut echoed = sandbox_action("sb-2").to_vec();
            echoed.push((SANDBOX_KEYS.status_id_key, "sb-2".to_string()));
            release.send(Ok(ActionOutcome::detail("done"))).unwrap();
            until(|| statuses("sb-2").contains(&"ready")).await;
            echoed.push((SANDBOX_KEYS.status_key, "ready".to_string()));
            change(&script, annotated("u1", &echoed)).await;
            change(&script, assigned()).await;
            for _ in 0..20 {
                tokio::task::yield_now().await;
            }
        })
        .await;
        assert_eq!(statuses("sb-2"), vec!["ready"]);
        assert_eq!(dispatched("sb-2"), 1, "run once");
    }

    // Restart: an assignment already on the pod when swiftletd starts is
    // found by its first read and dispatched without waiting for a change.
    #[tokio::test(start_paused = true)]
    async fn an_assignment_present_at_start_dispatches() {
        let _w = watchdog("an_assignment_present_at_start_dispatches");
        let script = Script::with(annotated("u1", &sandbox_action("sb-3")));
        let mut rig = LoopRig::new();
        rig.run(&script, async {
            let t0 = Instant::now();
            until(|| statuses("sb-3").contains(&"ready")).await;
            assert_eq!(Instant::now(), t0);
        })
        .await;
        assert_eq!(statuses("sb-3"), vec!["ready"]);
        // The first read, and one for the refresh after the dispatch if it
        // finished before the watch opened.
        assert!(script.gets() <= 2, "gets: {}", script.gets());
    }

    // The server ends the watch: a new one starts from the current state,
    // which carries an assignment the old watch never delivered.
    #[tokio::test(start_paused = true)]
    async fn a_reopened_watch_delivers_what_the_old_one_missed() {
        let _w = watchdog("a_reopened_watch_delivers_what_the_old_one_missed");
        let script = Script::with(pod("u1", &[]));
        let mut rig = LoopRig::new();
        rig.run(&script, async {
            until(|| script.watch_count() == 1).await;
            tokio::time::sleep(MIN_STREAM_LIFETIME).await;
            script.set(annotated("u1", &sandbox_action("sb-4")));
            let t0 = Instant::now();
            script.end_watch();
            until(|| dispatched("sb-4") > 0).await;
            assert_eq!(Instant::now(), t0, "reopened at once");
            until(|| statuses("sb-4").contains(&"ready")).await;
        })
        .await;
        assert_eq!(script.gets(), 1, "no GET after the first");
    }

    // A watch that breaks with an error event (410 Gone) is replaced, and
    // the loop acts on the current state the new one starts with.
    #[tokio::test(start_paused = true)]
    async fn a_broken_watch_reopens_and_acts_on_the_current_state() {
        let _w = watchdog("a_broken_watch_reopens_and_acts_on_the_current_state");
        let script = Script::with(pod("u1", &[]));
        let mut rig = LoopRig::new();
        rig.run(&script, async {
            until(|| script.watch_count() == 1).await;
            tokio::time::sleep(MIN_STREAM_LIFETIME).await;
            script.set(annotated("u1", &sandbox_action("sb-5")));
            send(&script, error_event(410)).await;
            until(|| statuses("sb-5").contains(&"ready")).await;
        })
        .await;
        assert_eq!(script.gets(), 1);
    }

    // Rapid changes: a newer assignment waits for the running one and starts
    // the moment it ends; the older one is not run again.
    #[tokio::test(start_paused = true)]
    async fn a_newer_assignment_waits_for_the_running_one() {
        let _w = watchdog("a_newer_assignment_waits_for_the_running_one");
        let script = Script::with(pod("u1", &[]));
        let mut rig = LoopRig::new();
        let release = gate("sb-6a");
        rig.run(&script, async {
            change(&script, annotated("u1", &sandbox_action("sb-6a"))).await;
            until(|| dispatched("sb-6a") == 1).await;
            change(&script, annotated("u1", &sandbox_action("sb-6b"))).await;
            for _ in 0..20 {
                tokio::task::yield_now().await;
            }
            assert!(statuses("sb-6b").is_empty(), "waits while sb-6a runs");
            let t0 = Instant::now();
            release.send(Ok(ActionOutcome::detail("done"))).unwrap();
            until(|| statuses("sb-6b").contains(&"ready")).await;
            assert_eq!(Instant::now(), t0, "starts when the running one ends");
        })
        .await;
        assert_eq!(statuses("sb-6a"), vec!["ready"]);
        assert_eq!(statuses("sb-6b"), vec!["ready"]);
    }

    // A finished dispatch is settled against the pod as it is after it, not
    // against a snapshot read before: an assignment withdrawn while the
    // previous one ran is not started.
    #[tokio::test(start_paused = true)]
    async fn a_withdrawn_assignment_is_not_started_after_a_dispatch() {
        let _w = watchdog("a_withdrawn_assignment_is_not_started_after_a_dispatch");
        let script = Script::with(pod("u1", &[]));
        let mut rig = LoopRig::new();
        let release = gate("sb-10a");
        rig.run(&script, async {
            change(&script, annotated("u1", &sandbox_action("sb-10a"))).await;
            until(|| dispatched("sb-10a") == 1).await;
            change(&script, annotated("u1", &sandbox_action("sb-10b"))).await;
            for _ in 0..20 {
                tokio::task::yield_now().await;
            }
            // Withdrawn, and the change's event lost.
            script.set(pod("u1", &[]));
            release.send(Ok(ActionOutcome::detail("done"))).unwrap();
            until(|| statuses("sb-10a").contains(&"ready")).await;
            for _ in 0..20 {
                tokio::task::yield_now().await;
            }
        })
        .await;
        assert!(statuses("sb-10b").is_empty());
    }

    // A watch cache can lag: after a dispatch finishes, the new watch may
    // start with a state older than one already acted on, here one that
    // still carries an earlier, finished assignment. It is not run again.
    #[tokio::test(start_paused = true)]
    async fn a_lagging_watch_does_not_rerun_a_finished_assignment() {
        let _w = watchdog("a_lagging_watch_does_not_rerun_a_finished_assignment");
        let script = Script::with(pod("u1", &[]));
        let mut rig = LoopRig::new();
        let release = gate("sb-11b");
        rig.run(&script, async {
            let first = change(&script, annotated("u1", &sandbox_action("sb-11a"))).await;
            until(|| statuses("sb-11a").contains(&"ready")).await;
            change(&script, annotated("u1", &sandbox_action("sb-11b"))).await;
            until(|| dispatched("sb-11b") == 1).await;
            script.lag_next_watch(first);
            release.send(Ok(ActionOutcome::detail("done"))).unwrap();
            until(|| statuses("sb-11b").contains(&"ready")).await;
            until(|| script.watch_count() == 3).await;
            for _ in 0..20 {
                tokio::task::yield_now().await;
            }
            // The lagging cache catches up.
            let current = script.current_watch().unwrap();
            let now = script.set(annotated("u1", &sandbox_action("sb-11b")));
            current
                .unbounded_send(Ok(WatchEvent::Modified(now)))
                .unwrap();
            for _ in 0..20 {
                tokio::task::yield_now().await;
            }
        })
        .await;
        assert_eq!(statuses("sb-11a"), vec!["ready"]);
        assert_eq!(statuses("sb-11b"), vec!["ready"]);
    }

    // A resync replaces the watch: an older event left in the old stream
    // never runs after the newer state the new watch starts with.
    #[tokio::test(start_paused = true)]
    async fn a_stale_event_does_not_override_a_newer_snapshot() {
        let _w = watchdog("a_stale_event_does_not_override_a_newer_snapshot");
        let script = Script::with(pod("u1", &[]));
        let mut rig = LoopRig::new();
        rig.run(&script, async {
            until(|| script.watch_count() == 1).await;
            let old = script.current_watch().unwrap();
            script.set(annotated("u1", &sandbox_action("sb-7new")));
            tokio::time::sleep(RESYNC_INTERVAL).await;
            until(|| statuses("sb-7new").contains(&"ready")).await;
            let stale = old.unbounded_send(Ok(WatchEvent::Modified(annotated(
                "u1",
                &sandbox_action("sb-7old"),
            ))));
            assert!(stale.is_err(), "the old stream was dropped");
            for _ in 0..20 {
                tokio::task::yield_now().await;
            }
        })
        .await;
        assert!(statuses("sb-7old").is_empty());
    }

    // Without a watch (a Role from before swiftletd watched its pod: kube-rs
    // reports the 403 as the stream's first item), the loop polls every
    // POLL_INTERVAL, as it always did.
    #[tokio::test(start_paused = true)]
    async fn without_a_watch_the_loop_polls() {
        let _w = watchdog("without_a_watch_the_loop_polls");
        let script = Script::with(pod("u1", &[]));
        script.fail_every_watch(WatchFailure::Refused(403));
        let mut rig = LoopRig::new();
        rig.run(&script, async {
            let t0 = Instant::now();
            script.set(annotated("u1", &sandbox_action("sb-8")));
            tokio::time::sleep(POLL_INTERVAL).await;
            until(|| statuses("sb-8").contains(&"ready")).await;
            assert!(Instant::now() - t0 <= POLL_INTERVAL);
        })
        .await;
        assert_eq!(script.watch_count(), 0);
        assert!(script.opens() >= 1);
    }

    // Shutdown ends the loop and drops the watch's stream.
    #[tokio::test(start_paused = true)]
    async fn stop_ends_the_loop_and_its_watch() {
        let _w = watchdog("stop_ends_the_loop_and_its_watch");
        let script = Script::with(pod("u1", &[]));
        let mut rig = LoopRig::new();
        let end = rig
            .run(&script, async {
                until(|| script.watch_count() == 1).await;
            })
            .await;
        assert_eq!(end, LoopEnd::Stopped);
        assert!(
            script.current_watch().unwrap().is_closed(),
            "the stream is dropped"
        );
    }

    // Another pod under the launcher's name ends the loop.
    #[tokio::test(start_paused = true)]
    async fn a_successor_pod_ends_the_loop() {
        let _w = watchdog("a_successor_pod_ends_the_loop");
        let script = Script::with(pod("u1", &[]));
        let mut rig = LoopRig::new();
        let stop_rx = rig.stop_rx.take().unwrap();
        let socket = PathBuf::from("/nonexistent/ch.sock");
        let looped = run_action_loop(
            exact_feed(&script),
            &rig.client,
            "ns",
            "pod",
            &socket,
            &rig.dispatcher,
            rig.done.take().unwrap(),
            recorder,
            async {
                let _ = stop_rx.await;
            },
        );
        let (end, ()) = tokio::time::timeout(Duration::from_secs(600), async {
            tokio::join!(looped, async {
                let successor = script.set(annotated("u2", &sandbox_action("sb-9")));
                send(&script, WatchEvent::Added(successor)).await;
            })
        })
        .await
        .expect("a successor must end the loop");
        assert_eq!(end, LoopEnd::Replaced);
        assert!(
            statuses("sb-9").is_empty(),
            "the successor's action is not ours"
        );
    }

    // A rejection that could not be written is written by a later pass, as
    // the 2 s poll did, although the pod does not change to bring one.
    #[tokio::test(start_paused = true)]
    async fn a_failed_rejection_write_is_retried() {
        let _w = watchdog("a_failed_rejection_write_is_retried");
        let mig = migration_keys();
        assert!(mig.ack_key.is_some(), "plaintext migration needs the ack");
        let unacked = [
            (MIGRATION_KEYS.action_key, "send".to_string()),
            (MIGRATION_KEYS.action_id_key, "mig-3".to_string()),
        ];
        let script = Script::with(annotated("u1", &unacked));
        let mut rig = LoopRig::new();
        FAIL_WRITES.with(|f| *f.borrow_mut() = 1);
        rig.run(&script, async {
            for _ in 0..20 {
                tokio::task::yield_now().await;
            }
            assert!(statuses("mig-3").is_empty(), "the write failed");
            tokio::time::sleep(POLL_INTERVAL).await;
            until(|| !statuses("mig-3").is_empty()).await;
        })
        .await;
        assert_eq!(statuses("mig-3"), vec!["rejected"]);
        assert_eq!(script.gets(), 1, "retried from the watch, no GET");
    }

    // A rejection decided on every pass is written once: the watch delivers
    // the write itself as a new pass, which must not write again.
    #[tokio::test(start_paused = true)]
    async fn a_rejection_is_not_rewritten_by_its_own_event() {
        let _w = watchdog("a_rejection_is_not_rewritten_by_its_own_event");
        let both = [
            (SNAPSHOT_KEYS.action_key, "capture".to_string()),
            (SNAPSHOT_KEYS.action_id_key, "snap-1".to_string()),
            (MIGRATION_KEYS.action_key, "send".to_string()),
            (MIGRATION_KEYS.action_id_key, "mig-1".to_string()),
        ];
        let script = Script::with(annotated("u1", &both));
        let mut rig = LoopRig::new();
        rig.run(&script, async {
            until(|| {
                statuses("snap-1") == vec!["rejected"] && statuses("mig-1") == vec!["rejected"]
            })
            .await;
            let mut echoed = both.to_vec();
            echoed.push((SNAPSHOT_KEYS.status_key, "rejected".to_string()));
            echoed.push((SNAPSHOT_KEYS.status_id_key, "snap-1".to_string()));
            echoed.push((
                SNAPSHOT_KEYS.status_detail_key,
                "concurrent action with migration rejected".to_string(),
            ));
            let mig = migration_keys();
            echoed.push((mig.status_key, "rejected".to_string()));
            echoed.push((mig.status_id_key, "mig-1".to_string()));
            echoed.push((
                mig.status_detail_key,
                "concurrent action with snapshot rejected".to_string(),
            ));
            change(&script, annotated("u1", &echoed)).await;
            for _ in 0..20 {
                tokio::task::yield_now().await;
            }
        })
        .await;
        assert_eq!(statuses("snap-1"), vec!["rejected"]);
        assert_eq!(statuses("mig-1"), vec!["rejected"]);
    }
}
