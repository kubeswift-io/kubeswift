mod action;
mod agent_ready;
mod audit;
mod bridge;
mod console;
mod cpuset;
mod egress_broker;
mod egress_deny;
mod egress_relay;
mod egress_secrets;
mod egress_vsock;
mod existing_disk;
mod hotplug;
mod intent;
mod kube_client;
mod launch;
mod lease;
mod memreport;
mod migconn;
mod migevents;
mod optional_shares;
mod outputs;
mod podwatch;
mod probe;
mod report;
mod rootfs_read;
mod secrets;
mod shutdown;
mod spiffe;
mod suspend;
mod use_locks;
mod vfio_guard;
mod warm_artifacts;

use std::env;
use std::path::Path;
use std::process::Command;
use std::sync::Arc;

/// Creates NoCloud seed ISO from directory. CH expects disk image, not directory.
/// Passes meta-data, user-data, network-config explicitly for correct root-level layout.
/// -volid cidata: the NoCloud datasource volume label. cloud-init (Linux) AND
///   cloudbase-init (Windows, osType: windows) both discover the seed by this
///   label — the seed is OS-agnostic, so keep "cidata" for both consumers.
/// -rock: Rock Ridge extensions, preserves full lowercase filenames (meta-data not META_DAT.).
/// -joliet: Joliet extensions, additional filename compatibility.
fn create_seed_iso(seed_dir: &Path, output_iso: &Path) -> Result<(), String> {
    let mut files = Vec::new();
    // The agent binary (when present) rides the seed disk alongside the NoCloud
    // files; cloud-init ignores it, the guest-agent seed profile installs it.
    for name in [
        "meta-data",
        "user-data",
        "network-config",
        GUEST_AGENT_SEED_FILE,
    ] {
        let p = seed_dir.join(name);
        if p.exists() {
            files.push(name.to_string());
        }
    }
    if files.is_empty() {
        return Err("no seed files (meta-data, user-data, network-config) found".to_string());
    }
    let mut args = vec![
        "-output",
        output_iso.to_str().ok_or("invalid output path")?,
        "-volid",
        "cidata",
        "-joliet",
        "-rock",
        "-input-charset",
        "utf-8",
    ];
    args.extend(files.iter().map(String::as_str));
    let status = Command::new("genisoimage")
        .args(&args)
        .current_dir(seed_dir)
        .status()
        .map_err(|e| format!("genisoimage exec failed: {}", e))?;
    if !status.success() {
        return Err(format!("genisoimage exited with {:?}", status.code()));
    }
    Ok(())
}

/// Path the swiftletd image ships the in-guest identity agent binary at (see
/// images/swiftletd/Containerfile). Copied onto the NoCloud seed disk for an
/// agent-enabled source guest so its first-boot cloud-init can install it (the
/// guest-agent SwiftSeedProfile mounts the cidata disk and installs from here).
const GUEST_AGENT_IMAGE_BINARY: &str =
    "/usr/local/share/kubeswift/guest-agent/kubeswift-guest-agent";
/// Filename the agent binary lands under on the cidata seed disk.
const GUEST_AGENT_SEED_FILE: &str = "kubeswift-guest-agent";

const VERSION: &str = env!("KUBESWIFT_VERSION");
const GIT_COMMIT: &str = env!("KUBESWIFT_GIT_COMMIT");

