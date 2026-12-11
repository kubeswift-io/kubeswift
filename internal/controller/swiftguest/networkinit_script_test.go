package swiftguest

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kubeswift-io/kubeswift/internal/runtimeintent"
)

const (
	networkInitScript   = "../../../rust/swiftletd/scripts/network-init.sh"
	netInitGuestID      = "default/secondary-nad"
	netInitMultusIface  = "net1"
	netInitBridge       = "br1"
	netInitTap          = "tap1"
	netInitGuestMAC     = "52:54:00:12:34:56"
	netInitNICMAC       = "0a:58:0a:14:00:05"
	netInitNADCIDR      = "10.20.0.5/24"
	netInitSecondaryEnv = "secondary-nad.env"
	netInitPrimaryEnv   = "primary-nad.env"
	netInitIPAMGateway  = "10.20.0.1"
	netInitRouteGateway = "10.20.0.254"
)

// fakeIP stands in for iproute2: it logs every call, reports FAKE_NAD_CIDR as the
// Multus interface's IPv4 address and FAKE_DEFAULT_ROUTE as its default route
// (none when empty).
const fakeIP = `#!/bin/sh
echo "$*" >> "$IP_LOG"
case "$*" in
    "-4 addr show "*) [ -n "$FAKE_NAD_CIDR" ] && echo "    inet $FAKE_NAD_CIDR scope global $3" ;;
    "route show default") [ -n "$FAKE_DEFAULT_ROUTE" ] && echo "default via $FAKE_DEFAULT_ROUTE dev $FAKE_MULTUS_IFACE" ;;
    "-o link show "*) echo "3: $4: <BROADCAST,MULTICAST,UP> mtu 1400 qdisc noqueue" ;;
esac
exit 0
`

// fakeCat answers the sysfs MAC read (absent on the test host) and defers everything else to the real cat.
const fakeCat = `#!/bin/sh
case "$1" in
    /sys/class/net/*/address) echo "$FAKE_NIC_MAC"; exit 0 ;;
esac
PATH="$REAL_PATH" exec cat "$@"
`

type netInitResult struct {
	out    string
	ipLog  string
	runDir string
}

// netInitParams describes the single NAD-backed NIC network-init.sh configures.
type netInitParams struct {
	// NADCIDR is the Multus interface's IPv4 address (none when empty).
	NADCIDR string
	// Primary puts the NIC on the primary-on-NAD path instead of the secondary one.
	Primary bool
	// Gateway is the NIC's IPAM gateway from the intent.
	Gateway string
	// DefaultRoute is the gateway of the Multus interface's default route (none when empty).
	DefaultRoute string
}

