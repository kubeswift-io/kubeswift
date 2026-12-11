#!/usr/bin/env bash
#
# Tenant CSI end-to-end test: the kubeswift-csi driver (csi.kubeswift.io)
# against real guests and real hot-plugged volumes.
#
# It makes the calls a tenant cluster's external-provisioner, external-attacher
# and kubelet make, in their order, with test/storage/csiclient:
#   - the controller plugin runs here, as the ServiceAccount and Role from
#     config/csi/infra-controller.yaml (a token kubeconfig, so a missing RBAC
#     verb fails the test), without a tenant kubeconfig: node ids are guest names;
#   - the node plugin runs inside two guests, as the tenant's DaemonSet would.
# Checks:
#   - CreateVolume makes a labelled Block PVC; a PVC without the label is
#     refused (NotFound) by every call;
#   - publish to guest A attaches it (SwiftVolumeAttachment Attached, serial);
#     publish of the same volume to guest B is refused (FailedPrecondition);
#     DeleteVolume of an attached volume is refused (FailedPrecondition);
#   - in guest A: NodeGetInfo (node id, 16 volumes), stage formats + mounts,
#     publish bind-mounts, a file is written; unpublish and unstage unmount;
#   - unpublish from A detaches (the guest agent confirms), publish to B, the
#     file is read back in B: the volume moved between guests with its data;
#   - a raw block volume: published to A as a device file, written and read;
#   - DeleteVolume removes the PVC.
#
# What it does not cover: the tenant cluster itself (sidecars, kubelet, the
# CAPKS tenant-csi flavor). Those are upstream components wired by CAPKS.
#
# Subcommands:
#   ./tenant-csi.sh validate   # run everything; cleans up on success
#   ./tenant-csi.sh cleanup    # delete the test namespace and guest class
#
# Prerequisites:
#   - KubeSwift with volume hotplug on (swiftGuest.volumeHotplug.enabled=true)
#   - two KVM nodes, or one: NODE_A / NODE_B pin the guests (default: scheduler)
#   - Go, ssh-keygen and kubectl here; the guests reach the internet only to
#     import IMAGE_URL (skipped when NS already has a Ready SwiftImage $IMAGE)
#   - INFRA_SC: StorageClass for volumes and root disks (default: the default)
#
# Acceptance: exit 0 on success. Non-zero on any check failing.

set -euo pipefail

NS="${NS:-tenant-csi-e2e}"
CLUSTER="${CLUSTER:-e2e}"
IMAGE="${IMAGE:-ubuntu-noble}"
IMAGE_URL="${IMAGE_URL:-https://cloud-images.ubuntu.com/noble/current/noble-server-cloudimg-amd64.img}"
CLASS="${CLASS:-tenant-csi-e2e}"
INFRA_SC="${INFRA_SC:-}"
NODE_A="${NODE_A:-}"
NODE_B="${NODE_B:-}"
TIMEOUT="${TIMEOUT:-600}"
OWNED="kubeswift.io/test=tenant-csi"

REPO="$(cd "$(dirname "$0")/../.." && pwd)"
WORK=""
CSI_PID=""

log() { printf '==> %s\n' "$*"; }
die() {
	printf 'FAIL: %s\n' "$*" >&2
	printf '      left for inspection; remove with: %s cleanup\n' "$0" >&2
	exit 1
}

cleanup() {
	kubectl delete namespace "$NS" --ignore-not-found --wait=true --timeout=300s >/dev/null || true
	kubectl delete swiftguestclass "$CLASS" --ignore-not-found >/dev/null
	log "deleted namespace $NS and SwiftGuestClass $CLASS"
}

on_exit() {
	[ -n "$CSI_PID" ] && kill "$CSI_PID" 2>/dev/null || true
	[ -n "$WORK" ] && rm -rf "$WORK"
}

# wait_for SECONDS DESCRIPTION COMMAND...: run COMMAND until it succeeds.
wait_for() {
	local deadline=$((SECONDS + $1)) what=$2
	shift 2
	until "$@" >/dev/null 2>&1; do
		((SECONDS < deadline)) || die "timed out waiting for $what"
		sleep 5
	done
}

