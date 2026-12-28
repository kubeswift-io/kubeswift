#!/bin/sh
# Launcher entrypoint: when network enabled, start dnsmasq then exec swiftletd.
# Otherwise exec swiftletd directly.
set -e

INTENT_PATH="${KUBESWIFT_INTENT_PATH:-/var/lib/kubeswift/intent/runtime-intent.json}"
RUN_DIR="${KUBESWIFT_RUN_DIR:-/var/lib/kubeswift/run}"

# NOTE: an earlier attempt set cgroup-v2 memory.high here to dodge the
# memory-snapshot launcher OOM. It was REMOVED -- cluster validation showed it
# could not reclaim the unreclaimable guest-RAM footprint (memfd + CoW anon),
# only throttled CH (70k+ breaches, cgroup stalls) and still OOM'd. The real
# fix is `--memory ...,shared=on` (swift-ch-client config.rs), which halves the
# footprint by mapping the guest-RAM memfd MAP_SHARED instead of MAP_PRIVATE.
# Do NOT reintroduce a memory.high self-write here.

network_enabled() {
    [ -f "$INTENT_PATH" ] || return 1
    grep -q '"network"[[:space:]]*:[[:space:]]*true' "$INTENT_PATH" || return 1
    return 0
}

# Determine the primary bridge name.
# Multi-NIC mode: read from nics array. Legacy mode: default br0.
get_primary_bridge() {
    if grep -q '"nics"' "$INTENT_PATH" 2>/dev/null; then
        # Extract bridge name from the primary NIC entry
        python3 -c "
import json
with open('$INTENT_PATH') as f:
    intent = json.load(f)
nics = intent.get('nics', [])
for nic in nics:
    if nic.get('primary', False):
        print(nic['bridge'])
        break
else:
    print('br0')
" 2>/dev/null || echo "br0"
    else
        echo "${BRIDGE_NAME:-br0}"
    fi
}

