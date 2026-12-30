// Package migrationsidecar is the single source of truth for the Phase 3c
// live-migration mTLS stunnel sidecar contract: the image, container name,
// mount paths, env keys, role values, and the controller<->sidecar
// annotation keys.
//
// It exists because the two controllers that touch the sidecar cannot
// import each other:
//   - the SwiftMigration controller injects the DESTINATION sidecar and
//     (PR 3d) stamps the source pod's dst-ip / peer-san annotations,
//   - the SwiftGuest controller injects the SOURCE sidecar and the
//     downward-API volume that surfaces those annotations to it,
//
// and swiftmigration already imports swiftguest (a cycle the other way).
// Centralising the contract here keeps the annotation keys the controller
// WRITES identical to the files the sidecar READS — a drift here would
// silently break mTLS (the sidecar would idle forever waiting on a key the
// controller never sets).
package migrationsidecar

import "os"

const (
	// ImageEnv overrides the sidecar image; ImageDefault is the fallback.
	// The release pipeline sets ImageEnv to the version-stamped tag.
	ImageEnv     = "KUBESWIFT_MIGRATION_STUNNEL_IMAGE"
	ImageDefault = "ghcr.io/kubeswift-io/kubeswift/migration-stunnel:latest"

	// ContainerName is the sidecar container name on both src and dst pods.
	// Distinct from the launcher container so launcher-by-name lookups
	// never mistake it.
	ContainerName = "migration-stunnel"

	// ClientContainerName is the TLS client sidecar on a migration's
	// DESTINATION pod, next to the server (which has ContainerName). Once the
	// guest runs there, the pod is the source of its next migration. The
	// server keeps ContainerName so that a controller from before the client
	// was added still sees a server there, and refuses the next migration
	// instead of copying a pod it does not understand.
	ClientContainerName = "migration-stunnel-client"

	// ConfigMapName carries server.conf + client.conf (PR 2). Provisioned
	// in the system namespace by the Helm chart / kustomize overlay and
	// copied into guest namespaces by the SwiftGuest controller.
	ConfigMapName = "kubeswift-migration-stunnel"

	// Mount paths (match the PR 2 entrypoint defaults + the cert/key/CAfile
	// paths baked into the PR 2 stunnel configs).
	ConfigDir = "/etc/stunnel-config"  // ConfigMap (server.conf/client.conf)
	TLSDir    = "/etc/migration-tls"   // identity Secret (tls.crt/key/ca.crt)
	InputDir  = "/etc/migration-input" // downward-API inputs (client only)

	// Pod volume names.
	ConfigVolumeName = "migration-stunnel-config"
	CertVolumeName   = "migration-tls"
	InputVolumeName  = "migration-input"

	// ClientCertVolumeName is the per-guest identity on a destination pod,
	// where CertVolumeName is the node identity its server presents.
	ClientCertVolumeName = "migration-tls-client"

	// Env keys the entrypoint reads.
	EnvRole      = "STUNNEL_ROLE"
	EnvConfigDir = "STUNNEL_CONFIG_DIR"
	EnvInputDir  = "STUNNEL_INPUT_DIR"
	EnvCheckHost = "CHECK_HOST" // server: peer SAN by env; client reads InputDir
	EnvDstPodIP  = "DST_POD_IP" // server never sets it; client reads InputDir

	// EnvFollowInputs marks a client sidecar whose entrypoint restarts
	// stunnel when its inputs change. Sidecars injected before it existed
	// start stunnel once, on the first destination they are given, and keep
	// tunnelling there for the life of the pod: a second migration from that
	// pod cannot reach its destination. The SwiftMigration controller refuses
	// one up front (sourceSidecarStale).
	EnvFollowInputs      = "STUNNEL_FOLLOW_INPUTS"
	EnvFollowInputsValue = "1"

	// Role values.
	RoleServer = "server" // destination: TLS server, inputs by env at start
	RoleClient = "client" // source: TLS client, idle-polls InputDir + TLSDir

	// EnvMTLSEnabled is set on the LAUNCHER container (not the sidecar) by
	// the SwiftGuest controller when mTLS is enabled; the dst launcher
	// inherits it via newDstPod's DeepCopy. swiftletd reads it at startup
	// to enter "secured mode" (Phase 3c PR 4): it then (a) validates the
	// migration target_url/listen_url is a loopback address and rejects
	// otherwise (S1 — the URL becomes untrusted), and (b) bypasses the
	// plaintext-ack gate (the channel is TLS). The string MUST match the
	// constant swiftletd reads (rust/swiftletd/src/action.rs).
	EnvMTLSEnabled      = "KUBESWIFT_MIGRATION_MTLS"
	EnvMTLSEnabledValue = "1"

	// Controller-stamped SOURCE-pod annotations. The SwiftGuest controller's
	// downward-API volume projects these into InputFileDstIP / InputFilePeerSAN
	// under InputDir; the SwiftMigration controller (PR 3d) writes them when a
	// migration starts. These two keys are the load-bearing contract — keep
	// the writer (swiftmigration) and the reader (this volume) in lockstep.
	AnnotationDstPodIP = "kubeswift.io/migration-dst-ip"
	AnnotationPeerSAN  = "kubeswift.io/migration-peer-san"

	// AnnotationIdentityMigration, on the per-guest identity Secret, is the
	// UID of the migration that last wrote a node identity into it. Only that
	// migration clears it when it ends.
	AnnotationIdentityMigration = "kubeswift.io/migration-uid"

	// Downward-API projected file names under InputDir (what the entrypoint
	// reads).
	InputFileDstIP   = "dst-ip"
	InputFilePeerSAN = "peer-san"
)

// Image returns the sidecar image, from ImageEnv or ImageDefault.
func Image() string {
	if img := os.Getenv(ImageEnv); img != "" {
		return img
	}
	return ImageDefault
}
