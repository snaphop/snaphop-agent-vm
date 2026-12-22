package domain

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/snaphop/snaphop-agent-vm/internal/hostexec"
)

const uri = "qemu:///system"

// toolout reads a fixture captured from the real tool. Parsers are tested
// against these rather than against invented output (AGENTS.md §7).
func toolout(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join("..", "..", "test", "toolout", name)
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading the captured tool output %s: %v", name, err)
	}
	return string(contents)
}

func manager(fake *hostexec.Fake) *Manager { return New(fake, uri) }

func TestParseDomifaddr_ReadsARealVirshTable(t *testing.T) {
	t.Parallel()
	got, err := parseDomifaddr([]byte(toolout(t, "virsh-domifaddr.txt")))
	if err != nil {
		t.Fatalf("parseDomifaddr: %v", err)
	}
	want := []Interface{{
		Name: "testnet0", MAC: "aa:bb:cc:dd:ee:ff",
		Protocol: "ipv4", Address: "192.168.122.3", Prefix: 24,
	}}
	if len(got) != len(want) || got[0] != want[0] {
		t.Errorf("parseDomifaddr = %+v, want %+v", got, want)
	}
}

func TestParseDomifaddr_AGuestWithNoAddressYetIsNotAnError(t *testing.T) {
	t.Parallel()
	// virsh prints the header and nothing under it until the guest has an
	// address, which is the normal state for the first seconds of a boot.
	header := " Name       MAC address         Protocol   Address\n" +
		"-------------------------------------------------------------\n\n"

	got, err := parseDomifaddr([]byte(header))
	if err != nil {
		t.Fatalf("parseDomifaddr: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("parseDomifaddr = %+v, want no interfaces", got)
	}
}

func TestParseDomifaddr_UnreadableOutputIsAnErrorNotAnEmptyResult(t *testing.T) {
	t.Parallel()
	if _, err := parseDomifaddr([]byte("error: failed to get domain 'agent-01'\n")); err == nil {
		t.Fatal("want an error: reporting 'no addresses' here would look like a booting guest")
	}
}

func TestIPv4Address_SkipsTheGuestsLoopbackInterface(t *testing.T) {
	t.Parallel()
	// The guest agent reports every interface, and lists lo with 127.0.0.1
	// first. Returning it sends ssh to the host's own sshd, where it either
	// hangs on an unrelated host or is reset — a failure that looks like the
	// guest refusing logins rather than like the wrong address.
	fake := hostexec.NewFake()
	fake.Respond("virsh --connect "+uri+" domifaddr agent-01 --source agent", hostexec.FakeResponse{
		Stdout: toolout(t, "virsh-domifaddr-source-agent.txt"),
	})

	address, err := manager(fake).IPv4Address(context.Background(), "agent-01", NIC{Bridged: true})
	if err != nil {
		t.Fatalf("IPv4Address: %v", err)
	}
	if address != "192.168.171.178" {
		t.Errorf("address = %q, want the guest's own address 192.168.171.178", address)
	}
}

func TestIPv4Address_TakesABridgedGuestsAddressOnlyFromItsRecordedInterface(t *testing.T) {
	t.Parallel()
	fake := hostexec.NewFake()
	fake.Respond("virsh --connect "+uri+" domifaddr agent-01 --source agent", hostexec.FakeResponse{
		Stdout: toolout(t, "virsh-domifaddr-source-agent.txt"),
	})

	address, err := manager(fake).IPv4Address(context.Background(), "agent-01",
		NIC{Bridged: true, MAC: "52:54:00:3D:0C:CF"})
	if err != nil {
		t.Fatalf("IPv4Address: %v", err)
	}
	if address != "192.168.171.178" {
		t.Errorf("address = %q, want the address on the recorded interface", address)
	}

	// An interface the host never defined — docker0, or one a hostile guest
	// agent invents — is not where the guest is.
	address, err = manager(fake).IPv4Address(context.Background(), "agent-01",
		NIC{Bridged: true, MAC: "52:54:00:aa:bb:cc"})
	if err != nil {
		t.Fatalf("IPv4Address: %v", err)
	}
	if address != "" {
		t.Errorf("address = %q, want none: no reported interface is the recorded one", address)
	}
}

func TestIPv4Address_ANATGuestsAddressComesFromLibvirtsLeaseNotItsAgent(t *testing.T) {
	t.Parallel()
	fake := hostexec.NewFake()
	// The guest agent runs as root inside the untrusted guest, so it could
	// report any address at all; on NAT, libvirt's own DHCP server knows.
	fake.Respond("virsh --connect "+uri+" domifaddr agent-01 --source agent", hostexec.FakeResponse{
		Stdout: toolout(t, "virsh-domifaddr-source-agent.txt"),
	})
	fake.Respond("virsh --connect "+uri+" domifaddr agent-01 --source lease", hostexec.FakeResponse{
		Stdout: toolout(t, "virsh-domifaddr.txt"),
	})

	address, err := manager(fake).IPv4Address(context.Background(), "agent-01", NIC{MAC: "aa:bb:cc:dd:ee:ff"})
	if err != nil {
		t.Fatalf("IPv4Address: %v", err)
	}
	if address != "192.168.122.3" {
		t.Errorf("address = %q, want the leased address", address)
	}
	if fake.Ran("virsh --connect " + uri + " domifaddr agent-01 --source agent") {
		t.Error("a NAT guest's address must not be taken from its guest agent")
	}
}

func TestIPv4Address_OneNATLeaseDoesNotConsultTheLeaseTable(t *testing.T) {
	t.Parallel()
	fake := hostexec.NewFake()
	fake.Respond("virsh --connect "+uri+" domifaddr agent-01 --source lease", hostexec.FakeResponse{
		Stdout: toolout(t, "virsh-domifaddr.txt"),
	})

	address, err := manager(fake).IPv4Address(context.Background(), "agent-01", NIC{
		MAC: "aa:bb:cc:dd:ee:ff", Network: "agent-vm-nat",
	})
	if err != nil {
		t.Fatalf("IPv4Address: %v", err)
	}
	if address != "192.168.122.3" {
		t.Errorf("address = %q, want the single leased address", address)
	}
	if fake.Ran("virsh --connect " + uri + " net-dhcp-leases agent-vm-nat") {
		t.Error("one lease needs no expiry to choose it")
	}
}

func TestParseDHCPLeases_ReadsARealLeaseTable(t *testing.T) {
	t.Parallel()
	leases, err := parseDHCPLeases([]byte(toolout(t, "virsh-net-dhcp-leases.txt")))
	if err != nil {
		t.Fatalf("parseDHCPLeases: %v", err)
	}
	if got := latestLeaseAddress(leases, "02:44:3d:00:cf:97"); got != "192.168.171.140" {
		t.Errorf("latest for the guest = %q, want 192.168.171.140, the lease with the latest expiry", got)
	}
	if got := latestLeaseAddress(leases, "d6:0f:a5:e0:91:26"); got != "192.168.171.215" {
		t.Errorf("latest for the other guest = %q, want 192.168.171.215", got)
	}
	if got := latestLeaseAddress(leases, "00:11:22:33:44:55"); got != "" {
		t.Errorf("latest for an unknown MAC = %q, want none", got)
	}
}

func TestIPv4Address_SeveralNATLeasesUseTheLatestExpiry(t *testing.T) {
	t.Parallel()
	// The capture lists three leases for one MAC. domifaddr prints the stale
	// ones first. The guest is using the lease that expires last.
	fake := hostexec.NewFake()
	fake.Respond("virsh --connect "+uri+" domifaddr snaphop-runner-1 --source agent", hostexec.FakeResponse{
		Stdout: toolout(t, "virsh-domifaddr-source-agent.txt"),
	})
	fake.Respond("virsh --connect "+uri+" domifaddr snaphop-runner-1 --source lease", hostexec.FakeResponse{
		Stdout: toolout(t, "virsh-domifaddr-source-lease.txt"),
	})
	fake.Respond("virsh --connect "+uri+" net-dhcp-leases agent-vm-nat", hostexec.FakeResponse{
		Stdout: toolout(t, "virsh-net-dhcp-leases.txt"),
	})

	address, err := manager(fake).IPv4Address(context.Background(), "snaphop-runner-1", NIC{
		MAC: "02:44:3d:00:cf:97", Network: "agent-vm-nat",
	})
	if err != nil {
		t.Fatalf("IPv4Address: %v", err)
	}
	if address != "192.168.171.140" {
		t.Errorf("address = %q, want 192.168.171.140, the lease the guest last accepted", address)
	}
	if fake.Ran("virsh --connect " + uri + " domifaddr snaphop-runner-1 --source agent") {
		t.Error("a NAT guest's address must not be taken from its guest agent")
	}
}

func TestIPv4Address_AFailedLeaseTableIsNotAStaleAddress(t *testing.T) {
	t.Parallel()
	fake := hostexec.NewFake()
	fake.Respond("virsh --connect "+uri+" domifaddr snaphop-runner-1 --source lease", hostexec.FakeResponse{
		Stdout: toolout(t, "virsh-domifaddr-source-lease.txt"),
	})
	fake.Respond("virsh --connect "+uri+" net-dhcp-leases agent-vm-nat", hostexec.FakeResponse{
		ExitCode: 1,
		Stderr:   "error: failed to get network 'agent-vm-nat'",
	})

	address, err := manager(fake).IPv4Address(context.Background(), "snaphop-runner-1", NIC{
		MAC: "02:44:3d:00:cf:97", Network: "agent-vm-nat",
	})
	if err == nil {
		t.Fatal("want an error when the lease table cannot be read")
	}
	if address != "" {
		t.Errorf("address = %q, want none: the first domifaddr row is a stale lease", address)
	}
}

func TestAddresses_ReportsFailureWhenTheSourceFails(t *testing.T) {
	t.Parallel()
	fake := hostexec.NewFake()
	fake.Default = hostexec.FakeResponse{ExitCode: 1, Stderr: "error: failed to get domain 'agent-01'"}

	if _, err := manager(fake).Addresses(context.Background(), "agent-01", NIC{}); err == nil {
		t.Fatal("want an error when the address source failed")
	}
}

func TestAddresses_AGuestThatSimplyHasNoAddressIsNotAFailure(t *testing.T) {
	t.Parallel()
	fake := hostexec.NewFake()
	fake.Default = hostexec.FakeResponse{
		Stdout: " Name       MAC address         Protocol   Address\n" +
			"-------------------------------------------------------------\n\n",
	}

	address, err := manager(fake).IPv4Address(context.Background(), "agent-01", NIC{})
	if err != nil {
		t.Fatalf("IPv4Address: %v", err)
	}
	if address != "" {
		t.Errorf("address = %q, want none yet", address)
	}
}

func TestMAC_ReadsTheFirstInterfaceFromARealDomiflistTable(t *testing.T) {
	t.Parallel()
	fake := hostexec.NewFake()
	fake.Respond("virsh --connect "+uri+" domiflist agent-01", hostexec.FakeResponse{
		Stdout: toolout(t, "virsh-domiflist.txt"),
	})

	mac, err := manager(fake).MAC(context.Background(), "agent-01")
	if err != nil {
		t.Fatalf("MAC: %v", err)
	}
	if mac != "aa:bb:cc:dd:ee:ff" {
		t.Errorf("MAC = %q, want the interface's MAC address", mac)
	}
}

func TestMAC_RefusesADomainWithNoInterface(t *testing.T) {
	t.Parallel()
	fake := hostexec.NewFake()
	fake.Respond("virsh --connect "+uri+" domiflist agent-01", hostexec.FakeResponse{
		Stdout: " Interface   Type      Source    Model   MAC\n------------------------------------------------------------\n",
	})

	if _, err := manager(fake).MAC(context.Background(), "agent-01"); err == nil {
		t.Fatal("MAC accepted a domain with no interface")
	}
}

func TestMAC_RefusesAValueThatIsNotAMAC(t *testing.T) {
	t.Parallel()
	fake := hostexec.NewFake()
	fake.Respond("virsh --connect "+uri+" domiflist agent-01", hostexec.FakeResponse{
		Stdout: " Interface   Type      Source    Model   MAC\n------------------------------------------------------------\n vnet0       network   default   virtio  not-a-mac\n",
	})

	if _, err := manager(fake).MAC(context.Background(), "agent-01"); err == nil {
		t.Fatal("MAC accepted a value that is not a MAC address")
	}
}

// virsh prints a blank line after the last name, which every caller of
// ListNames would otherwise see as a domain named "". The fixture is what the
// real tool emits, so the trailing newline being there is a fact rather than
// something a test author remembered.
func TestListNames_DropsTheBlankLineVirshPrints(t *testing.T) {
	t.Parallel()
	fake := hostexec.NewFake()
	fake.Respond("virsh --connect "+uri+" list --all --name", hostexec.FakeResponse{
		Stdout: toolout(t, "virsh-list-all-name.txt"),
	})

	names, err := manager(fake).ListNames(context.Background())
	if err != nil {
		t.Fatalf("ListNames: %v", err)
	}
	if len(names) != 1 || names[0] != "test" {
		t.Errorf("ListNames = %q, want exactly [test]", names)
	}
}

func TestState_ReadsTheStateOfADefinedDomain(t *testing.T) {
	t.Parallel()
	fake := hostexec.NewFake()
	fake.Respond("virsh --connect "+uri+" list --all --name", hostexec.FakeResponse{Stdout: "agent-01\n\n"})
	fake.Respond("virsh --connect "+uri+" domstate agent-01", hostexec.FakeResponse{
		Stdout: toolout(t, "virsh-domstate.txt"),
	})

	state, err := manager(fake).State(context.Background(), "agent-01")
	if err != nil {
		t.Fatalf("State: %v", err)
	}
	if !state.IsRunning() {
		t.Errorf("state = %q, want running", state)
	}
}

func TestState_ADomainLibvirtNoLongerHasIsMissing(t *testing.T) {
	t.Parallel()
	fake := hostexec.NewFake()
	fake.Respond("virsh --connect "+uri+" list --all --name", hostexec.FakeResponse{Stdout: "other-vm\n"})

	state, err := manager(fake).State(context.Background(), "agent-01")
	if err != nil {
		t.Fatalf("State: %v", err)
	}
	if state != StateMissing {
		t.Errorf("state = %q, want %q", state, StateMissing)
	}
	// A VM that vanished from libvirt is reported, not repaired: nothing here
	// may define or delete anything on the operator's behalf.
	for _, argv := range fake.Argvs() {
		if strings.Contains(argv, "define") || strings.Contains(argv, "undefine") {
			t.Errorf("reading a state must not change it: %v", argv)
		}
	}
}

func TestUndefine_NeverRemovesStorage(t *testing.T) {
	t.Parallel()
	fake := hostexec.NewFake()

	if err := manager(fake).Undefine(context.Background(), "agent-01"); err != nil {
		t.Fatalf("Undefine: %v", err)
	}
	if !fake.Ran("virsh --connect " + uri + " undefine agent-01") {
		t.Errorf("unexpected invocation:\n%s", fake)
	}
	// Deleting files is this tool's job, and only inside its own state
	// directory (SECURITY.md).
	for _, argv := range fake.Argvs() {
		if strings.Contains(argv, "--remove-all-storage") {
			t.Errorf("virsh must never be given --remove-all-storage: %v", argv)
		}
	}
}

func TestShutdown_RequestsAGracefulStopAndNeverForcesOne(t *testing.T) {
	t.Parallel()
	fake := hostexec.NewFake()

	if err := manager(fake).Shutdown(context.Background(), "agent-01"); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if !fake.Ran("virsh --connect " + uri + " shutdown agent-01") {
		t.Errorf("unexpected invocation:\n%s", fake)
	}
	for _, argv := range fake.Argvs() {
		if strings.Contains(argv, " destroy ") {
			t.Errorf("a graceful stop must never escalate on its own: %v", argv)
		}
	}
}

func TestCreate_RunsVirtInstallAndReturnsTheArgvItRan(t *testing.T) {
	t.Parallel()
	fake := hostexec.NewFake()

	argv, err := manager(fake).Create(context.Background(), natOptions())
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if argv[0] != "virt-install" {
		t.Errorf("recorded argv starts with %q, want virt-install", argv[0])
	}
	// The argv is recorded in vm.json, so it has to be the vector that ran.
	if got := strings.Join(fake.Argvs(), "\n"); got != strings.Join(argv, " ") {
		t.Errorf("recorded argv does not match what ran:\n%s\n%s", got, strings.Join(argv, " "))
	}
}

func TestCreate_RejectsBadOptionsBeforeTouchingTheHost(t *testing.T) {
	t.Parallel()
	fake := hostexec.NewFake()
	opts := natOptions()
	opts.Name = "Agent VM"

	if _, err := manager(fake).Create(context.Background(), opts); err == nil {
		t.Fatal("want a refusal for an invalid VM name")
	}
	if len(fake.Calls()) != 0 {
		t.Errorf("nothing may run when the options are invalid:\n%s", fake)
	}
}

func TestWaitForAddress_ReturnsTheAddressAsSoonAsItAppears(t *testing.T) {
	t.Parallel()
	fake := hostexec.NewFake()
	fake.RespondPrefix("virsh --connect "+uri+" domifaddr", hostexec.FakeResponse{
		Stdout: toolout(t, "virsh-domifaddr.txt"),
	})

	address, err := manager(fake).WaitForAddress(context.Background(), "agent-01", NIC{}, time.Second)
	if err != nil {
		t.Fatalf("WaitForAddress: %v", err)
	}
	if address != "192.168.122.3" {
		t.Errorf("address = %q", address)
	}
}

func TestWaitForAddress_TimesOutWithAnActionableError(t *testing.T) {
	t.Parallel()
	fake := hostexec.NewFake()
	fake.RespondPrefix("virsh --connect "+uri+" domifaddr", hostexec.FakeResponse{
		Stdout: " Name       MAC address         Protocol   Address\n" +
			"-------------------------------------------------------------\n\n",
	})

	// A zero timeout still checks once: "wait for nothing" is not "skip".
	_, err := manager(fake).WaitForAddress(context.Background(), "agent-01", NIC{}, 0)
	var timeout *TimeoutError
	if !errors.As(err, &timeout) {
		t.Fatalf("err = %v, want a *TimeoutError", err)
	}
	if !strings.Contains(timeout.Error(), "console log") {
		t.Errorf("a boot timeout should point at the evidence: %v", timeout)
	}
}

func TestWaitForShutdown_ReturnsWhenTheGuestStops(t *testing.T) {
	t.Parallel()
	fake := hostexec.NewFake()
	fake.Respond("virsh --connect "+uri+" list --all --name", hostexec.FakeResponse{Stdout: "agent-01\n"})
	fake.Respond("virsh --connect "+uri+" domstate agent-01", hostexec.FakeResponse{Stdout: "shut off\n"})

	if err := manager(fake).WaitForShutdown(context.Background(), "agent-01", time.Second); err != nil {
		t.Fatalf("WaitForShutdown: %v", err)
	}
}

func TestWaitForShutdown_TimesOutWhenTheGuestIgnoresTheRequest(t *testing.T) {
	t.Parallel()
	fake := hostexec.NewFake()
	fake.Respond("virsh --connect "+uri+" list --all --name", hostexec.FakeResponse{Stdout: "agent-01\n"})
	fake.Respond("virsh --connect "+uri+" domstate agent-01", hostexec.FakeResponse{Stdout: "running\n"})

	err := manager(fake).WaitForShutdown(context.Background(), "agent-01", 0)
	var timeout *TimeoutError
	if !errors.As(err, &timeout) {
		t.Fatalf("err = %v, want a *TimeoutError", err)
	}
	if !strings.Contains(timeout.Error(), "--force") {
		t.Errorf("the error should name the operator's next move: %v", timeout)
	}
}

func TestConsoleCommand_IsTheVirshInvocationToExec(t *testing.T) {
	t.Parallel()
	got := manager(hostexec.NewFake()).ConsoleCommand("agent-01")
	if want := "virsh --connect " + uri + " console agent-01"; got.String() != want {
		t.Errorf("ConsoleCommand = %q, want %q", got.String(), want)
	}
}

func TestHostArch_ReadsTheArchitectureFromRealCapabilities(t *testing.T) {
	t.Parallel()
	fake := hostexec.NewFake()
	fake.Respond("virsh --connect "+uri+" capabilities", hostexec.FakeResponse{
		Stdout: toolout(t, "virsh-capabilities.txt"),
	})

	// The capture comes from libvirt's test driver, which reports a synthetic
	// i686 host; the formatting around it is the real virsh's.
	arch, err := manager(fake).HostArch(context.Background())
	if err != nil {
		t.Fatalf("HostArch: %v", err)
	}
	if arch != "i686" {
		t.Errorf("HostArch = %q, want the arch named under <host><cpu>", arch)
	}
}

func TestHostArch_FailsWhenCapabilitiesNamesNoArchitecture(t *testing.T) {
	t.Parallel()
	fake := hostexec.NewFake()
	fake.Respond("virsh --connect "+uri+" capabilities", hostexec.FakeResponse{
		Stdout: "<capabilities>\n  <host/>\n</capabilities>\n",
	})

	if _, err := manager(fake).HostArch(context.Background()); err == nil {
		t.Fatal("HostArch = nil error, want a failure: the XML names no architecture")
	}
}

func TestDiskPaths_ReadsARealVirshTable(t *testing.T) {
	t.Parallel()
	fake := hostexec.NewFake()
	fake.Respond("virsh --connect "+uri+" domblklist agent-01", hostexec.FakeResponse{
		Stdout: toolout(t, "virsh-domblklist.txt"),
	})

	got, err := manager(fake).DiskPaths(context.Background(), "agent-01")
	if err != nil {
		t.Fatalf("DiskPaths: %v", err)
	}
	if len(got) != 1 || got[0] != "/guest/diskimage1" {
		t.Errorf("DiskPaths = %q, want [/guest/diskimage1]", got)
	}
}

// A state directory may sit under a path with spaces in it. Source is the last
// column, so it is read whole: cut at the first space, the overlay path would
// match nothing destroy recorded and it would refuse the tool's own VM.
func TestDiskPaths_KeepsSpacesInASourcePath(t *testing.T) {
	t.Parallel()
	overlay := "/home/a b/.local/state/agent-vm/vms/agent-01/overlay.qcow2"
	seed := "/home/a b/.local/state/agent-vm/vms/agent-01/seed  image.img"
	table := strings.Replace(toolout(t, "virsh-domblklist.txt"), "/guest/diskimage1", overlay, 1)
	table = strings.TrimRight(table, "\n") + "\n vdb      " + seed + "   \n sda      -\n\n"
	fake := hostexec.NewFake()
	fake.Respond("virsh --connect "+uri+" domblklist agent-01", hostexec.FakeResponse{Stdout: table})

	got, err := manager(fake).DiskPaths(context.Background(), "agent-01")
	if err != nil {
		t.Fatalf("DiskPaths: %v", err)
	}
	if want := []string{overlay, seed}; len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("DiskPaths = %q, want %q", got, want)
	}
}

func TestDiskPaths_RefusesARowWithNoSource(t *testing.T) {
	t.Parallel()
	table := strings.Replace(toolout(t, "virsh-domblklist.txt"), "/guest/diskimage1", "", 1)
	fake := hostexec.NewFake()
	fake.Respond("virsh --connect "+uri+" domblklist agent-01", hostexec.FakeResponse{Stdout: table})

	if _, err := manager(fake).DiskPaths(context.Background(), "agent-01"); err == nil {
		t.Fatal("DiskPaths = nil error, want a failure: a row has no Source column")
	}
}