fn main() {
    env_logger::Builder::from_env(env_logger::Env::default().default_filter_or("info"))
        .format_timestamp_millis()
        .init();

    // `swiftletd egress-broker`: the built-in egress broker of a proxied
    // sandbox, started by this process under the proxy uid (egress_broker.rs).
    // Before anything else: it is not a launcher.
    if env::args().nth(1).as_deref() == Some(egress_broker::SUBCOMMAND) {
        egress_broker::main();
    }
    // `swiftletd egress-relay`: the PROXY protocol relay in front of an
    // egress proxy with listeners.proxyProtocol (egress_relay.rs).
    if env::args().nth(1).as_deref() == Some(egress_relay::SUBCOMMAND) {
        egress_relay::main();
    }
    // `swiftletd egress-connect-relay`: mode brokered with an egress proxy;
    // passes the guest's vsock connections to its HTTP listener.
    if env::args().nth(1).as_deref() == Some(egress_vsock::CONNECT_RELAY) {
        egress_vsock::connect_relay_main();
    }
    // `swiftletd egress-secrets-init`: fills the egress proxy's secrets
    // volume with throwaway material before the proxy starts.
    if env::args().nth(1).as_deref() == Some(egress_secrets::SUBCOMMAND) {
        egress_secrets::init_main();
    }
    // `swiftletd egress-audit-dns`: the entrypoint pipes dnsmasq's log into
    // it, to keep the guest's DNS queries in the egress audit.
    if env::args().nth(1).as_deref() == Some(audit::DNS_SUBCOMMAND) {
        audit::dns_main();
    }

    // The console container follows this launcher's life, including
    // an exit before the intent is read (console.rs; only sandbox launchers
    // have a console directory).
    console::hold_alive();
    audit::hold_alive();

    if env::args().any(|a| a == "--version" || a == "-V") {
        log::info!("swiftletd {} (git {})", VERSION, GIT_COMMIT);
        std::process::exit(0);
    }

    let intent_path =
        env::var("KUBESWIFT_INTENT_PATH").unwrap_or_else(|_| intent::INTENT_PATH.to_string());

    // Live-migration role (Phase 2). KUBESWIFT_MIGRATION_ROLE=receiver
    // signals destination-receive mode; absent / any other value means
    // normal startup (source-side or unrelated to migration). This is an
    // env var rather than a field in the intent JSON: keeps the intent
    // JSON shape unchanged and isolates the receiver branch from the
    // Phase 1 pod-builder logic.
    let migration_role = env::var("KUBESWIFT_MIGRATION_ROLE")
        .ok()
        .filter(|v| !v.is_empty());

    let expected_digest = env::var(intent::INTENT_SHA256_ENV).ok();
    match intent::load_intent_checked(&intent_path, expected_digest.as_deref()) {
        Ok(mut intent) => {
            if let Some(ref role) = migration_role {
                intent.migration = Some(intent::MigrationIntent { role: role.clone() });
                log::info!("migration_role role={}", role);
            }
            if intent.has_kernel() {
                let kb = intent.kernel_boot.as_ref().unwrap();
                log::info!(
                    "intent_loaded guest_id={} kernel={} initramfs={}",
                    intent.guest_id,
                    kb.kernel_path,
                    kb.initramfs_path
                );
            } else {
                let seed_val = if intent.has_seed() {
                    intent.seed_path()
                } else {
                    "(none)"
                };
                log::info!(
                    "intent_loaded guest_id={} disk={} seed={}",
                    intent.guest_id,
                    intent.disk_path(),
                    seed_val
                );
            }

            // A disk the operator laid out: check it, and find its file, before
            // anything starts.
            if intent.root_disk.existing {
                if let Err(why) = existing_disk::prepare(
                    Path::new(intent.disk_path()),
                    Path::new(existing_disk::VOLUME_DIR),
                ) {
                    existing_disk::refuse(&why);
                }
                log::info!("root_disk_existing path={}", intent.disk_path());
            }

            let base_run_dir = swift_runtime::base_run_dir();
            let runtime_dir =
                match swift_runtime::create_runtime_dir(&intent.guest_id, &base_run_dir) {
                    Ok(rt) => rt,
                    Err(e) => {
                        log::error!("failed to create runtime dir: {}", e);
                        std::process::exit(1);
                    }
                };
            log::info!("runtime_dir path={}", runtime_dir.root().display());

            // Seed.iso construction.
            //
            // Fresh boot: cloud-init reads the seed.iso at first wake to
            // configure the VM. Required path.
            //
            // Restore-receive (Phase 2): cloud-init has already run, but
            // CH on `--restore` re-opens every disk listed in the
            // snapshot's config.json — and the snapshot's config.json
            // still references the seed.iso disk path. CH bails with
            // "no such file or directory" if the file is missing.
            //
            // The build is deterministic and idempotent, so we run it
            // for both fresh boot and restore-receive whenever the
            // intent carries a seed. For in-place restore, the
            // runtime_dir name matches the source pod's, so the
            // rebuilt seed.iso lands at the same path config.json
            // expects. Clone restores have a different runtime_dir
            // and need a config.json disk-path patch in addition
            // (Phase 2 follow-up).
            if intent.is_restore() {
                log::info!(
                    "restore_receive_mode snapshot_path={}",
                    intent.restore_snapshot_path()
                );
            }
            if intent.is_migration_receiver() {
                // Phase 2 receiver mode: launch.rs will spawn CH with
                // --api-socket only; the action loop dispatches
                // vm.receive-migration over the API socket. Disk paths
                // listed in the source's migrated config.json must
                // exist on this dst pod at the same paths — the
                // hand-rolled launcher pod YAML mounts the same PVCs
                // and the seed.iso below is rebuilt for path-equality
                // (CH re-opens every disk listed in config.json on
                // receive completion).
                log::info!("migration_receiver_mode");
            }
            if intent.has_seed() && !intent.has_kernel() {
                let configmap_path = Path::new(intent.seed_path());
                let nocloud_output = runtime_dir.seed_dir();
                if let Err(e) = swift_seed::build_nocloud_dir(configmap_path, &nocloud_output) {
                    log::error!("failed to build NoCloud dir: {}", e);
                    std::process::exit(1);
                }
                log::info!("nocloud_built path={}", nocloud_output.display());
                // In-guest identity agent: a vsock device on the intent marks an
                // agent-enabled guest (source AND clone, since a clone resolves off
                // the source spec — keeps both seed.isos byte-identical, which the
                // clone restore needs). Drop the agent binary onto the seed disk so
                // the source's first-boot cloud-init (guest-agent SwiftSeedProfile)
                // installs it.
                if intent.vsock.is_some() && Path::new(GUEST_AGENT_IMAGE_BINARY).exists() {
                    let dst = nocloud_output.join(GUEST_AGENT_SEED_FILE);
                    match std::fs::copy(GUEST_AGENT_IMAGE_BINARY, &dst) {
                        Ok(n) => log::info!("seed_guest_agent_added bytes={}", n),
                        Err(e) => log::warn!(
                            "seed_guest_agent_copy_failed src={} err={} (clone identity regen will report GuestAgentUnreachable)",
                            GUEST_AGENT_IMAGE_BINARY, e
                        ),
                    }
                }
                // CH expects disk image (ISO), not directory. Create seed.iso for cloud-init.
                let seed_iso = runtime_dir.root().join("seed.iso");
                if let Err(e) = create_seed_iso(&nocloud_output, &seed_iso) {
                    log::error!("failed to create seed ISO: {}", e);
                    std::process::exit(1);
                }
                log::info!("seed_iso_created path={}", seed_iso.display());
            }

            let rt = Arc::new(
                tokio::runtime::Builder::new_current_thread()
                    .enable_all()
                    .build()
                    .expect("tokio runtime"),
            );

            let (namespace, name) = (env::var("POD_NAMESPACE").ok(), env::var("POD_NAME").ok());

            // Optional artifacts this pod's init containers did not resolve,
            // verify and materialize are not shared (optional_shares.rs).
            let dropped =
                optional_shares::drop_unready(&mut intent, Path::new(optional_shares::RESULTS_DIR));
            if !dropped.is_empty() {
                log::info!("optional_artifacts_not_shared shares={}", dropped.join(","));
            }
            // Every cache entry this VM will be served from is held for the
            // launcher's life: the node cache never evicts it (use_locks.rs).
            for fs in intent.filesystems.iter().flatten() {
                if let Some(entry) = Path::new(&fs.source_path)
                    .strip_prefix(warm_artifacts::CACHE_DIR)
                    .ok()
                    .and_then(|p| p.to_str())
                {
                    use_locks::hold_if_available(Path::new(use_locks::USE_DIR), entry);
                }
            }

            // What this kernel's bridge can be asked for (files, mounts).
            if let Some(kb) = intent.kernel_boot.as_ref() {
                bridge::load(&kb.kernel_path);
                // Artifact mounts: an older bridge would boot without them.
                if kb
                    .cmdline
                    .split_whitespace()
                    .any(|a| a.starts_with("kubeswift.mounts="))
                {
                    if let Err(msg) = bridge::require("mounts", "artifact mounts") {
                        log::error!("{}", msg);
                        if let (Some(ns), Some(n)) = (&namespace, &name) {
                            let _ = rt.block_on(report::report_kernel_error(ns, n, &msg));
                        }
                        std::process::exit(1);
                    }
                }
            }

            // spec.outputs: a bridge without the feature would run the
            // workload with nowhere to write them. Each output gets its own
            // bounded staging filesystem, shared read-write (outputs.rs).
            let mut prepared_outputs: Vec<outputs::Prepared> = Vec::new();
            if let Some(outs) = intent.outputs.clone().filter(|o| !o.is_empty()) {
                if let Err(msg) = bridge::require("outputs", "spec.outputs") {
                    log::error!("{}", msg);
                    if let (Some(ns), Some(n)) = (&namespace, &name) {
                        let _ = rt.block_on(report::report_kernel_error(ns, n, &msg));
                    }
                    std::process::exit(1);
                }
                match outputs::prepare(&outs, Path::new(outputs::STAGING_DIR)) {
                    Ok(p) => {
                        let fsl = intent.filesystems.get_or_insert_with(Vec::new);
                        for o in &p {
                            fsl.push(outputs::share(o));
                        }
                        log::info!("outputs_prepared count={}", p.len());
                        prepared_outputs = p;
                    }
                    Err(e) => {
                        log::error!("outputs_prepare_failed: {}", e);
                        if let (Some(ns), Some(n)) = (&namespace, &name) {
                            let reports: Vec<outputs::Report> = outs
                                .iter()
                                .map(|o| {
                                    outputs::Report::skipped(&o.name, "OutputStagingFailed", &e)
                                })
                                .collect();
                            let _ = rt.block_on(report::report_outputs(ns, n, &reports));
                        }
                        std::process::exit(1);
                    }
                }
            }

            // Secret-backed workload variables: read them now, before the
            // config disk is written (launch). A failure ends the launcher
            // before the VM boots; the annotation tells the controller why,
            // naming the Secret and key, never a value.
            if let Some(exec) = intent.sandbox_exec.as_mut() {
                if !exec.secret_env.is_empty() {
                    let resolved = match (&namespace, &name) {
                        (Some(ns), Some(_)) => rt.block_on(async {
                            let client = kube_client::create_client()
                                .await
                                .map_err(|e| format!("secret env: kube client: {}", e))?;
                            secrets::resolve(&client, ns, &exec.secret_env).await
                        }),
                        _ => Err("secret env: POD_NAMESPACE/POD_NAME unset".to_string()),
                    };
                    match resolved {
                        Ok(vars) => {
                            log::info!("secret_env_resolved count={}", vars.len());
                            exec.env.extend(vars);
                        }
                        Err(msg) => {
                            log::error!("{}", msg);
                            if let (Some(ns), Some(n)) = (&namespace, &name) {
                                let _ = rt.block_on(report::report_secret_error(ns, n, &msg));
                            }
                            std::process::exit(1);
                        }
                    }
                }
            }
            // Who the workload runs as: a bridge without run-as-user would run
            // it as root (intent::WorkloadUser::gate).
            if let Some(exec) = intent.sandbox_exec.as_mut() {
                match intent::WorkloadUser::gate(exec.user.take(), bridge::has("run-as-user")) {
                    Ok(u) => exec.user = u,
                    Err(msg) => {
                        log::error!("{}", msg);
                        if let (Some(ns), Some(n)) = (&namespace, &name) {
                            let _ = rt.block_on(report::report_kernel_error(ns, n, &msg));
                        }
                        std::process::exit(1);
                    }
                }
            }
            // Secret files: the bridge writes them (feature "files"); an older
            // bridge would boot without them, so refuse before the VM starts.
            if let Some(exec) = intent.sandbox_exec.as_mut() {
                if !exec.secret_files.is_empty() {
                    if let Err(msg) = bridge::require("files", "secret files") {
                        log::error!("{}", msg);
                        if let (Some(ns), Some(n)) = (&namespace, &name) {
                            let _ = rt.block_on(report::report_kernel_error(ns, n, &msg));
                        }
                        std::process::exit(1);
                    }
                    let resolved = match (&namespace, &name) {
                        (Some(ns), Some(_)) => rt.block_on(async {
                            let client = kube_client::create_client()
                                .await
                                .map_err(|e| format!("secret files: kube client: {}", e))?;
                            secrets::resolve_files(&client, ns, &exec.secret_files).await
                        }),
                        _ => Err("secret files: POD_NAMESPACE/POD_NAME unset".to_string()),
                    };
                    match resolved {
                        Ok(files) => {
                            log::info!("secret_files_resolved count={}", files.len());
                            exec.files = files;
                        }
                        Err(msg) => {
                            log::error!("{}", msg);
                            if let (Some(ns), Some(n)) = (&namespace, &name) {
                                let _ = rt.block_on(report::report_secret_error(ns, n, &msg));
                            }
                            std::process::exit(1);
                        }
                    }
                }
            }
            // Egress credentials: read the values, give the proxy fresh
            // material, wait until it serves it, and add the CA files to the
            // guest. Before the VM boots, so the workload's first request
            // can use its placeholder.
            rootfs_read::set_from_intent(&intent);
            if let Some(exec) = intent.sandbox_exec.as_mut() {
                if !exec.egress_credentials.is_empty() {
                    let fail = |msg: &str, secret: bool| -> ! {
                        log::error!("{}", msg);
                        if let (Some(ns), Some(n)) = (&namespace, &name) {
                            let _ = if secret {
                                rt.block_on(report::report_secret_error(ns, n, msg))
                            } else {
                                rt.block_on(report::report_egress_error(ns, n, msg))
                            };
                        }
                        std::process::exit(1);
                    };
                    if let Err(msg) =
                        bridge::require("files", "egress credentials (the CA certificate)")
                    {
                        log::error!("{}", msg);
                        if let (Some(ns), Some(n)) = (&namespace, &name) {
                            let _ = rt.block_on(report::report_kernel_error(ns, n, &msg));
                        }
                        std::process::exit(1);
                    }
                    let spec = match egress_secrets::spec_from_env() {
                        Some(Ok(s)) => s,
                        Some(Err(e)) => fail(&e, false),
                        None => fail(
                            "egress credentials: this launcher has no egress secrets volume",
                            false,
                        ),
                    };
                    match rt.block_on(egress_secrets::deliver(&spec, &exec.egress_credentials)) {
                        Ok(m) => {
                            let files =
                                egress_secrets::guest_files(&spec, m.ca_pem(), rootfs_read::get());
                            log::info!(
                                "egress_credentials_delivered count={} guest_files={}",
                                exec.egress_credentials.len(),
                                files.len()
                            );
                            audit::record(
                                "credentials",
                                "delivered",
                                serde_json::json!({
                                    "names": exec.egress_credentials.iter().map(|c| c.name.clone()).collect::<Vec<_>>(),
                                    "hosts": spec.hosts,
                                    "serials": m.serials(),
                                }),
                            );
                            exec.files.extend(files);
                        }
                        Err(egress_secrets::Failure::Secret(e)) => fail(&e, true),
                        Err(egress_secrets::Failure::Proxy(e)) => fail(&e, false),
                    }
                }
            }
            // GuestRunning reports go to the SwiftGuest, which is not always
            // named like this pod (a migration's destination pod is
            // <guest>-mig-<uid>); pod annotations keep using `name`.
            let guest_name =
                report::guest_name(env::var("KUBESWIFT_GUEST_NAME").ok(), name.clone());

            // Model A (guest on the namespace primary OVN-K UDN): swiftletd CANNOT reach
            // the apiserver from a primary-UDN pod — the UDN is bridged to the guest and
            // eth0 is infrastructure-locked. So skip every apiserver interaction (lease
            // poller, action loop, GuestRunning/runtime reports); the controller derives
            // status from the OVN pod annotation + launcher readiness instead. Without
            // this gate swiftletd would spam "client error (Connect)" forever.
            let is_primary_udn = intent.primary_udn_interface.is_some();
            if is_primary_udn {
                log::info!(
                    "primary-UDN guest: skipping apiserver reporting (controller derives status)"
                );
            }

            // Gate the SwiftGuest CR status patch (default on). A SwiftSandbox launcher
            // sets KUBESWIFT_REPORT_GUEST_CR=false — there is NO SwiftGuest CR for a
            // sandbox, so patching one is guaranteed to 403. Computed here, above
            // report_running, because BOTH the terminal reports below and the
            // on_socket_ready report further down need it; when only the latter was
            // gated, every sandbox ended its log with an ERROR-level 403 that read like
            // an RBAC bug and invited widening the launcher SA's grants (#519).
            let report_cr = report::report_guest_cr_enabled(
                env::var("KUBESWIFT_REPORT_GUEST_CR").ok().as_deref(),
            );
            if !report_cr {
                log::info!("guest-CR reporting disabled: no SwiftGuest CR to patch");
            }

            let report_running = |running: bool, reason: Option<&str>| {
                if is_primary_udn || !report_cr {
                    return;
                }
                let (Some(ns), Some(n)) = (&namespace, &guest_name) else {
                    return;
                };
                rt.block_on(async {
                    let client = match kube_client::create_client().await {
                        Ok(c) => c,
                        Err(e) => {
                            log::warn!("kube client unavailable ({}), skipping report", e);
                            return;
                        }
                    };
                    if let Err(e) =
                        report::report_guest_running(&client, ns, n, running, reason).await
                    {
                        log::error!("report_failed: {}", e);
                    }
                });
            };

            if intent.lifecycle == "stop" {
                log::info!("lifecycle=stop, skipping launch");
                report_running(false, Some("VmStopped"));
                return;
            }

            // Lease poller: skipped in receiver mode. The migrated
            // guest's DHCP state arrives over the migration wire as
            // part of the virtio-net device state; the local
            // dnsmasq on the dst node will not re-issue a lease
            // mid-migration (and even if it does, mutating the
            // launcher pod's status annotation while migration is
            // in flight would race the action handler's status
            // writes). A future PR-D may add an
            // on-receive-completion lease report driven by the
            // action loop.
            if intent.has_network() && !intent.is_migration_receiver() && !is_primary_udn {
                if let (Some(ref ns), Some(ref n)) = (&namespace, &name) {
                    let lease_path = runtime_dir.root().join("dnsmasq.leases");
                    if intent.primary_l2_only() {
                        lease::spawn_l2_only_report(
                            lease_path,
                            ns.clone(),
                            n.clone(),
                            intent.nics.clone().unwrap_or_default(),
                        );
                    } else {
                        let nics_for_poller = intent.nics.clone();
                        // A restore (cloneFromSnapshot) guest resumes the source's
                        // RAM and does not re-DHCP until its first reboot, which may
                        // be many minutes out — keep the poller alive for the pod's
                        // lifetime so that post-reboot lease is discovered (a fresh
                        // boot keeps the ~4 min cap). See lease::spawn_lease_poller.
                        let max_attempts = if intent.is_restore() {
                            lease::LEASE_POLL_ATTEMPTS_RESTORE
                        } else {
                            lease::LEASE_POLL_ATTEMPTS_DEFAULT
                        };
                        lease::spawn_lease_poller(
                            lease_path,
                            ns.clone(),
                            n.clone(),
                            nics_for_poller,
                            max_attempts,
                        );
                    }
                }
            }

            // Workload probes of a cold sandbox (a warm slot gets its
            // checkout's probes with the workload, in the action loop).
            // The guard lives for the process: probing ends with the pod.
            let _probe_guard = match (intent.sandbox_probes.clone(), &namespace, &name) {
                (Some(probes), Some(ns), Some(n)) if intent.has_network() => Some(probe::spawn(
                    probes,
                    ns.clone(),
                    n.clone(),
                    String::new(),
                    runtime_dir.root().join("dnsmasq.leases"),
                )),
                _ => None,
            };

            // Snapshot/restore action handler. Phase 2 commit 5: skeleton
            // only — handlers are no-ops; commits 6 and 7 wire in the
            // pause/snapshot/resume and restore-prepare flows. Spawning
            // it here means it's running before launch::run blocks, so
            // the controller can drive it as soon as the launcher pod is
            // up (it does not require the VM to have already booted).
            if !is_primary_udn {
                if let (Some(ref ns), Some(ref n)) = (&namespace, &name) {
                    let api_socket = runtime_dir.root().join("ch.sock");
                    action::spawn_action_loop(ns.clone(), n.clone(), api_socket);
                }
            }

            // Hot-plugged volumes (hotplug.rs): Cloud Hypervisor guests whose
            // pod mounts kubelet's volumeDevices directory. Before the launch,
            // so the features it reports include hotplug-volumes.
            if !is_primary_udn && !intent.is_sandbox() && intent.hypervisor() == "cloud-hypervisor"
            {
                if let (Some(ref ns), Some(ref n)) = (&namespace, &name) {
                    let vsock = intent
                        .vsock
                        .is_some()
                        .then(|| runtime_dir.root().join("vsock.sock"));
                    hotplug::spawn(
                        ns.clone(),
                        n.clone(),
                        runtime_dir.root().join("ch.sock"),
                        vsock,
                    );
                }
            }

            // A warm slot: say when the guest agent first answers, the point
            // from which a checkout can hand it a workload (agent_ready.rs).
            if intent.sandbox_warm_slot && intent.vsock.is_some() && !is_primary_udn {
                if let (Some(ref ns), Some(ref n)) = (&namespace, &name) {
                    agent_ready::spawn(
                        runtime_dir.root().join("vsock.sock"),
                        ns.clone(),
                        n.clone(),
                    );
                }
            }

            // on_socket_ready: skipped in receiver mode. CH on a
            // receiver pod has no VM at socket-ready time (it's an
            // empty VMM awaiting receive-migration); reporting
            // "guest running" here would be a lie. The action loop's
            // dispatch_migration_receive path verifies vm_info
            // state=Running post-receive (W1 gate from PR-B); a
            // future follow-up may add an
            // on-migration-receive-success runtime report. For PR-C
            // operators verify destination success via the
            // migration-status: ready annotation OR via vm_info
            // directly.
            // report_cr is computed once above, next to report_running — the pod-annotation
            // report + lease poller still run when it is false.
            let on_socket_ready = if intent.is_migration_receiver() || is_primary_udn {
                None
            } else {
                namespace.as_ref().zip(name.as_ref()).map(|_| {
                    let ns = namespace.clone().unwrap();
                    let name = name.clone().unwrap();
                    let guest = guest_name.clone().unwrap_or_else(|| name.clone());
                    let rt_clone = Arc::clone(&rt);
                    // A clone restored copyonwrite reports how much of its RAM
                    // is shared with other clones of its snapshot (#869).
                    let report_memory = intent.restore_memory_mode() == Some("copyonwrite");
                    // What a checkout may ask of this sandbox's bridge (empty for
                    // a guest, which has none).
                    let has_stage = intent
                        .filesystems
                        .as_ref()
                        .is_some_and(|f| f.iter().any(|fs| fs.tag == warm_artifacts::STAGE_TAG));
                    let features = if intent.kernel_boot.is_some() {
                        bridge::advertised(has_stage)
                    } else {
                        String::new()
                    };
                    let api_socket = runtime_dir.api_socket();
                    move |pid: u32, serial_socket_path: String, hypervisor: String| {
                        log::info!(
                            "socket_ready pid={} serial={} hypervisor={}",
                            pid,
                            serial_socket_path,
                            hypervisor
                        );
                        // The Cloud Hypervisor version, recorded on the pod so a
                        // snapshot can record what captured it (never for QEMU).
                        let ch_version = (hypervisor == "cloud-hypervisor")
                            .then(|| {
                                action::probe_ch_version(
                                    &swift_ch_client::ApiClient::new(&api_socket)
                                        .with_timeout(std::time::Duration::from_secs(5)),
                                )
                            })
                            .flatten();
                        // What this launcher's Cloud Hypervisor supports; only
                        // when it has an event stream.
                        let launcher_features =
                            report::launcher_features(crate::migevents::stream().and_then(|_| {
                                ch_version
                                    .as_ref()
                                    .and_then(|v| v.major_minor())
                                    .map(|(major, _)| major)
                            }));
                        let ch_version = ch_version.map(|v| v.build_version).unwrap_or_default();
                        rt_clone.block_on(async {
                            let client = match kube_client::create_client().await {
                                Ok(c) => c,
                                Err(e) => {
                                    log::warn!("kube client unavailable ({}), skipping report", e);
                                    return;
                                }
                            };
                            if report_cr {
                                if let Err(e) =
                                    report::report_guest_running(&client, &ns, &guest, true, None)
                                        .await
                                {
                                    log::error!("report_running_failed: {}", e);
                                } else {
                                    log::info!("guest_running_reported");
                                }
                            }
                            if let Err(e) = report::report_guest_runtime(
                                &client,
                                &ns,
                                &name,
                                pid,
                                serial_socket_path.as_str(),
                                hypervisor.as_str(),
                                features.as_str(),
                                launcher_features.as_str(),
                                ch_version.as_str(),
                            )
                            .await
                            {
                                log::error!("report_runtime_failed: {}", e);
                            } else {
                                log::info!("guest_runtime_reported");
                            }
                        });
                        if report_memory && hypervisor == "cloud-hypervisor" {
                            memreport::spawn(Arc::clone(&rt_clone), ns.clone(), name.clone(), pid);
                        }
                    }
                })
            };

            // Phase 3a D2: on abnormal exit while we were a migration receiver, write
            // `migration-status: failed` paired with the last-observed
            // action-id so the controller doesn't stall on a never-
            // arriving terminal status. The watchdog's `decide_watchdog`
            // is the canonical write-once guard for the D1+D2 race.
            let watchdog_dst = intent.is_migration_receiver();
            // Graceful shutdown: handle SIGTERM (swiftletd is PID 1, so without a
            // handler the kernel drops it and the kubelet SIGKILLs the hypervisor at
            // the end of the grace period). Installed before launch::run blocks.
            // A sandbox drains and then stops its microVM instead.
            if let Some(t) = &intent.sandbox_termination {
                shutdown::set_drain(std::time::Duration::from_millis(t.drain_ms));
            }
            shutdown::spawn_sigterm_handler(
                shutdown::PowerTarget::for_hypervisor(
                    intent.hypervisor(),
                    runtime_dir.api_socket(),
                    runtime_dir.root().join("qmp.sock"),
                ),
                if intent.is_sandbox() {
                    shutdown::Mode::Sandbox
                } else {
                    shutdown::Mode::Guest
                },
            );
            // Restricted sandboxes: keep the platform egress deny list current
            // (no-op when the pod carries none).
            if intent.is_sandbox() {
                egress_deny::spawn_if_present();
                // Mode brokered needs the bridge to start the guest's vsock
                // forwarder; on an older kernel the guest has no way out.
                if egress_vsock::enabled() {
                    if let Err(msg) = bridge::require("egress-vsock", "network mode brokered") {
                        log::error!("{}", msg);
                        if let (Ok(ns), Ok(n)) = (env::var("POD_NAMESPACE"), env::var("POD_NAME")) {
                            if let Ok(rt) = tokio::runtime::Builder::new_current_thread()
                                .enable_all()
                                .build()
                            {
                                let _ = rt.block_on(report::report_kernel_error(&ns, &n, &msg));
                            }
                        }
                        std::process::exit(1);
                    }
                }
                // Modes proxied and brokered: the guest's only way out.
                // Without it the guest would boot with no egress and no
                // explanation.
                let proxied = matches!(
                    env::var("KUBESWIFT_SANDBOX_EGRESS").as_deref(),
                    Ok("proxied") | Ok("brokered")
                );
                let spawned = egress_broker::spawn_if_proxied(runtime_dir.root());
                if spawned.is_ok() && proxied {
                    // The egress path listens: EgressProxyReady.
                    let what = if env::var("KUBESWIFT_EGRESS_PROXY").as_deref() == Ok("container") {
                        "proxy"
                    } else {
                        "broker"
                    };
                    if let (Ok(ns), Ok(n)) = (env::var("POD_NAMESPACE"), env::var("POD_NAME")) {
                        if let Ok(rt) = tokio::runtime::Builder::new_current_thread()
                            .enable_all()
                            .build()
                        {
                            if let Err(e) = rt.block_on(report::report_egress_ready(&ns, &n, what))
                            {
                                log::warn!("egress_ready_report_failed: {}", e);
                            }
                        }
                    }
                }
                if let Err(e) = spawned {
                    log::error!("egress_broker_start_failed: {}", e);
                    if let (Ok(ns), Ok(n)) = (env::var("POD_NAMESPACE"), env::var("POD_NAME")) {
                        if let Ok(rt) = tokio::runtime::Builder::new_current_thread()
                            .enable_all()
                            .build()
                        {
                            let _ = rt.block_on(report::report_egress_error(&ns, &n, &e));
                        }
                    }
                    std::process::exit(1);
                }
            }
            let result = launch::run(&intent, &runtime_dir, on_socket_ready);
            let abnormal_exit_detail: Option<String> = match &result {
                Ok((exit_status, _, _)) if !exit_status.success() => {
                    Some(format!("vm_exited_nonzero code={:?}", exit_status.code()))
                }
                Ok(_) => None,
                Err(e) => Some(format!("launch_error: {}", e)),
            };
            if watchdog_dst {
                if let (Some(detail), Some(ref ns), Some(ref n)) =
                    (&abnormal_exit_detail, &namespace, &name)
                {
                    rt.block_on(action::write_migration_failed_on_abnormal_exit(
                        ns, n, detail,
                    ));
                }
            }
            match result {
                Ok((exit_status, _pid, serial_socket_path)) => {
                    // Sandbox: recover the workload's exit code from the console file
                    // (the bridge-init emits `KUBESWIFT-EXIT-CODE=<n>` before powering
                    // off — CH has exited now, so the file is complete) and write it to
                    // a pod annotation for the SwiftSandbox controller. Best-effort: a
                    // missing marker leaves status.exitCode unset, not wrong.
                    // is_sandbox, not sandbox_rootfs_path: a virtio-fs rootfs has no
                    // block path, so gating on the path skipped virtio-fs sandboxes
                    // entirely and a failed workload fell back to the launcher's
                    // exit code (0) — reported Completed.
                    if intent.is_sandbox() {
                        if let (Some(ref ns), Some(ref n)) = (&namespace, &name) {
                            let console = format!("{}.log", serial_socket_path);
                            match report::read_console_tail(
                                &console,
                                report::SANDBOX_CONSOLE_TAIL_BYTES,
                            ) {
                                Ok(text) => match report::parse_sandbox_exit_code(&text) {
                                    Some(code) => rt.block_on(async {
                                        match kube_client::create_client().await {
                                            Ok(client) => {
                                                if let Err(e) = report::report_sandbox_exit(
                                                    &client, ns, n, code,
                                                )
                                                .await
                                                {
                                                    log::error!("report_sandbox_exit_failed: {}", e);
                                                } else {
                                                    log::info!("sandbox_exit_reported code={}", code);
                                                }
                                            }
                                            Err(e) => log::warn!(
                                                "kube client unavailable ({}); skipping sandbox exit report",
                                                e
                                            ),
                                        }
                                    }),
                                    None => log::warn!(
                                        "sandbox_exit_code_marker_not_found in {}",
                                        console
                                    ),
                                },
                                Err(e) => {
                                    log::warn!("sandbox console read failed {}: {}", console, e)
                                }
                            }
                        }
                    }
                    // spec.outputs: the microVM and its virtiofsd are gone, so the
                    // guest can no longer write them. Collect only after a
                    // workload exit 0 the bridge reported (it prints the marker
                    // after syncing the outputs).
                    if !prepared_outputs.is_empty() {
                        let console = format!("{}.log", serial_socket_path);
                        let code =
                            report::read_console_tail(&console, report::SANDBOX_CONSOLE_TAIL_BYTES)
                                .ok()
                                .and_then(|t| report::parse_sandbox_exit_code(&t));
                        let reports: Vec<outputs::Report> = prepared_outputs
                            .iter()
                            .map(|p| match code {
                                _ if shutdown::terminating() => outputs::Report::skipped(
                                    &p.intent.name,
                                    "Deleted",
                                    "the sandbox was deleted before the workload finished",
                                ),
                                Some(0) => outputs::collect(p, Path::new(outputs::SPOOL_DIR), &shutdown::terminating),
                                Some(c) => outputs::Report::skipped(
                                    &p.intent.name,
                                    "WorkloadFailed",
                                    &format!("the workload exited {}; nothing is exported", c),
                                ),
                                None => outputs::Report::skipped(
                                    &p.intent.name,
                                    "OutputCollectionFailed",
                                    "no workload exit code: the output may be incomplete, so nothing is exported",
                                ),
                            })
                            .collect();
                        for r in &reports {
                            log::info!(
                                "output name={} state={} reason={} bytes={} entries={}",
                                r.name,
                                r.state,
                                r.reason,
                                r.content_bytes,
                                r.entries
                            );
                        }
                        if let (Some(ref ns), Some(ref n)) = (&namespace, &name) {
                            if let Err(e) = rt.block_on(report::report_outputs(ns, n, &reports)) {
                                log::error!("report_outputs_failed: {}", e);
                            }
                        }
                    }
                    if exit_status.success() {
                        // W22 (PR #46 follow-up cluster re-walkthrough):
                        // when CH exits cleanly because vm.send-migration
                        // succeeded (src side of a live migration), the
                        // guest is NOT stopped — it's running on the dst
                        // pod. Writing GuestRunning=False/VmStopped here
                        // races with swiftletd-on-dst's W16
                        // GuestRunning=True write on the same SwiftGuest
                        // condition; non-deterministic outcome leaves the
                        // SwiftGuest stuck at GuestRunning=False.
                        // action::migration_send_completed_clean() returns
                        // true iff dispatch_migration_send hit its W1-gate
                        // success path; suppress the VmStopped write so
                        // dst's GuestRunning=True is the authoritative
                        // post-migration state.
                        if action::migration_send_completed_clean() {
                            log::info!(
                                "vm_exited_post_send_migration; skipping VmStopped report (W22)"
                            );
                            // W23 (PR #46 follow-up cluster re-walkthrough,
                            // post-W22): wait for the action loop's terminal
                            // `migration-status: complete` write to land
                            // before exiting. W22's flag-set-and-skip path
                            // removed the implicit ~tens-of-ms apiserver
                            // round-trip from the previous report_running
                            // call, exposing a race where main exited
                            // before the action loop's separate-thread
                            // tokio runtime could complete its kube
                            // client patch — leaving src pod's
                            // migration-status at "running" forever and
                            // stalling the controller until spec.timeout.
                            //
                            // 10s bounded timeout — typical apiserver
                            // Patch is sub-100ms p50, sub-1s p99; 10s
                            // gives 100x headroom over normal latency.
                            // Timeout-expiry path logs warn and exits
                            // anyway — controller's spec.timeout (5min
                            // default) is the ultimate floor for stuck-
                            // migration detection.
                            //
                            // Waits for THIS send's write, not any send's
                            // signal: an earlier failed or cancelled send
                            // on this pod left a permit that used to end
                            // the wait at once (see
                            // action::wait_for_send_complete_written).
                            let waited = rt.block_on(action::wait_for_send_complete_written(
                                std::time::Duration::from_secs(10),
                            ));
                            if waited {
                                log::info!("w23_terminal_write_signal_received; safe to exit");
                            } else {
                                log::warn!(
                                    "w23_terminal_write_signal_timeout after 10s; exiting anyway (controller spec.timeout will detect any stuck migration)"
                                );
                            }
                        } else {
                            log::info!("vm_stopped_gracefully");
                            report_running(false, Some("VmStopped"));
                        }
                    } else if shutdown::vm_stopped_by_termination() {
                        // The sandbox was deleted and its drain is over: a
                        // stop, not a failure, so the launcher pod ends
                        // Succeeded. A suspended microVM is stopped the same
                        // way once its state is on the node.
                        if shutdown::suspended() {
                            log::info!("vm_stopped_after_suspend");
                            report_running(false, Some("Suspended"));
                        } else {
                            log::info!("vm_stopped_by_termination");
                            report_running(false, Some("VmStopped"));
                        }
                    } else {
                        log::warn!("vm_exited_nonzero code={:?}", exit_status.code());
                        report_running(false, Some("VmFailed"));
                        std::process::exit(1);
                    }
                }
                Err(e) => {
                    log::error!("launch_error: {}", e);
                    // A sandbox resume that could not start: the controller
                    // reports why (SnapshotLost) instead of a bare exit code.
                    if intent.is_sandbox() && intent.is_restore() {
                        if let (Some(ref ns), Some(ref n)) = (&namespace, &name) {
                            let json = serde_json::json!({"ok": false, "error": format!("restore: {}", e)})
                                .to_string();
                            if let Err(err) = rt.block_on(report::report_resume_sync(ns, n, &json))
                            {
                                log::error!("report_resume_sync_failed: {}", err);
                            }
                        }
                    }
                    report_running(false, Some("VmFailed"));
                    std::process::exit(1);
                }
            }
        }
        Err(intent::LoadError::Mismatch(msg)) => {
            // Not the intent this pod was built for: someone else wrote the
            // ConfigMap. Nothing in it is used.
            log::error!("intent_refused: {}", msg);
            if let (Ok(ns), Ok(n)) = (env::var("POD_NAMESPACE"), env::var("POD_NAME")) {
                if let Ok(rt) = tokio::runtime::Builder::new_current_thread()
                    .enable_all()
                    .build()
                {
                    let _ = rt.block_on(report::report_intent_error(&ns, &n, &msg));
                }
            }
            std::process::exit(1);
        }
        Err(intent::LoadError::Other(e)) => {
            log::error!("intent_load_error: {}", e);
            std::process::exit(1);
        }
    }
}