ctl() { "$WORK/csiclient" -endpoint "unix://$WORK/c.sock" "$@"; }

launcher() { kubectl -n "$NS" get swiftguest "$1" -o jsonpath='{.status.podRef.name}'; }
guest_ip() { kubectl -n "$NS" get swiftguest "$1" -o jsonpath='{.status.network.primaryIP}'; }

# gssh GUEST COMMAND: run COMMAND as ubuntu in GUEST, through its launcher.
# Standard input is passed through.
gssh() {
	kubectl -n "$NS" exec -i "$(launcher "$1")" -c launcher -- \
		ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR \
		-o ConnectTimeout=10 -i /tmp/tenant-csi-key "ubuntu@$(guest_ip "$1")" "$2"
}

# node GUEST ARGS...: csiclient against the node plugin inside GUEST.
node() {
	local g=$1
	shift
	gssh "$g" "sudo /usr/local/bin/csiclient -endpoint unix:///run/kcsi.sock $*"
}

guest() {
	local name=$1 nodename=$2
	{
		cat <<EOF
apiVersion: swift.kubeswift.io/v1alpha1
kind: SwiftGuest
metadata:
  name: $name
  namespace: $NS
  labels: {kubeswift.io/test: tenant-csi}
spec:
  imageRef: {name: $IMAGE}
  guestClassRef: {name: $CLASS}
  seedProfileRef: {name: tenant-csi}
  guestAgent: {enabled: true}
EOF
		[ -z "$nodename" ] || echo "  nodeName: $nodename"
	} | kubectl apply -f - >/dev/null
}

# prepare_guest GUEST: wait for it, stage the key in its launcher, install
# the driver and the client, start the node plugin.
prepare_guest() {
	local g=$1 pod
	wait_for "$TIMEOUT" "SwiftGuest $g Running with an IP" \
		sh -c "kubectl -n $NS get swiftguest $g -o jsonpath='{.status.phase} {.status.network.primaryIP}' | grep -q '^Running [0-9]'"
	pod=$(launcher "$g")
	kubectl -n "$NS" exec -i "$pod" -c launcher -- sh -c 'umask 077; cat > /tmp/tenant-csi-key' <"$WORK/key"
	wait_for 300 "ssh into $g" gssh "$g" true
	wait_for 300 "the guest agent in $g" gssh "$g" "systemctl is-active kubeswift-guest-agent"
	for bin in kubeswift-csi csiclient; do
		gssh "$g" "sudo sh -c 'cat > /usr/local/bin/$bin && chmod 0755 /usr/local/bin/$bin'" <"$WORK/$bin"
	done
	gssh "$g" "sudo systemd-run --unit kcsi /usr/local/bin/kubeswift-csi --mode node --node-id $g --endpoint unix:///run/kcsi.sock" >/dev/null 2>&1
	wait_for 60 "the node plugin in $g" gssh "$g" "test -S /run/kcsi.sock"
	log "$g ready on $(kubectl -n "$NS" get pod "$pod" -o jsonpath='{.spec.nodeName}')"
}