if network_enabled; then
    BRIDGE=$(get_primary_bridge)

    guest_id=$(grep -o '"guestId"[[:space:]]*:[[:space:]]*"[^"]*"' "$INTENT_PATH" | cut -d'"' -f4)
    # Sanitize guest_id for path (default/rocky -> default-rocky)
    safe_id=$(echo "$guest_id" | tr '/' '-')
    lease_dir="$RUN_DIR/$safe_id"
    mkdir -p "$lease_dir"

    # BEGIN dnsmasq helpers (rust/swiftletd/scripts/test-dnsmasq-check.sh runs them)
    # dnsmasq_start LEASEFILE ARGS...: dnsmasq in the foreground (run it with &),
    # its log on stdout as before, and its first lines also in LEASEFILE.start
    # so dnsmasq_check can report why it stopped.
    dnsmasq_start() {
        _lf="$1"; shift
        dnsmasq "$@" --dhcp-leasefile="$_lf" 2>&1 |
            awk -v f="$_lf.start" 'NR <= 20 { print > f; fflush(f) } { print; fflush() }'
    }
    # dnsmasq_check: run after the existing one-second wait. A dnsmasq that has
    # already exited (an option it refuses, its port in use, the node out of
    # inotify instances) never answers DHCP, so the guest would boot with no
    # address while the launcher looked healthy, until swiftletd's lease poll
    # gave up minutes later. Fail the launcher now instead, with dnsmasq's own
    # error as the termination message, which the controller puts in status.
    dnsmasq_check() {
        dnsmasq_running "$lease_dir/dnsmasq.leases" primary
        if [ -f "$sec_env" ]; then
            dnsmasq_running "$lease_dir/secondary-dnsmasq.leases" secondary
        fi
    }
    dnsmasq_running() {
        pgrep -f -- "dhcp-leasefile=$1" >/dev/null 2>&1 && return 0
        msg="the $2 NIC's dnsmasq exited at start, so the guest would get no address"
        err=$(grep -v -e 'started, version' -e 'compile time options' -e '^[[:space:]]*$' "$1.start" 2>/dev/null | tail -n 2 | tr '\n' ' ')
        [ -n "$err" ] && msg="$msg: $err"
        echo "FATAL: $msg" >&2
        printf '%s\n' "$msg" > /dev/termination-log 2>/dev/null || true
        exit 1
    }
    # END dnsmasq helpers

    # Model A: network-init persisted the
    # OVN-K primary-UDN-assigned IP + the OVN-derived MAC the guest MUST adopt (the LSP
    # port_security pins MAC+IP). Hand exactly that IP to the guest (matched by MAC) via
    # a fixed dnsmasq lease, and export the MAC so swiftletd uses it for the CH
    # --net mac= (the guest cannot use its own 52:54:.. MAC -- OVN would drop it).
    # Secondary-on-NAD: network-init persisted a routable secondary NIC's IP. Hand it
    # to the guest via a SECOND fixed-lease dnsmasq -- no default route (the primary
    # interface owns that) and no DNS (the primary serves it). This runs regardless of
    # the primary path (nat / UDN / NAD), backgrounded, BEFORE the primary path's exec;
    # the reparented dnsmasq survives the exec. A separate leasefile keeps lease.rs's
    # primary-IP discovery (dnsmasq.leases) untouched.
    sec_env="$lease_dir/secondary-nad.env"
    if [ -f "$sec_env" ]; then
        # shellcheck disable=SC1090
        . "$sec_env"   # SEC_IP, SEC_PREFIX, SEC_MAC, SEC_BRIDGE, SEC_MTU
        echo "Secondary-on-NAD dnsmasq: handing $SEC_IP to $SEC_MAC on $SEC_BRIDGE (mtu ${SEC_MTU:-default}, no default route)"
        # --port=0: DHCP only, no DNS. This dnsmasq coexists with the primary NIC's
        # dnsmasq in the same pod; without it both bind 127.0.0.1:53 and the primary
        # one fails ("Address already in use") and exits, so the primary never DHCPs.
        # --dhcp-option=option:router (empty): send NO default gateway. Without this,
        # dnsmasq defaults to advertising its own listening address (the br1 helper IP)
        # as option:router, and the guest installs a default route via the secondary --
        # a dead end on an isolated L2 (e.g. an OVN-K layer2 UDN) with no off-segment
        # egress, which blackholes ALL of the guest's traffic. The guest's PRIMARY NIC
        # owns the default route; the secondary only needs its on-link subnet route
        # (from the /prefix address) for node-to-node reachability.
        dnsmasq_start "$lease_dir/secondary-dnsmasq.leases" \
            --no-daemon --port=0 --bind-interfaces --interface="$SEC_BRIDGE" \
            --dhcp-range="$SEC_IP,$SEC_IP,infinite" \
            --dhcp-option=option:router \
            ${SEC_MAC:+--dhcp-host="$SEC_MAC,$SEC_IP"} \
            ${SEC_MAC:+--dhcp-ignore=tag:!known} \
            ${SEC_MTU:+--dhcp-option=option:mtu,"$SEC_MTU"} \
            --dhcp-authoritative &
    fi

    # Primary on an L2-only NAD: the network or the guest supplies the addresses,
    # so there is no primary dnsmasq. A secondary NAD NIC may still have one.
    if [ -f "$lease_dir/primary-l2-only" ]; then
        if [ -f "$sec_env" ]; then
            sleep 1
            dnsmasq_running "$lease_dir/secondary-dnsmasq.leases" secondary
        fi
        exec /usr/local/bin/swiftletd "$@"
    fi

    udn_env="$lease_dir/primary-udn.env"
    if [ -f "$udn_env" ]; then
        # shellcheck disable=SC1090
        . "$udn_env"   # UDN_IP, UDN_PREFIX, UDN_GW, UDN_MAC, UDN_BRIDGE, UDN_MTU
        dns=$(grep '^nameserver ' /etc/resolv.conf 2>/dev/null | head -1 | awk '{print $2}')
        [ -z "$dns" ] && dns="10.96.0.10"
        # swiftletd reads this for the primary NIC's CH --net mac= so the guest sources
        # frames with OVN's expected MAC (passes port_security).
        export KUBESWIFT_PRIMARY_UDN_MAC="$UDN_MAC"
        echo "Primary UDN dnsmasq: handing $UDN_IP to $UDN_MAC on $UDN_BRIDGE (gw $UDN_GW, mtu ${UDN_MTU:-default})"
        # Same shared-L2 guards as the NAD path (answer only this guest's MAC, infinite
        # lease, carry the overlay MTU) -- a primary UDN is a flat L2 too.
        dnsmasq_start "$lease_dir/dnsmasq.leases" \
            --no-daemon --bind-interfaces --interface="$UDN_BRIDGE" \
            --dhcp-range="$UDN_IP,$UDN_IP,infinite" \
            ${UDN_MAC:+--dhcp-host="$UDN_MAC,$UDN_IP"} \
            ${UDN_MAC:+--dhcp-ignore=tag:!known} \
            ${UDN_GW:+--dhcp-option=option:router,"$UDN_GW"} \
            --dhcp-option=option:dns-server,"$dns" \
            ${UDN_MTU:+--dhcp-option=option:mtu,"$UDN_MTU"} \
            --dhcp-authoritative &
        sleep 1
        dnsmasq_check
        exec /usr/local/bin/swiftletd "$@"
    fi

    # Primary-on-NAD (multi-node L2): network-init persisted the NAD-assigned
    # primary IP. Hand exactly that IP to the guest (matched by MAC) via a fixed
    # dnsmasq lease, so the guest's primary IP is the NAD's portable IP. lease.rs
    # then discovers it from the same lease file (no code change). Datapath is
    # cluster-validated -- see docs/networking/multi-node-l2.md.
    nad_env="$lease_dir/primary-nad.env"
    if [ -f "$nad_env" ]; then
        # shellcheck disable=SC1090
        . "$nad_env"   # NAD_IP, NAD_PREFIX, NAD_GW, NAD_MAC, NAD_BRIDGE, NAD_MTU
        dns=$(grep '^nameserver ' /etc/resolv.conf 2>/dev/null | head -1 | awk '{print $2}')
        [ -z "$dns" ] && dns="10.96.0.10"
        echo "Primary-on-NAD dnsmasq: handing $NAD_IP to $NAD_MAC on $NAD_BRIDGE (gw $NAD_GW, mtu ${NAD_MTU:-default})"
        # Multiple primary-on-NAD pods can share ONE flat multi-node L2, so each
        # pod's in-pod dnsmasq sees the OTHER guests' DHCP broadcasts and every pod
        # binds a helper IP on the same subnet. Two guards make that safe (the
        # multi-node-L2 validation spike, finding F-S2.3):
        #   --dhcp-ignore=tag:!known -> answer ONLY this guest's MAC, so a sibling
        #     pod's dnsmasq never NAKs/answers another guest's DISCOVER on the L2.
        #   infinite lease -> the guest never renews, so the helper-IP server-id
        #     (ambiguous when >1 pod holds it on the shared L2) is never contacted.
        # Reachability is unaffected -- the guest talks via its NAD IP + gateway,
        # never the helper. option:mtu carries the overlay MTU so encapsulation
        # overhead does not silently drop the guest's full-size frames.
        dnsmasq_start "$lease_dir/dnsmasq.leases" \
            --no-daemon --bind-interfaces --interface="$NAD_BRIDGE" \
            --dhcp-range="$NAD_IP,$NAD_IP,infinite" \
            ${NAD_MAC:+--dhcp-host="$NAD_MAC,$NAD_IP"} \
            ${NAD_MAC:+--dhcp-ignore=tag:!known} \
            ${NAD_GW:+--dhcp-option=option:router,"$NAD_GW"} \
            --dhcp-option=option:dns-server,"$dns" \
            ${NAD_MTU:+--dhcp-option=option:mtu,"$NAD_MTU"} \
            --dhcp-authoritative &
        sleep 1
        dnsmasq_check
        exec /usr/local/bin/swiftletd "$@"
    fi

    # Derive subnet from bridge (e.g. 10.244.125.1/24 -> 10.244.125.0/24)
    br_addr=$(ip -4 addr show "$BRIDGE" 2>/dev/null | grep 'inet ' | awk '{print $2}' | head -1)
    [ -z "$br_addr" ] && { echo "No IP on $BRIDGE"; exit 1; }
    base=$(echo "$br_addr" | cut -d'/' -f1 | sed 's/\.[0-9]*$/.0/')
    gateway=$(echo "$base" | sed 's/\.0$/.1/')
    range_start=$(echo "$base" | sed 's/\.0$/.10/')
    range_end=$(echo "$base" | sed 's/\.0$/.20/')
    range="$range_start,$range_end"

    # Service exposure: network-init pinned the primary VM IP and installed the
    # in-pod DNAT against it. Narrow the DHCP range to that single address so the
    # VM deterministically gets the DNAT target IP (no silent failure).
    if [ -f "$lease_dir/expose.env" ]; then
        # shellcheck disable=SC1090
        . "$lease_dir/expose.env"   # EXPOSE_VM_IP
        [ -n "$EXPOSE_VM_IP" ] && range="$EXPOSE_VM_IP,$EXPOSE_VM_IP"
    fi

    # DNS: use cluster DNS from resolv.conf, fallback to 10.96.0.10
    dns=$(grep '^nameserver ' /etc/resolv.conf 2>/dev/null | head -1 | awk '{print $2}')
    [ -z "$dns" ] && dns="10.96.0.10"

    # Egress observability (service exposure §4): probe whether the pod netns can
    # reach the cluster DNS ClusterIP (TCP 53; CoreDNS serves it). swiftletd
    # reports the result as kubeswift.io/egress-cluster-reachable, which the
    # controller maps to status.network.egress + the EgressReady condition.
    # On kube-proxy clusters this reflects the VM's egress (same host kube-proxy
    # path); on eBPF kube-proxy-free clusters the VM's FORWARDED traffic can
    # bypass the eth0 ClusterIP hook (the Track-2b roadmap item), so treat this
    # as the pod-netns signal there.
    if timeout 3 bash -c "echo > /dev/tcp/$dns/53" 2>/dev/null; then
        echo "EGRESS_CLUSTER_REACHABLE=true" > "$lease_dir/egress.env"
    else
        echo "EGRESS_CLUSTER_REACHABLE=false" > "$lease_dir/egress.env"
    fi

    # Short cluster-name resolution: hand the guest the pod's DNS search list
    # (e.g. <ns>.svc.cluster.local svc.cluster.local cluster.local) via the
    # DHCP domain-search option, so the guest resolves bare service names.
    search=$(grep '^search ' /etc/resolv.conf 2>/dev/null | head -1 | cut -d' ' -f2- | tr ' ' ',')

    # MTU: the guest reaches the outside world by MASQUERADE through the pod's
    # egress interface. On an overlay CNI (OVN-K Geneve, Calico VXLAN, ...) that
    # interface's MTU is < 1500. If the guest keeps the default 1500 it silently
    # blackholes every packet larger than the path MTU -- no ICMP frag-needed is
    # delivered back into the guest, so PMTU discovery cannot recover and TLS
    # handshakes / package downloads hang. Hand the guest the pod egress MTU so
    # its NIC matches the path. On a 1500-MTU (non-overlay) cluster this is a
    # no-op. The UDN / NAD paths above already carry their overlay MTU; only this
    # plain-nat path lacked it.
    egress_if=$(ip -4 route show default 2>/dev/null | awk '{print $5; exit}')
    egress_mtu=$(cat "/sys/class/net/$egress_if/mtu" 2>/dev/null)

    # --no-ping: dnsmasq otherwise pings an address before offering it and
    # waits up to 3 s for a reply, so the guest kernel's first DISCOVER went
    # unanswered and every boot spent ~3.4 s in DHCP (#780). The bridge is
    # this pod's own: no other host can hold an address on it.
    # --dhcp-ignore-clid: key the lease on the guest's MAC, not its DHCP client
    # identifier. The MAC holds for the life of the VM, the client identifier
    # does not: systemd-networkd derives it from the interface (IAID), so a
    # guest that comes back from an in-guest reboot with another IAID asked for
    # a new lease and got a new address, while status kept the old one (#922).
    # Mode proxied: the guest resolves through this dnsmasq (the bridge
    # address), which forwards only allowed names to the cluster resolver:
    # each host rule (a "*." rule as its domain) and the cluster name of each
    # allowed Service. Every other name is answered NXDOMAIN (--address=/#/;
    # a more specific --server wins), so a guest cannot tunnel through DNS.
    # NXDOMAIN, not REFUSED: a resolver walking its search list (musl stops at
    # the first REFUSED) must move on to the next candidate and reach the
    # allowed absolute name. Queries are logged to the launcher's log. The
    # values come from the controller, validated to [a-z0-9.*,-].
    guest_dns="$dns"
    dns_args=""
    if [ "${KUBESWIFT_SANDBOX_EGRESS:-}" = "proxied" ] && [ -n "${KUBESWIFT_EGRESS_PROXY_DNS_PORT:-}" ]; then
        # The egress proxy answers DNS itself: forward every query to it.
        guest_dns="$gateway"
        dns_args="--no-resolv --log-queries --server=127.0.0.1#${KUBESWIFT_EGRESS_PROXY_DNS_PORT}"
        echo "Proxied DNS: guest resolver $gateway, every query to the egress proxy on port $KUBESWIFT_EGRESS_PROXY_DNS_PORT"
    elif [ "${KUBESWIFT_SANDBOX_EGRESS:-}" = "proxied" ]; then
        guest_dns="$gateway"
        dns_args="--no-resolv --log-queries --address=/#/"
        for h in ${KUBESWIFT_SANDBOX_EGRESS_HOSTS:-}; do
            name="${h%,*}"; name="${name#\*.}"
            dns_args="$dns_args --server=/$name/$dns"
        done
        cluster_domain=""
        for d in $(grep '^search ' /etc/resolv.conf 2>/dev/null | head -1 | cut -d' ' -f2-); do
            case "$d" in svc.*) cluster_domain="${d#svc.}"; break ;; esac
        done
        for svc in ${KUBESWIFT_SANDBOX_EGRESS_SERVICES:-}; do
            [ -n "$cluster_domain" ] && dns_args="$dns_args --server=/$svc.svc.$cluster_domain/$dns"
        done
        echo "Proxied DNS: guest resolver $gateway, $(echo "$dns_args" | grep -o -- '--server=' | wc -l) allowed name(s) via $dns"
    fi
    start_dnsmasq() {
        # shellcheck disable=SC2086 # dns_args is a list of validated words
        dnsmasq_start "$lease_dir/dnsmasq.leases" \
            --no-daemon --bind-interfaces --interface="$BRIDGE" --no-ping \
            --dhcp-ignore-clid \
            --dhcp-range="$range" \
            --dhcp-option=option:router,"$gateway" \
            --dhcp-option=option:dns-server,"$guest_dns" \
            $dns_args \
            ${egress_mtu:+--dhcp-option=option:mtu,"$egress_mtu"} \
            ${search:+--dhcp-option=option:domain-search,"$search"} \
            --dhcp-authoritative
    }
    if [ "${KUBESWIFT_SANDBOX_EGRESS:-}" = "proxied" ] && [ -n "${KUBESWIFT_EGRESS_AUDIT_DIR:-}" ]; then
        # The guest's DNS queries also go to the egress audit (audit.rs);
        # every line still reaches this log.
        start_dnsmasq 2>&1 | /usr/local/bin/swiftletd egress-audit-dns &
    else
        start_dnsmasq &
    fi
    sleep 1
    dnsmasq_check
fi

exec /usr/local/bin/swiftletd "$@"