// runNetworkInit runs network-init.sh for a guest with one NIC on a NAD.
func runNetworkInit(t *testing.T, params netInitParams) (netInitResult, error) {
	t.Helper()
	for _, bin := range []string{"sh", "python3"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not available", bin)
		}
	}
	root := t.TempDir()
	binDir := filepath.Join(root, "bin")
	runDir := filepath.Join(root, "run")
	intentPath := filepath.Join(root, "runtime-intent.json")
	ipLog := filepath.Join(root, "ip.log")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"ip": fakeIP, "cat": fakeCat} {
		if err := os.WriteFile(filepath.Join(binDir, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	intent := runtimeintent.RuntimeIntent{
		GuestID: netInitGuestID,
		Network: true,
		NICs: []runtimeintent.NICIntent{{
			Name:            "data",
			Type:            "bridge",
			TapDevice:       netInitTap,
			MAC:             netInitGuestMAC,
			MultusInterface: netInitMultusIface,
			Bridge:          netInitBridge,
			Primary:         params.Primary,
			Gateway:         params.Gateway,
		}},
	}
	raw, err := json.Marshal(intent)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(intentPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("sh", networkInitScript)
	cmd.Env = append(os.Environ(),
		"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"KUBESWIFT_INTENT_PATH="+intentPath,
		"KUBESWIFT_RUN_DIR="+runDir,
		"IP_LOG="+ipLog,
		"REAL_PATH="+os.Getenv("PATH"),
		"FAKE_NAD_CIDR="+params.NADCIDR,
		"FAKE_DEFAULT_ROUTE="+params.DefaultRoute,
		"FAKE_MULTUS_IFACE="+netInitMultusIface,
		"FAKE_NIC_MAC="+netInitNICMAC,
	)
	out, runErr := cmd.CombinedOutput()
	logBytes, _ := os.ReadFile(ipLog)
	return netInitResult{
		out:    string(out),
		ipLog:  string(logBytes),
		runDir: filepath.Join(runDir, strings.ReplaceAll(netInitGuestID, "/", "-")),
	}, runErr
}

// A bridge-only NAD (no IPAM) leaves the interface without an IP; the guest
// configures itself, so network-init must bridge it instead of failing.
func TestNetworkInit_SecondaryNADWithoutIPFallsBackToBridge(t *testing.T) {
	res, err := runNetworkInit(t, netInitParams{})
	if err != nil {
		t.Fatalf("network-init failed on a secondary NAD without IPAM: %v\n%s", err, res.out)
	}
	if !strings.Contains(res.out, "falling back to a plain bridge") {
		t.Errorf("fallback was not logged:\n%s", res.out)
	}
	if !strings.Contains(res.ipLog, "link set "+netInitMultusIface+" master "+netInitBridge) {
		t.Errorf("%s was not enslaved to %s:\n%s", netInitMultusIface, netInitBridge, res.ipLog)
	}
	if strings.Contains(res.ipLog, "addr flush") {
		t.Errorf("the bridge fallback must not flush addresses:\n%s", res.ipLog)
	}
	if _, err := os.Stat(filepath.Join(res.runDir, netInitSecondaryEnv)); !os.IsNotExist(err) {
		t.Errorf("%s written for a NAD without an IP (err=%v); the launcher would start a dnsmasq with no lease", netInitSecondaryEnv, err)
	}
}

// A NAD with IPAM keeps the IP hand-off into the guest.
func TestNetworkInit_SecondaryNADWithIPHandsItOff(t *testing.T) {
	res, err := runNetworkInit(t, netInitParams{NADCIDR: netInitNADCIDR})
	if err != nil {
		t.Fatalf("network-init failed: %v\n%s", err, res.out)
	}
	if strings.Contains(res.out, "falling back to a plain bridge") {
		t.Errorf("a NAD with an IP took the bridge fallback:\n%s", res.out)
	}
	env, err := os.ReadFile(filepath.Join(res.runDir, netInitSecondaryEnv))
	if err != nil {
		t.Fatalf("%s not written: %v\n%s", netInitSecondaryEnv, err, res.out)
	}
	for _, want := range []string{"SEC_IP=10.20.0.5", "SEC_PREFIX=24", "SEC_MAC=" + netInitGuestMAC, "SEC_BRIDGE=" + netInitBridge} {
		if !strings.Contains(string(env), want) {
			t.Errorf("%s missing %q:\n%s", netInitSecondaryEnv, want, env)
		}
	}
	if !strings.Contains(res.ipLog, "addr flush dev "+netInitMultusIface) {
		t.Errorf("the NAD IP was not flushed off %s:\n%s", netInitMultusIface, res.ipLog)
	}
}

// primaryNADEnvKeys are the only keys network-init.sh writes to primary-nad.env.
var primaryNADEnvKeys = []string{"NAD_IP", "NAD_PREFIX", "NAD_GW", "NAD_MAC", "NAD_BRIDGE", "NAD_MTU"}

// readPrimaryNADEnv runs network-init.sh for a primary-on-NAD guest and returns
// primary-nad.env, failing on any line outside primaryNADEnvKeys.
func readPrimaryNADEnv(t *testing.T, params netInitParams) map[string]string {
	t.Helper()
	params.Primary = true
	params.NADCIDR = netInitNADCIDR
	res, err := runNetworkInit(t, params)
	if err != nil {
		t.Fatalf("network-init failed: %v\n%s", err, res.out)
	}
	raw, err := os.ReadFile(filepath.Join(res.runDir, netInitPrimaryEnv))
	if err != nil {
		t.Fatalf("%s not written: %v\n%s", netInitPrimaryEnv, err, res.out)
	}
	env := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		key, value, _ := strings.Cut(line, "=")
		if !slices.Contains(primaryNADEnvKeys, key) {
			t.Fatalf("%s has an unexpected line %q:\n%s", netInitPrimaryEnv, line, raw)
		}
		env[key] = value
	}
	return env
}

// whereabouts without routes installs no default route; the IPAM gateway stands in.
func TestNetworkInit_PrimaryNADUsesIPAMGatewayWithoutRoute(t *testing.T) {
	env := readPrimaryNADEnv(t, netInitParams{Gateway: netInitIPAMGateway})
	if got := env["NAD_GW"]; got != netInitIPAMGateway {
		t.Errorf("NAD_GW = %q, want the IPAM gateway %s", got, netInitIPAMGateway)
	}
}

func TestNetworkInit_PrimaryNADRouteWinsOverIPAMGateway(t *testing.T) {
	env := readPrimaryNADEnv(t, netInitParams{Gateway: netInitIPAMGateway, DefaultRoute: netInitRouteGateway})
	if got := env["NAD_GW"]; got != netInitRouteGateway {
		t.Errorf("NAD_GW = %q, want the default route's %s", got, netInitRouteGateway)
	}
}

// The launcher sources primary-nad.env, so only a plain IPv4 gateway may reach it.
func TestNetworkInit_PrimaryNADIgnoresInvalidIPAMGateway(t *testing.T) {
	for _, gw := range []string{"1.1.1.1;id", "$(id)", "`id`", "fd00::1", "1.2.3", "1.2.3.4.5", "gateway"} {
		t.Run(gw, func(t *testing.T) {
			env := readPrimaryNADEnv(t, netInitParams{Gateway: gw})
			if got := env["NAD_GW"]; got != "" {
				t.Errorf("NAD_GW = %q, want empty for IPAM gateway %q", got, gw)
			}
		})
	}
}

func TestNetworkInit_PrimaryNADIgnoresIPAMGatewayOutsideSubnet(t *testing.T) {
	env := readPrimaryNADEnv(t, netInitParams{Gateway: "192.168.9.1"})
	if got := env["NAD_GW"]; got != "" {
		t.Errorf("NAD_GW = %q, want empty for a gateway outside %s", got, netInitNADCIDR)
	}
}

// fakeIPTables logs every iptables call.
const fakeIPTables = `#!/bin/sh
echo "$*" >> "$IPTABLES_LOG"
exit 0
`

// shellFunc returns the definition of the top-level function name in script.
func shellFunc(t *testing.T, script, name string) string {
	t.Helper()
	start := strings.Index(script, "\n"+name+"() {\n")
	if start < 0 {
		t.Fatalf("function %s not found in %s", name, networkInitScript)
	}
	body := script[start+1:]
	end := strings.Index(body, "\n}\n")
	if end < 0 {
		t.Fatalf("end of function %s not found in %s", name, networkInitScript)
	}
	return body[:end+3]
}

// The service-exposure DNAT matches only traffic arriving on the pod IP (eth0).
// Without -i, the guest's own outbound traffic to any host on an exposed port
// entered PREROUTING from the guest bridge and was DNAT'd back to the guest: a
// control-plane guest exposing 6443 could not reach its own endpoint Service
// (#1051). setup_exposed_ports runs on its own here: the rest of the primary-NIC
// path needs root.
func TestNetworkInit_ExposedPortDNATMatchesOnlyThePodInterface(t *testing.T) {
	for _, bin := range []string{"sh", "python3"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not available", bin)
		}
	}
	raw, err := os.ReadFile(networkInitScript)
	if err != nil {
		t.Fatal(err)
	}
	script := string(raw)

	root := t.TempDir()
	binDir := filepath.Join(root, "bin")
	intentPath := filepath.Join(root, "runtime-intent.json")
	iptablesLog := filepath.Join(root, "iptables.log")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"ip": fakeIP, "iptables": fakeIPTables} {
		if err := os.WriteFile(filepath.Join(binDir, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	intent, err := json.Marshal(runtimeintent.RuntimeIntent{
		GuestID: netInitGuestID,
		Network: true,
		Ports: []runtimeintent.PortIntent{
			{Name: "apiserver", Port: 6443, TargetPort: 6443},
			{Name: "dns", Port: 53, TargetPort: 5353, Protocol: "udp"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(intentPath, intent, 0o644); err != nil {
		t.Fatal(err)
	}

	driver := "set -e\n" +
		"INTENT_PATH=\"$KUBESWIFT_INTENT_PATH\"\n" +
		"RUN_DIR=\"$KUBESWIFT_RUN_DIR\"\n" +
		shellFunc(t, script, "guest_run_dir") +
		shellFunc(t, script, "setup_exposed_ports") +
		"setup_exposed_ports br0\n"
	cmd := exec.Command("sh", "-c", driver)
	cmd.Env = append(os.Environ(),
		"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"KUBESWIFT_INTENT_PATH="+intentPath,
		"KUBESWIFT_RUN_DIR="+filepath.Join(root, "run"),
		"IP_LOG="+filepath.Join(root, "ip.log"),
		"IPTABLES_LOG="+iptablesLog,
		"FAKE_NAD_CIDR=192.168.99.1/24",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("setup_exposed_ports failed: %v\n%s", err, out)
	}
	logBytes, err := os.ReadFile(iptablesLog)
	if err != nil {
		t.Fatalf("iptables was never called: %v", err)
	}
	got := strings.Split(strings.TrimSpace(string(logBytes)), "\n")
	want := []string{
		"-t nat -A PREROUTING -i eth0 -p tcp --dport 6443 -j DNAT --to-destination 192.168.99.10:6443",
		"-t nat -A PREROUTING -i eth0 -p udp --dport 53 -j DNAT --to-destination 192.168.99.10:5353",
	}
	if !slices.Equal(got, want) {
		t.Errorf("iptables calls:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