validate() {
	kubectl -n kubeswift-system get deploy controller-manager -o jsonpath='{.spec.template.spec.containers[0].args}' |
		grep -q -- '--volume-hotplug=true' || die "volume hotplug is off: set swiftGuest.volumeHotplug.enabled=true"

	WORK=$(mktemp -d /tmp/tcsi.XXXXXX)
	trap on_exit EXIT
	log "building kubeswift-csi and csiclient"
	(cd "$REPO" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o "$WORK/kubeswift-csi" ./cmd/kubeswift-csi &&
		CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o "$WORK/csiclient" ./test/storage/csiclient)
	ssh-keygen -q -t ed25519 -N '' -C tenant-csi-e2e -f "$WORK/key"

	kubectl create namespace "$NS" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
	cat <<EOF | kubectl apply -f - >/dev/null
apiVersion: swift.kubeswift.io/v1alpha1
kind: SwiftGuestClass
metadata:
  name: $CLASS
  labels: {kubeswift.io/test: tenant-csi}
spec:
  cpu: 1
  memory: 1Gi
  rootDisk: {size: 10Gi, format: raw}
  storage: {volumeMode: Block${INFRA_SC:+, storageClassName: $INFRA_SC}}
EOF
	# The guest-agent sample, plus this run's key for the default user.
	{
		sed -n '/^apiVersion/,$p' "$REPO/config/samples/seed-profiles/guest-agent.yaml" |
			sed "s/^  name: guest-agent$/  name: tenant-csi\n  namespace: $NS/"
		printf '    ssh_authorized_keys:\n      - %s\n' "$(cat "$WORK/key.pub")"
	} | kubectl apply -f - >/dev/null

	if [ "$(kubectl -n "$NS" get swiftimage "$IMAGE" -o jsonpath='{.status.phase}' 2>/dev/null)" != Ready ]; then
		log "importing SwiftImage $IMAGE"
		cat <<EOF | kubectl apply -f - >/dev/null
apiVersion: image.kubeswift.io/v1alpha1
kind: SwiftImage
metadata:
  name: $IMAGE
  namespace: $NS
  labels: {kubeswift.io/test: tenant-csi}
spec:
  format: qcow2
  rootDisk: {size: 10Gi}
  source: {http: {url: "$IMAGE_URL"}}
EOF
		kubectl -n "$NS" wait --for=jsonpath='{.status.phase}'=Ready "swiftimage/$IMAGE" --timeout="${TIMEOUT}s" >/dev/null ||
			die "SwiftImage $IMAGE not Ready"
	fi
	guest tcsi-a "$NODE_A"
	guest tcsi-b "$NODE_B"

	# The controller plugin, as its reference ServiceAccount.
	awk 'BEGIN { RS = "---\n" } /\nkind: (ServiceAccount|Role|RoleBinding)\n/ { printf "---\n%s", $0 }' \
		"$REPO/config/csi/infra-controller.yaml" | sed "s/TENANT_NAMESPACE/$NS/g" | kubectl apply -f - >/dev/null
	local server ca token
	server=$(kubectl config view --minify --raw -o jsonpath='{.clusters[0].cluster.server}')
	ca=$(kubectl config view --minify --raw -o jsonpath='{.clusters[0].cluster.certificate-authority-data}')
	[ -n "$ca" ] || die "the current kubeconfig has no inline certificate-authority-data"
	token=$(kubectl -n "$NS" create token kubeswift-csi-controller --duration=2h)
	cat >"$WORK/kubeconfig" <<EOF
apiVersion: v1
kind: Config
clusters: [{name: c, cluster: {server: "$server", certificate-authority-data: "$ca"}}]
users: [{name: u, user: {token: "$token"}}]
contexts: [{name: c, context: {cluster: c, user: u, namespace: $NS}}]
current-context: c
EOF
	KUBECONFIG="$WORK/kubeconfig" "$WORK/kubeswift-csi" --mode controller --namespace "$NS" --cluster "$CLUSTER" \
		--endpoint "unix://$WORK/c.sock" >"$WORK/controller.log" 2>&1 &
	CSI_PID=$!
	wait_for 30 "the controller plugin" test -S "$WORK/c.sock"

	prepare_guest tcsi-a
	prepare_guest tcsi-b

	local scparam="" vol serial info marker got blk
	[ -z "$INFRA_SC" ] || scparam="-param infraStorageClass=$INFRA_SC"
	log "CreateVolume"
	vol=$(ctl create -name pvc-e2e-fs -size 1073741824 $scparam)
	[ "$(kubectl -n "$NS" get pvc "$vol" -o jsonpath='{.metadata.labels.csi\.kubeswift\.io/cluster} {.spec.volumeMode}')" = "$CLUSTER Block" ] ||
		die "PVC $vol is not a labelled Block claim"
	kubectl -n "$NS" create -f - >/dev/null <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: not-the-drivers, namespace: $NS}
spec: {accessModes: [ReadWriteOnce], volumeMode: Block, resources: {requests: {storage: 1Gi}}}
EOF
	ctl publish -volume not-the-drivers -node tcsi-a -expect NotFound >/dev/null || die "a foreign PVC was publishable"
	ctl delete -volume not-the-drivers >/dev/null
	kubectl -n "$NS" get pvc not-the-drivers >/dev/null 2>&1 || die "DeleteVolume removed a PVC the driver does not own"

	log "publish to tcsi-a"
	serial=$(ctl publish -volume "$vol" -node tcsi-a)
	[ "$(kubectl -n "$NS" get sva -l "csi.kubeswift.io/volume=$vol" -o jsonpath='{.items[0].status.phase} {.items[0].status.serial}')" = "Attached $serial" ] ||
		die "no Attached SwiftVolumeAttachment with serial $serial"
	ctl publish -volume "$vol" -node tcsi-b -expect FailedPrecondition >/dev/null || die "an attached RWO volume was published to a second guest"
	ctl delete -volume "$vol" -expect FailedPrecondition >/dev/null || die "an attached volume was deletable"

	info=$(node tcsi-a info)
	[ "$info" = "tcsi-a 16" ] || die "NodeGetInfo in tcsi-a: $info"
	marker="tenant-csi-$RANDOM-$(date +%s)"
	node tcsi-a stage -volume "$vol" -serial "$serial" -staging /run/kcsi/stage
	node tcsi-a nodepublish -volume "$vol" -serial "$serial" -staging /run/kcsi/stage -target /run/kcsi/target
	gssh tcsi-a "findmnt -n -o FSTYPE /run/kcsi/target | grep -qx ext4 && echo $marker | sudo tee /run/kcsi/target/marker >/dev/null && sync" ||
		die "tcsi-a: no ext4 at the target path, or the write failed"
	node tcsi-a nodeunpublish -volume "$vol" -target /run/kcsi/target
	node tcsi-a unstage -volume "$vol" -staging /run/kcsi/stage
	gssh tcsi-a "! findmnt /run/kcsi/stage && ! findmnt /run/kcsi/target" || die "tcsi-a: still mounted after unstage"

	log "move to tcsi-b"
	ctl unpublish -volume "$vol" -node tcsi-a
	[ -z "$(kubectl -n "$NS" get sva -l "csi.kubeswift.io/volume=$vol" -o name)" ] || die "attachment left after unpublish"
	serial=$(ctl publish -volume "$vol" -node tcsi-b)
	node tcsi-b stage -volume "$vol" -serial "$serial" -staging /run/kcsi/stage
	node tcsi-b nodepublish -volume "$vol" -serial "$serial" -staging /run/kcsi/stage -target /run/kcsi/target
	got=$(gssh tcsi-b "sudo cat /run/kcsi/target/marker")
	[ "$got" = "$marker" ] || die "tcsi-b read '$got', want '$marker'"
	node tcsi-b nodeunpublish -volume "$vol" -target /run/kcsi/target
	node tcsi-b unstage -volume "$vol" -staging /run/kcsi/stage
	ctl unpublish -volume "$vol" -node tcsi-b

	log "raw block volume on tcsi-a"
	blk=$(ctl create -name pvc-e2e-blk -block $scparam)
	serial=$(ctl publish -volume "$blk" -node tcsi-a -block)
	node tcsi-a nodepublish -block -volume "$blk" -serial "$serial" -target /run/kcsi/blk
	got=$(gssh tcsi-a "echo $marker | sudo dd of=/run/kcsi/blk bs=512 count=1 conv=sync,fsync status=none &&
		sudo dd if=/run/kcsi/blk bs=512 count=1 status=none | tr -d '\0'")
	[ "$got" = "$marker" ] || die "block device read '$got', want '$marker'"
	node tcsi-a nodeunpublish -volume "$blk" -target /run/kcsi/blk
	ctl unpublish -volume "$blk" -node tcsi-a

	log "DeleteVolume"
	ctl delete -volume "$vol"
	ctl delete -volume "$blk"
	wait_for 120 "the driver's PVCs to go" sh -c "! kubectl -n $NS get pvc $vol $blk"

	kill "$CSI_PID"
	CSI_PID=""
	cleanup
	log "PASS"
}

case "${1:-}" in
validate) validate ;;
cleanup) cleanup ;;
*)
	echo "usage: $0 validate|cleanup" >&2
	exit 2
	;;
esac
