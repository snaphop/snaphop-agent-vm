package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/snaphop/snaphop-agent-vm/internal/config"
	"github.com/snaphop/snaphop-agent-vm/internal/hostexec"
	"github.com/snaphop/snaphop-agent-vm/internal/state"
)

const publicKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIJ1TfEt0YKXQ+eZmJHCcTKQ0lMSzQFm/kQGHMvhE7Hqx agent@example\n"

// createHost answers every tool a create runs, with output captured from the
// real tools where a parser reads it.
func createHost(t *testing.T) *hostexec.Fake {
	t.Helper()
	fake := healthyHost()
	fake.RespondPrefix("virsh --connect qemu:///system domifaddr", hostexec.FakeResponse{
		Stdout: readToolout(t, "virsh-domifaddr.txt"),
	})
	fake.RespondPrefix("virsh --connect qemu:///system domiflist", hostexec.FakeResponse{
		Stdout: readToolout(t, "virsh-domiflist.txt"),
	})
	fake.RespondPrefix("virsh --connect qemu:///system dumpxml", hostexec.FakeResponse{
		Stdout: "<domain type='kvm'><name>agent-01</name></domain>\n",
	})
	fake.RespondPrefix("virsh --connect qemu:///system list --all --name", hostexec.FakeResponse{Stdout: "\n"})
	fake.Respond("virsh --connect qemu:///system capabilities", hostexec.FakeResponse{
		Stdout: readToolout(t, "virsh-capabilities.txt"),
	})
	fake.Respond("virsh --connect qemu:///system net-dumpxml agent-vm-nat", hostexec.FakeResponse{
		Stdout: readToolout(t, "virsh-net-dumpxml.xml"),
	})
	return fake
}

func readToolout(t *testing.T, name string) string {
	t.Helper()
	contents, err := os.ReadFile(filepath.Join("..", "..", "test", "toolout", name))
	if err != nil {
		t.Fatalf("reading the captured tool output %s: %v", name, err)
	}
	return string(contents)
}

// createEnv is a state directory with a cached base image and a key file, which
// is the situation `create` is designed for: the image is already there and the
// VM is made from it.
func createEnv(t *testing.T) (stateDir, keyPath string) {
	t.Helper()
	stateDir = t.TempDir()
	cachedImage(t, stateDir)

	keyPath = filepath.Join(t.TempDir(), "id_ed25519.pub")
	if err := os.WriteFile(keyPath, []byte(publicKey), 0o600); err != nil {
		t.Fatalf("writing the key file: %v", err)
	}
	return stateDir, keyPath
}

func createArgs(keyPath string, extra ...string) []string {
	return append([]string{"create", "agent-01", "--ssh-key", keyPath}, extra...)
}

func loadVM(t *testing.T, stateDir, name string) *state.VM {
	t.Helper()
	store, err := state.OpenExisting(stateDir)
	if err != nil {
		t.Fatalf("state.OpenExisting: %v", err)
	}
	vm, err := store.LoadVM(name)
	if err != nil {
		t.Fatalf("LoadVM: %v", err)
	}
	return vm
}

func TestCreate_RunsTheDocumentedPipeline(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)
	fake := createHost(t)

	code, stdout, stderr := cliRun(t, fake, stateDir, createArgs(keyPath)...)
	if code != ExitOK {
		t.Fatalf("exit code = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}

	argvs := strings.Join(fake.Argvs(), "\n")
	for _, want := range []string{
		"virt-make-fs --type=vfat --label=cidata",
		"qemu-img create -f qcow2 -F qcow2 ",
		"virt-install --connect qemu:///system --name agent-01",
		"virsh --connect qemu:///system dumpxml agent-01",
	} {
		if !strings.Contains(argvs, want) {
			t.Errorf("create did not run %q:\n%s", want, argvs)
		}
	}
	if !strings.Contains(stdout, "192.168.122.3") {
		t.Errorf("the address is not reported:\n%s", stdout)
	}
}

func TestCreate_RefusesWhenABootKernelIsUnreadable(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)
	fake := createHost(t)
	fake.Respond("find /boot -maxdepth 1 -name vmlinuz-* -print", hostexec.FakeResponse{
		Stdout: "/boot/vmlinuz-7.0.0-38-generic\n",
	}).Respond("test -r /boot/vmlinuz-7.0.0-38-generic", hostexec.FakeResponse{ExitCode: 1})

	code, _, stderr := cliRun(t, fake, stateDir, createArgs(keyPath)...)
	if code != ExitHostNotReady {
		t.Fatalf("exit code = %d, want %d\n%s", code, ExitHostNotReady, stderr)
	}
	if !strings.Contains(stderr, "chmod 0644") || !strings.Contains(stderr, "/boot/vmlinuz-7.0.0-38-generic") {
		t.Errorf("stderr does not name the kernel and the chmod:\n%s", stderr)
	}
	for _, argv := range fake.Argvs() {
		if strings.HasPrefix(argv, "virt-install ") || strings.HasPrefix(argv, "virt-make-fs ") {
			t.Errorf("create ran %s before the kernel was readable", argv)
		}
	}
	if _, err := os.Stat(filepath.Join(stateDir, "vms", "agent-01")); !os.IsNotExist(err) {
		t.Errorf("create wrote a VM directory: %v", err)
	}
}

func TestCreate_WritesTheVMRecordWithItsProvenance(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)

	code, _, stderr := cliRun(t, createHost(t), stateDir, createArgs(keyPath)...)
	if code != ExitOK {
		t.Fatalf("exit code = %d: %s", code, stderr)
	}

	vm := loadVM(t, stateDir, "agent-01")
	// "What created this VM, from what?" has to be answerable from the state
	// directory alone.
	if vm.BaseImage.SourceDigest == "" {
		t.Error("the base image digest was not recorded")
	}
	if len(vm.CreatedBy.VirtInstallArgv) == 0 {
		t.Error("the virt-install argv was not recorded")
	}
	if vm.CreatedBy.VirtInstallArgv[0] != "virt-install" {
		t.Errorf("recorded argv = %v, want the invocation that ran", vm.CreatedBy.VirtInstallArgv)
	}
	if vm.Network.MAC != "aa:bb:cc:dd:ee:ff" {
		t.Errorf("MAC = %q, want the one libvirt assigned", vm.Network.MAC)
	}
	if vm.Guest.User == "" || len(vm.Guest.SSHKeyPaths) != 1 {
		t.Errorf("guest record = %+v, want the user and the key path", vm.Guest)
	}

	for _, path := range []string{vm.Paths.UserData, vm.Paths.MetaData, vm.Paths.DomainXML} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("%s was not written: %v", path, err)
		}
	}
}

// The seed disk carries every byte of the user-data, including anything the
// operator merged in with --cloud-init, so it must not be left at the mode a
// disk image would normally get. It is created before virt-make-fs fills it in
// so there is never a moment when it exists and is world-readable.
func TestCreate_KeepsTheSeedDiskAsPrivateAsTheUserData(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)

	code, _, stderr := cliRun(t, createHost(t), stateDir, createArgs(keyPath)...)
	if code != ExitOK {
		t.Fatalf("exit code = %d: %s", code, stderr)
	}

	vm := loadVM(t, stateDir, "agent-01")
	for _, path := range []string{vm.Paths.UserData, vm.Paths.MetaData, vm.Paths.SeedImage} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat %s: %v", path, err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("%s is mode %o, want 600", filepath.Base(path), perm)
		}
	}
}

func TestCreate_AuthorizesTheKeyAndNeverWritesPrivateMaterial(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)

	code, _, stderr := cliRun(t, createHost(t), stateDir, createArgs(keyPath)...)
	if code != ExitOK {
		t.Fatalf("exit code = %d: %s", code, stderr)
	}

	vm := loadVM(t, stateDir, "agent-01")
	userData, err := os.ReadFile(vm.Paths.UserData)
	if err != nil {
		t.Fatalf("reading the generated user-data: %v", err)
	}
	if !strings.Contains(string(userData), strings.TrimSpace(publicKey)) {
		t.Errorf("the key was not authorized:\n%s", userData)
	}
	if strings.Contains(string(userData), "PRIVATE KEY") {
		t.Errorf("private key material reached the seed:\n%s", userData)
	}
	// vm.json records where the key came from, never the key itself.
	record, err := os.ReadFile(filepath.Join(vm.Paths.Dir, state.VMRecordFile))
	if err != nil {
		t.Fatalf("reading vm.json: %v", err)
	}
	if strings.Contains(string(record), "AAAAC3Nza") {
		t.Errorf("vm.json contains key material:\n%s", record)
	}
}

// hostAuthorizedKeysFile points HOME at a fake host account holding one of the
// authorized_keys files --host-authorized-keys reads. relative names the file
// under that home directory.
func hostAuthorizedKeysFile(t *testing.T, relative, contents string) string {
	t.Helper()
	home := os.Getenv("HOME")
	if !strings.HasPrefix(home, os.TempDir()) {
		home = t.TempDir()
		t.Setenv("HOME", home)
	}
	path := filepath.Join(home, relative)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("creating %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatalf("writing the fake %s: %v", relative, err)
	}
	return path
}

func TestCreate_AuthorizesTheHostKeysAlongsideTheKeysGivenByFlag(t *testing.T) {
	stateDir, keyPath := createEnv(t)
	hostKey := "ssh-rsa AAAAB3NzaC1yc2EAAAADAQABAAABgQDS8kRJ operator@laptop"
	hostAuthorizedKeysFile(t, ".ssh/authorized_keys", "# the operator's laptop\n"+hostKey+"\n")

	code, _, stderr := cliRun(t, createHost(t), stateDir,
		createArgs(keyPath, "--host-authorized-keys")...)
	if code != ExitOK {
		t.Fatalf("exit code = %d: %s", code, stderr)
	}

	vm := loadVM(t, stateDir, "agent-01")
	userData, err := os.ReadFile(vm.Paths.UserData)
	if err != nil {
		t.Fatalf("reading the generated user-data: %v", err)
	}
	for _, want := range []string{strings.TrimSpace(publicKey), hostKey} {
		if !strings.Contains(string(userData), want) {
			t.Errorf("%q was not authorized:\n%s", want, userData)
		}
	}
	// Both sources are recorded, so the guest's authorized keys stay traceable.
	if len(vm.Guest.SSHKeyPaths) != 2 ||
		!strings.HasSuffix(vm.Guest.SSHKeyPaths[1], filepath.Join(".ssh", "authorized_keys")) {
		t.Errorf("recorded key paths = %v, want the flag's key file and the host's authorized_keys", vm.Guest.SSHKeyPaths)
	}
}

func TestCreate_AuthorizesTheHostKeysWithoutASSHKeyFlag(t *testing.T) {
	stateDir, _ := createEnv(t)
	hostAuthorizedKeysFile(t, ".ssh/authorized_keys", publicKey)

	code, _, stderr := cliRun(t, createHost(t), stateDir,
		"create", "agent-01", "--host-authorized-keys")
	if code != ExitOK {
		t.Fatalf("exit code = %d: %s", code, stderr)
	}

	vm := loadVM(t, stateDir, "agent-01")
	userData, err := os.ReadFile(vm.Paths.UserData)
	if err != nil {
		t.Fatalf("reading the generated user-data: %v", err)
	}
	// The same key from both sources is authorized once, not twice.
	if got := strings.Count(string(userData), strings.TrimSpace(publicKey)); got != 1 {
		t.Errorf("the host key appears %d times in the seed, want 1:\n%s", got, userData)
	}
}

func TestCreate_ReadsBothHostAuthorizedKeysLocations(t *testing.T) {
	stateDir, keyPath := createEnv(t)
	nested := "ssh-rsa AAAAB3NzaC1yc2EAAAADAQABAAABgQDS8kRJ operator@laptop"
	// sshd is routinely pointed at the nested file instead of the plain one,
	// so a host that keeps its keys there must not come up empty.
	nestedPath := hostAuthorizedKeysFile(t, ".ssh/authorized-keys/authorized_keys", nested+"\n")

	code, _, stderr := cliRun(t, createHost(t), stateDir,
		createArgs(keyPath, "--host-authorized-keys")...)
	if code != ExitOK {
		t.Fatalf("exit code = %d: %s", code, stderr)
	}

	vm := loadVM(t, stateDir, "agent-01")
	userData, err := os.ReadFile(vm.Paths.UserData)
	if err != nil {
		t.Fatalf("reading the generated user-data: %v", err)
	}
	if !strings.Contains(string(userData), nested) {
		t.Errorf("the key in ~/.ssh/authorized-keys/authorized_keys was not authorized:\n%s", userData)
	}
	if !slices.Equal(vm.Guest.SSHKeyPaths, []string{keyPath, nestedPath}) {
		t.Errorf("recorded key paths = %v, want the flag's key file and %s", vm.Guest.SSHKeyPaths, nestedPath)
	}
}

func TestCreate_ReportsWhenTheHostHasNoAuthorizedKeys(t *testing.T) {
	stateDir, keyPath := createEnv(t)
	t.Setenv("HOME", t.TempDir())
	fake := createHost(t)

	code, _, stderr := cliRun(t, fake, stateDir, createArgs(keyPath, "--host-authorized-keys")...)
	if code != ExitUsage {
		t.Errorf("exit code = %d, want %d", code, ExitUsage)
	}
	if !strings.Contains(stderr, "authorized_keys") {
		t.Errorf("stderr does not name the missing file:\n%s", stderr)
	}
	if len(fake.Calls()) != 0 {
		t.Errorf("a missing key file must be reported before any tool runs:\n%s", fake)
	}
}

func TestCreate_RejectsAnInvalidVMName(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)
	fake := createHost(t)

	code, _, _ := cliRun(t, fake, stateDir, "create", "Agent VM", "--ssh-key", keyPath)
	if code != ExitUsage {
		t.Errorf("exit code = %d, want %d", code, ExitUsage)
	}
	if len(fake.Calls()) != 0 {
		t.Errorf("an invalid name must be rejected before any tool runs:\n%s", fake)
	}
}

func TestCreate_RefusesNoStartAndSaysWhy(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)
	fake := createHost(t)

	code, _, stderr := cliRun(t, fake, stateDir, createArgs(keyPath, "--no-start")...)
	if code != ExitUsage {
		t.Errorf("exit code = %d, want %d", code, ExitUsage)
	}
	// An operator who asked for a stopped VM must not silently get a running one.
	if !strings.Contains(stderr, "cloud-init") || !strings.Contains(stderr, "agent-vm stop") {
		t.Errorf("the refusal should explain the constraint and the alternative:\n%s", stderr)
	}
	if len(fake.Calls()) != 0 {
		t.Errorf("nothing may run when the flags cannot be honored:\n%s", fake)
	}
}

func TestCreate_RefusesAVMThatAlreadyExists(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)

	if code, _, stderr := cliRun(t, createHost(t), stateDir, createArgs(keyPath)...); code != ExitOK {
		t.Fatalf("first create failed with %d: %s", code, stderr)
	}
	code, _, _ := cliRun(t, createHost(t), stateDir, createArgs(keyPath)...)
	if code != ExitConflict {
		t.Errorf("exit code = %d, want %d", code, ExitConflict)
	}
}

func TestCreate_RefusesALibvirtDomainItDoesNotOwn(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)
	fake := createHost(t)
	// Someone else's domain happens to have the name we were asked for.
	fake.RespondPrefix("virsh --connect qemu:///system list --all --name",
		hostexec.FakeResponse{Stdout: "agent-01\n"})

	code, _, stderr := cliRun(t, fake, stateDir, createArgs(keyPath)...)
	if code != ExitConflict {
		t.Errorf("exit code = %d, want %d", code, ExitConflict)
	}
	if !strings.Contains(stderr, "no record of it") {
		t.Errorf("the refusal should say the domain is not ours:\n%s", stderr)
	}
	for _, argv := range fake.Argvs() {
		if strings.Contains(argv, "virt-install --connect") || strings.Contains(argv, "undefine") {
			t.Errorf("a domain this tool did not create must not be touched: %v", argv)
		}
	}
}

func TestCreate_RollsBackEverythingAfterAFailure(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)
	fake := ownedBy(createHost(t), stateDir, "agent-01")
	// The domain is defined and started, and then a later step fails.
	fake.RespondPrefix("virsh --connect qemu:///system dumpxml", hostexec.FakeResponse{
		ExitCode: 1, Stderr: "error: failed to get domain 'agent-01'",
	})

	code, _, _ := cliRun(t, fake, stateDir, createArgs(keyPath)...)
	if code != ExitFailure {
		t.Errorf("exit code = %d, want %d", code, ExitFailure)
	}

	argvs := strings.Join(fake.Argvs(), "\n")
	for _, want := range []string{
		"virsh --connect qemu:///system destroy agent-01",
		"virsh --connect qemu:///system undefine agent-01",
	} {
		if !strings.Contains(argvs, want) {
			t.Errorf("rollback did not run %q:\n%s", want, argvs)
		}
	}
	if strings.Contains(argvs, "--remove-all-storage") {
		t.Error("rollback must delete its own files, never hand the decision to libvirt")
	}
	// A failed create leaves no state directory behind.
	if _, err := os.Stat(filepath.Join(stateDir, "vms", "agent-01")); !os.IsNotExist(err) {
		t.Errorf("the VM state directory survived a failed create: %v", err)
	}
}

func TestCreate_RollbackDoesNotUndefineADomainItDoesNotOwn(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)
	fake := createHost(t)
	definedByVirtInstall(fake, func() error {
		return &hostexec.ToolError{Tool: "virt-install", ExitCode: 1, Stderr: "ERROR    Guest name 'agent-01' is already in use"}
	})
	// Another tool defined a domain of this name while the image was being
	// looked up. Its disk is not this create's overlay.
	fake.RespondPrefix("virsh --connect qemu:///system domblklist", hostexec.FakeResponse{
		Stdout: " Target   Source\n-----------------------------\n vda      /var/lib/libvirt/images/other.qcow2\n\n",
	})

	code, _, stderr := cliRun(t, fake, stateDir, createArgs(keyPath)...)
	if code != ExitCleanup {
		t.Errorf("exit code = %d, want %d\n%s", code, ExitCleanup, stderr)
	}
	if fake.Ran("virsh --connect qemu:///system undefine agent-01") || fake.Ran("virsh --connect qemu:///system destroy agent-01") {
		t.Errorf("rollback undefined a domain this create did not own:\n%s", strings.Join(fake.Argvs(), "\n"))
	}
	if !strings.Contains(stderr, "refusing to undefine") {
		t.Errorf("the refusal should say the domain is not ours:\n%s", stderr)
	}
}

func TestCreate_RefusesAnOverlaySymlinkThatLeavesTheStateDirectory(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)
	dir := filepath.Join(stateDir, "vms", "agent-01")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	outside := filepath.Join(t.TempDir(), "outside.qcow2")
	if err := os.Symlink(outside, filepath.Join(dir, state.OverlayFile)); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}

	fake := createHost(t)
	code, _, stderr := cliRun(t, fake, stateDir, createArgs(keyPath)...)
	if code == ExitOK {
		t.Fatal("create wrote an overlay through a symlink that leaves the state directory")
	}
	if !strings.Contains(stderr, "outside the state directory") {
		t.Errorf("the refusal should name the escaping path:\n%s", stderr)
	}
	for _, argv := range fake.Argvs() {
		if strings.HasPrefix(argv, "qemu-img create") {
			t.Errorf("qemu-img must not run for an overlay that resolves outside the state directory:\n%s", strings.Join(fake.Argvs(), "\n"))
		}
	}
	if _, err := os.Lstat(outside); err == nil {
		t.Error("qemu-img followed the symlink and wrote outside the state directory")
	}
}

func TestCreate_RollsBackWithoutUndefiningADomainItNeverDefined(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)
	fake := createHost(t)
	fake.RespondPrefix("virt-install", hostexec.FakeResponse{
		ExitCode: 1, Stderr: "ERROR    Requested operation is not valid",
	})

	code, _, stderr := cliRun(t, fake, stateDir, createArgs(keyPath)...)
	if code != ExitFailure {
		t.Errorf("exit code = %d, want %d", code, ExitFailure)
	}
	// The failure has to carry the tool, its exit status, and its stderr.
	if !strings.Contains(stderr, "virt-install") || !strings.Contains(stderr, "not valid") {
		t.Errorf("the error does not explain what failed:\n%s", stderr)
	}
	for _, argv := range fake.Argvs() {
		if strings.Contains(argv, "undefine") {
			t.Errorf("nothing was defined, so nothing may be undefined: %v", argv)
		}
	}
}

// definedByVirtInstall makes virt-install define agent-01 and then end with
// fail, the way a run killed or failing between defining and booting the guest
// does. The domain is listed only once virt-install has run, so the existence
// check before it still finds the name free.
func definedByVirtInstall(fake *hostexec.Fake, fail func() error) {
	var defined atomic.Bool
	fake.RespondPrefix("virt-install", hostexec.FakeResponse{Do: func(hostexec.Command) error {
		defined.Store(true)
		return fail()
	}})
	fake.MatchFunc = func(c hostexec.Command) (hostexec.FakeResponse, bool) {
		if strings.Join(c.Argv(), " ") == "virsh --connect qemu:///system list --all --name" && defined.Load() {
			return hostexec.FakeResponse{Stdout: "agent-01\n\n"}, true
		}
		return hostexec.FakeResponse{}, false
	}
	fake.RespondPrefix("virsh --connect qemu:///system domstate agent-01", hostexec.FakeResponse{Stdout: "running\n"})
}

func assertRolledBack(t *testing.T, fake *hostexec.Fake, stateDir string, code int, stderr string) {
	t.Helper()
	if code == ExitCleanup || strings.Contains(stderr, "still present") {
		t.Errorf("rollback left host state behind (exit %d):\n%s", code, stderr)
	}
	for _, want := range []string{
		"virsh --connect qemu:///system destroy agent-01",
		"virsh --connect qemu:///system undefine agent-01",
	} {
		if !fake.Ran(want) {
			t.Errorf("rollback did not run %q:\n%s", want, strings.Join(fake.Argvs(), "\n"))
		}
	}
	if _, err := os.Stat(filepath.Join(stateDir, "vms", "agent-01")); !os.IsNotExist(err) {
		t.Errorf("the VM state directory survived a failed create: %v", err)
	}
}

func TestCreate_RollsBackADomainVirtInstallDefinedBeforeFailing(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)
	fake := ownedBy(createHost(t), stateDir, "agent-01")
	definedByVirtInstall(fake, func() error {
		return &hostexec.ToolError{Tool: "virt-install", ExitCode: 1, Stderr: "ERROR    internal error: process exited while connecting to monitor"}
	})

	code, _, stderr := cliRun(t, fake, stateDir, createArgs(keyPath)...)
	if code != ExitFailure {
		t.Errorf("exit code = %d, want %d\n%s", code, ExitFailure, stderr)
	}
	assertRolledBack(t, fake, stateDir, code, stderr)
}

func TestCreate_InterruptedDuringVirtInstallStillRollsBack(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)
	fake := ownedBy(createHost(t), stateDir, "agent-01")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Ctrl-C arrives while virt-install runs, after it has defined the domain.
	definedByVirtInstall(fake, func() error {
		cancel()
		return context.Canceled
	})

	code, _, stderr := cliRunContext(ctx, t, fake, stateDir, createArgs(keyPath)...)
	assertRolledBack(t, fake, stateDir, code, stderr)
}

func TestCreate_InterruptedAfterTheDomainIsDefinedStillRollsBack(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)
	fake := ownedBy(createHost(t), stateDir, "agent-01")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Ctrl-C arrives while the domain XML is being captured.
	fake.RespondPrefix("virsh --connect qemu:///system dumpxml", hostexec.FakeResponse{Do: func(hostexec.Command) error {
		cancel()
		return context.Canceled
	}})

	code, _, stderr := cliRunContext(ctx, t, fake, stateDir, createArgs(keyPath)...)
	assertRolledBack(t, fake, stateDir, code, stderr)
}

func TestCreate_ReportsADomainItCouldNotConfirmWasNeverDefined(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)
	fake := ownedBy(createHost(t), stateDir, "agent-01")
	definedByVirtInstall(fake, func() error {
		return &hostexec.ToolError{Tool: "virt-install", ExitCode: 1, Stderr: "ERROR    lost the connection"}
	})
	fake.RespondPrefix("virsh --connect qemu:///system domstate agent-01", hostexec.FakeResponse{
		ExitCode: 1, Stderr: "error: failed to connect to the hypervisor",
	})

	code, _, stderr := cliRun(t, fake, stateDir, createArgs(keyPath)...)
	if code != ExitCleanup {
		t.Errorf("exit code = %d, want %d\n%s", code, ExitCleanup, stderr)
	}
	if !strings.Contains(stderr, "may have been defined") {
		t.Errorf("a domain rollback could not rule out must be reported:\n%s", stderr)
	}
}

func TestCreate_ACleanupFailureExitsSevenWhateverStartedIt(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)
	fake := ownedBy(createHost(t), stateDir, "agent-01")
	// The step after virt-install times out, and undefining then fails.
	fake.RespondPrefix("virsh --connect qemu:///system dumpxml", hostexec.FakeResponse{
		Err: &hostexec.TimeoutError{Tool: "virsh"},
	})
	fake.RespondPrefix("virsh --connect qemu:///system undefine", hostexec.FakeResponse{
		ExitCode: 1, Stderr: "error: Failed to undefine domain",
	})

	code, _, stderr := cliRun(t, fake, stateDir, createArgs(keyPath)...)
	if code != ExitCleanup {
		t.Errorf("exit code = %d, want %d\n%s", code, ExitCleanup, stderr)
	}
}

func TestCreate_AFailedBaseImageBuildLeavesNoVMDirectory(t *testing.T) {
	t.Parallel()
	// No cached image, and podman is missing, so the build fails at once.
	stateDir := t.TempDir()
	keyPath := filepath.Join(t.TempDir(), "id_ed25519.pub")
	if err := os.WriteFile(keyPath, []byte(publicKey), 0o600); err != nil {
		t.Fatalf("writing the key file: %v", err)
	}
	fake := createHost(t)
	fake.Missing["podman"] = true

	code, _, stderr := cliRun(t, fake, stateDir, createArgs(keyPath)...)
	if code == ExitOK {
		t.Fatalf("create succeeded without a base image:\n%s", stderr)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "vms", "agent-01")); !os.IsNotExist(err) {
		t.Errorf("the failed create left its VM directory behind: %v", err)
	}
}

func TestCreate_ReportsHostStateItCouldNotCleanUp(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)
	fake := ownedBy(createHost(t), stateDir, "agent-01")
	fake.RespondPrefix("virsh --connect qemu:///system dumpxml", hostexec.FakeResponse{
		ExitCode: 1, Stderr: "error: failed to get domain",
	})
	fake.RespondPrefix("virsh --connect qemu:///system undefine", hostexec.FakeResponse{
		ExitCode: 1, Stderr: "error: Failed to undefine domain",
	})

	code, _, stderr := cliRun(t, fake, stateDir, createArgs(keyPath)...)
	if code != ExitCleanup {
		t.Errorf("exit code = %d, want %d", code, ExitCleanup)
	}
	if !strings.Contains(stderr, "still present") {
		t.Errorf("an incomplete cleanup must list what is left:\n%s", stderr)
	}
}

// Recreating a VM keeps its MAC. dnsmasq still has the previous boot's lease,
// and that lease has the latest expiry until the new guest is handed one.
// The first probe goes to the stale address and is refused; the lease granted
// during the wait is the one create has to follow.
func TestCreate_FollowsTheNATLeaseGrantedWhileSSHIsRefused(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)
	fake := createHost(t)
	fake.RespondPrefix("virsh --connect qemu:///system domiflist", hostexec.FakeResponse{
		Stdout: strings.ReplaceAll(readToolout(t, "virsh-domiflist.txt"), "aa:bb:cc:dd:ee:ff", "02:44:3d:00:cf:97"),
	})

	staleLeases := readToolout(t, "virsh-net-dhcp-leases.txt")
	currentLeases := staleLeases + " 2026-10-15 17:26:19   02:44:3d:00:cf:97   ipv4       192.168.171.141/24   snaphop-runner-1   ff:32:39:f9:b5:00:02:00:00:ab:11:df:c4:22:d2:ce:84:51:eb\n"
	staleAddresses := readToolout(t, "virsh-domifaddr-source-lease.txt")
	currentAddresses := staleAddresses + " -          -                    ipv4         192.168.171.141/24\n"

	var staleProbes atomic.Int32
	fake.MatchFunc = func(c hostexec.Command) (hostexec.FakeResponse, bool) {
		argv := strings.Join(c.Argv(), " ")
		granted := staleProbes.Load() > 0
		switch {
		case strings.Contains(argv, "net-dhcp-leases"):
			if granted {
				return hostexec.FakeResponse{Stdout: currentLeases}, true
			}
			return hostexec.FakeResponse{Stdout: staleLeases}, true
		case strings.Contains(argv, "domifaddr"):
			if granted {
				return hostexec.FakeResponse{Stdout: currentAddresses}, true
			}
			return hostexec.FakeResponse{Stdout: staleAddresses}, true
		case strings.Contains(argv, "192.168.171.140"):
			staleProbes.Add(1)
			return hostexec.FakeResponse{
				ExitCode: 255,
				Stderr:   "ssh: connect to host 192.168.171.140 port 22: No route to host\n",
			}, true
		case strings.Contains(argv, "192.168.171.141"):
			return hostexec.FakeResponse{}, true
		default:
			return hostexec.FakeResponse{}, false
		}
	}

	code, stdout, stderr := cliRun(t, fake, stateDir, createArgs(keyPath, "--no-update")...)
	if code != ExitOK {
		t.Fatalf("exit code = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stderr, "Waiting for SSH on 192.168.171.140") || !strings.Contains(stderr, "Waiting for SSH on 192.168.171.141") {
		t.Errorf("the wait did not follow the lease granted while SSH was refused:\n%s", stderr)
	}
	if !strings.Contains(stdout, "192.168.171.141") || strings.Contains(stdout, "192.168.171.140") {
		t.Errorf("create reported the wrong address:\n%s", stdout)
	}
	if staleProbes.Load() == 0 {
		t.Error("the stale lease was never probed")
	}
}

func TestCreate_ABootTimeoutLeavesTheVMInPlace(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)
	fake := createHost(t)
	// The guest never gets an address: it is booting slowly, or not at all.
	fake.RespondPrefix("virsh --connect qemu:///system domifaddr", hostexec.FakeResponse{
		Stdout: " Name       MAC address         Protocol   Address\n" +
			"-------------------------------------------------------------\n\n",
	})

	code, _, stderr := cliRun(t, fake, stateDir, createArgs(keyPath, "--wait-for-ssh", "1ns")...)
	if code != ExitTimeout {
		t.Errorf("exit code = %d, want %d\n%s", code, ExitTimeout, stderr)
	}
	// The VM stays: "it booted slowly" and "it failed to boot" need the same
	// evidence, and destroying it would throw that away.
	vm := loadVM(t, stateDir, "agent-01")
	if vm.Name != "agent-01" {
		t.Errorf("vm.json = %+v, want the VM still recorded", vm)
	}
	for _, argv := range fake.Argvs() {
		if strings.Contains(argv, "undefine") {
			t.Errorf("a boot timeout must not undefine the VM: %v", argv)
		}
	}
}

func TestCreate_WaitingCanBeDisabled(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)
	fake := createHost(t)

	code, stdout, stderr := cliRun(t, fake, stateDir, createArgs(keyPath, "--wait-for-ssh", "0")...)
	if code != ExitOK {
		t.Fatalf("exit code = %d: %s", code, stderr)
	}
	for _, argv := range fake.Argvs() {
		if strings.HasPrefix(argv, "ssh ") {
			t.Errorf("--wait-for-ssh 0 must not probe SSH: %v", argv)
		}
	}
	if strings.Contains(stdout, "192.168.122.3") {
		t.Errorf("no wait means no address to report:\n%s", stdout)
	}
	if !strings.Contains(stdout, "was not updated") || !strings.Contains(stdout, "agent-vm update agent-01") {
		t.Errorf("a create that does not wait should say the guest was not updated:\n%s", stdout)
	}
}

// A bridge running the spanning tree protocol holds a guest's tap port in
// listening and learning for the forward delay each, so the guest cannot
// finish DHCP for twice that time and the boot takes about 30 seconds longer.
// The VM is still created — the bridge works — but create says why the wait is
// long, because otherwise it reads as a slow image or a broken guest.
func TestCreate_WarnsAboutASpanningTreeForwardDelayAndStillCreatesTheVM(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)
	fake := createHost(t)
	fake.Respond("ip -d -json link show type bridge", hostexec.FakeResponse{
		Stdout: readToolout(t, "ip-d-json-link-show-type-bridge.txt"),
	})

	code, stdout, stderr := cliRun(t, fake, stateDir,
		createArgs(keyPath, "--network", "bridge", "--bridge", "br40")...)
	if code != ExitOK {
		t.Fatalf("exit code = %d: %s", code, stderr)
	}
	out := stdout + stderr
	if !strings.Contains(out, "stp_state 0") {
		t.Errorf("create did not tell the operator how to remove the boot delay:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "vms", "agent-01", "vm.json")); err != nil {
		t.Errorf("a warning must not stop the create: %v", err)
	}

	// --quiet suppresses progress, not findings: a host misconfiguration that
	// costs every VM half a minute is not noise to be silenced.
	quiet := createHost(t)
	quiet.Respond("ip -d -json link show type bridge", hostexec.FakeResponse{
		Stdout: readToolout(t, "ip-d-json-link-show-type-bridge.txt"),
	})
	quietDir, quietKey := createEnv(t)
	code, _, stderr = cliRun(t, quiet, quietDir,
		append([]string{"--quiet"}, createArgs(quietKey, "--network", "bridge", "--bridge", "br40")...)...)
	if code != ExitOK {
		t.Fatalf("exit code = %d: %s", code, stderr)
	}
	if !strings.Contains(stderr, "stp_state 0") {
		t.Errorf("--quiet hid the boot-delay warning:\n%s", stderr)
	}
}

func TestCreate_BridgeModeValidatesTheBridgeAndCreatesNothing(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)
	fake := createHost(t)
	fake.Respond("ip -d -json link show type bridge", hostexec.FakeResponse{
		Stdout: readToolout(t, "ip-d-json-link-show-type-bridge.txt"),
	})

	code, _, stderr := cliRun(t, fake, stateDir,
		createArgs(keyPath, "--network", "bridge", "--bridge", "br40")...)
	if code != ExitOK {
		t.Fatalf("exit code = %d: %s", code, stderr)
	}

	argvs := strings.Join(fake.Argvs(), "\n")
	if !strings.Contains(argvs, "ip -d -json link show type bridge") {
		t.Errorf("the bridge was not validated:\n%s", argvs)
	}
	// Host networking belongs to the operator: a bridge is checked, never made.
	for _, argv := range fake.Argvs() {
		if strings.Contains(argv, "ip link add") || strings.Contains(argv, "net-define") {
			t.Errorf("bridged mode must not change host networking: %v", argv)
		}
	}
	if !strings.Contains(argvs, "--network bridge=br40,model=virtio") {
		t.Errorf("the guest was not attached to the bridge:\n%s", argvs)
	}
	vm := loadVM(t, stateDir, "agent-01")
	if vm.Network.Bridge != "br40" {
		// The mode is recorded so a guest's exposure is auditable afterwards.
		t.Errorf("vm.json network = %+v, want the bridge recorded", vm.Network)
	}
	// A bridged guest is on the operator's LAN and on no libvirt network at
	// all. Naming one here would make the record describe an isolation the
	// guest does not have, which is the reading the field exists to prevent.
	if vm.Network.Name != "" {
		t.Errorf("vm.json records the libvirt network %q for a bridged VM: %+v", vm.Network.Name, vm.Network)
	}
}

func TestCreate_BridgeModePublishesSSHWithMDNS(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)
	fake := createHost(t)
	fake.Respond("ip -d -json link show type bridge", hostexec.FakeResponse{
		Stdout: readToolout(t, "ip-d-json-link-show-type-bridge.txt"),
	})

	code, _, stderr := cliRun(t, fake, stateDir,
		createArgs(keyPath, "--network", "bridge", "--bridge", "br40")...)
	if code != ExitOK {
		t.Fatalf("exit code = %d: %s", code, stderr)
	}

	userData := readVMUserData(t, stateDir, "agent-01")
	for _, want := range []string{"bootcmd:", "name='agent-01'", "MulticastDNS=yes", "Type=_ssh._tcp", "resolvectl mdns"} {
		if !strings.Contains(userData, want) {
			t.Errorf("bridged user-data is missing %q:\n%s", want, userData)
		}
	}
}

func TestCreate_NATModeDoesNotPublishMDNS(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)

	code, _, stderr := cliRun(t, createHost(t), stateDir, createArgs(keyPath)...)
	if code != ExitOK {
		t.Fatalf("exit code = %d: %s", code, stderr)
	}

	userData := readVMUserData(t, stateDir, "agent-01")
	for _, forbidden := range []string{"MulticastDNS", "bootcmd:", "_ssh._tcp", "resolvectl"} {
		if strings.Contains(userData, forbidden) {
			t.Errorf("NAT user-data publishes mDNS via %q:\n%s", forbidden, userData)
		}
	}
}

func readVMUserData(t *testing.T, stateDir, name string) string {
	t.Helper()
	vm := loadVM(t, stateDir, name)
	userData, err := os.ReadFile(vm.Paths.UserData)
	if err != nil {
		t.Fatalf("reading the generated user-data: %v", err)
	}
	return string(userData)
}

// TestCreate_NATModeRecordsTheNetworkAndNoBridge is the mirror of the bridged
// case: a bridge can be configured — through the config file or AGENT_VM_BRIDGE
// — while NAT stays the mode, and recording it would claim a LAN attachment the
// guest does not have.
func TestCreate_NATModeRecordsTheNetworkAndNoBridge(t *testing.T) {
	stateDir, keyPath := createEnv(t)
	fake := createHost(t)
	t.Setenv("AGENT_VM_BRIDGE", "br40")

	code, _, stderr := cliRun(t, fake, stateDir, createArgs(keyPath)...)
	if code != ExitOK {
		t.Fatalf("exit code = %d: %s", code, stderr)
	}

	vm := loadVM(t, stateDir, "agent-01")
	if vm.Network.Mode != config.NetworkNAT {
		t.Fatalf("network.mode = %q, want nat", vm.Network.Mode)
	}
	if vm.Network.Bridge != "" {
		t.Errorf("vm.json records bridge %q for a NAT VM: %+v", vm.Network.Bridge, vm.Network)
	}
	if vm.Network.Name == "" {
		t.Errorf("vm.json records no libvirt network for a NAT VM: %+v", vm.Network)
	}
}

func TestCreate_RefusesANATNetworkThatForwardsByBridge(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)
	fake := createHost(t)
	// Someone else's network has the configured name, and it bridges onto the
	// LAN: using it would expose the guest while recording it as NAT.
	fake.Respond("virsh --connect qemu:///system net-dumpxml agent-vm-nat", hostexec.FakeResponse{
		Stdout: "<network>\n  <name>agent-vm-nat</name>\n  <forward mode='bridge'/>\n  <bridge name='br0'/>\n</network>\n",
	})

	code, _, stderr := cliRun(t, fake, stateDir, createArgs(keyPath)...)
	if code != ExitConflict {
		t.Errorf("exit code = %d, want %d\n%s", code, ExitConflict, stderr)
	}
	for _, argv := range fake.Argvs() {
		if strings.Contains(argv, "net-autostart") || strings.HasPrefix(argv, "virt-install --connect") {
			t.Errorf("create went ahead on a network it refused: %s", argv)
		}
	}
	if _, err := os.Stat(filepath.Join(stateDir, "vms", "agent-01")); !os.IsNotExist(err) {
		t.Errorf("the refused create left its state directory: %v", err)
	}
}

func TestCreate_RefusesBridgeModeWithNoBridge(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)
	fake := createHost(t)

	code, _, stderr := cliRun(t, fake, stateDir, createArgs(keyPath, "--network", "bridge")...)
	if code != ExitUsage {
		t.Errorf("exit code = %d, want %d", code, ExitUsage)
	}
	if !strings.Contains(stderr, "--bridge") {
		t.Errorf("the refusal should name the missing flag:\n%s", stderr)
	}
}

func TestCreate_RejectsAPrivateKeyBeforeChangingAnything(t *testing.T) {
	t.Parallel()
	stateDir, _ := createEnv(t)
	fake := createHost(t)
	keyPath := filepath.Join(t.TempDir(), "id_ed25519")
	if err := os.WriteFile(keyPath, []byte("-----BEGIN OPENSSH PRIVATE KEY-----\n"), 0o600); err != nil {
		t.Fatalf("writing the key file: %v", err)
	}

	code, _, stderr := cliRun(t, fake, stateDir, createArgs(keyPath)...)
	if code != ExitUsage {
		t.Errorf("exit code = %d, want %d", code, ExitUsage)
	}
	if !strings.Contains(stderr, "private key") {
		t.Errorf("the refusal should say what the file is:\n%s", stderr)
	}
	if len(fake.Calls()) != 0 {
		t.Errorf("nothing may run before the inputs are accepted:\n%s", fake)
	}
}

func TestCreate_RejectsCloudInitDataCloudInitWouldIgnore(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)
	extra := filepath.Join(t.TempDir(), "extra.yaml")
	if err := os.WriteFile(extra, []byte("packages:\n  - ripgrep\n"), 0o600); err != nil {
		t.Fatalf("writing the user-data file: %v", err)
	}

	code, _, stderr := cliRun(t, createHost(t), stateDir, createArgs(keyPath, "--cloud-init", extra)...)
	if code != ExitUsage {
		t.Errorf("exit code = %d, want %d", code, ExitUsage)
	}
	if strings.Contains(stderr, "ripgrep") {
		t.Errorf("operator-supplied user-data must never be echoed:\n%s", stderr)
	}
}

func TestCreate_MergesOperatorCloudInitData(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)
	extra := filepath.Join(t.TempDir(), "extra.yaml")
	if err := os.WriteFile(extra, []byte("#cloud-config\npackages:\n  - ripgrep\n"), 0o600); err != nil {
		t.Fatalf("writing the user-data file: %v", err)
	}

	code, _, stderr := cliRun(t, createHost(t), stateDir, createArgs(keyPath, "--cloud-init", extra)...)
	if code != ExitOK {
		t.Fatalf("exit code = %d: %s", code, stderr)
	}

	vm := loadVM(t, stateDir, "agent-01")
	userData, err := os.ReadFile(vm.Paths.UserData)
	if err != nil {
		t.Fatalf("reading the generated user-data: %v", err)
	}
	if !strings.Contains(string(userData), "ripgrep") {
		t.Errorf("the operator's user-data was not merged:\n%s", userData)
	}
	if !strings.Contains(string(userData), strings.TrimSpace(publicKey)) {
		t.Errorf("merging must not drop the authorized key:\n%s", userData)
	}
}

func TestCreate_InstallsTheOperatorsOpencodeConfig(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)
	configPath := filepath.Join(t.TempDir(), "opencode.json")
	contents := `{"$schema":"https://opencode.ai/config.json","permission":{"bash":"ask"}}`
	if err := os.WriteFile(configPath, []byte(contents), 0o600); err != nil {
		t.Fatalf("writing the opencode config: %v", err)
	}

	code, _, stderr := cliRun(t, createHost(t), stateDir, createArgs(keyPath, "--opencode-config", configPath)...)
	if code != ExitOK {
		t.Fatalf("exit code = %d: %s", code, stderr)
	}

	vm := loadVM(t, stateDir, "agent-01")
	userData, err := os.ReadFile(vm.Paths.UserData)
	if err != nil {
		t.Fatalf("reading the generated user-data: %v", err)
	}
	encoded := base64.StdEncoding.EncodeToString([]byte(contents))
	if !strings.Contains(string(userData), encoded) {
		t.Errorf("the operator's opencode.json is not in the user-data:\n%s", userData)
	}
	if !strings.Contains(string(userData), "/etc/skel/.config/opencode/opencode.json") {
		t.Errorf("the config is not written where the login user inherits it:\n%s", userData)
	}
}

func TestCreate_RejectsAnOpencodeConfigThatIsNotJSON(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)
	configPath := filepath.Join(t.TempDir(), "opencode.json")
	if err := os.WriteFile(configPath, []byte("permission:\n  bash: allow\n"), 0o600); err != nil {
		t.Fatalf("writing the opencode config: %v", err)
	}

	fake := createHost(t)
	code, _, stderr := cliRun(t, fake, stateDir, createArgs(keyPath, "--opencode-config", configPath)...)
	if code != ExitUsage {
		t.Errorf("exit code = %d, want %d", code, ExitUsage)
	}
	// An opencode.json may hold credentials, so only its path is reported.
	if strings.Contains(stderr, "bash: allow") {
		t.Errorf("the operator's config must never be echoed:\n%s", stderr)
	}
}

func TestCreate_RejectsAMissingOpencodeConfig(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)
	missing := filepath.Join(t.TempDir(), "opencode.json")

	fake := createHost(t)
	code, _, stderr := cliRun(t, fake, stateDir, createArgs(keyPath, "--opencode-config", missing)...)
	if code != ExitUsage {
		t.Errorf("exit code = %d, want %d", code, ExitUsage)
	}
	if !strings.Contains(stderr, missing) {
		t.Errorf("the error does not name the file:\n%s", stderr)
	}
	// A path typo must cost nothing on the host.
	if len(fake.Calls()) != 0 {
		t.Errorf("nothing may run before the inputs are accepted:\n%s", fake)
	}
}

// badInputFiles are operator-supplied files the guest would refuse: user-data
// cloud-init would ignore for lack of a header, and an opencode.json that is
// not JSON.
var badInputFiles = []struct {
	name, flag, contents string
}{
	{"cloud-init without a header", "--cloud-init", "packages:\n  - ripgrep\n"},
	{"opencode config that is not JSON", "--opencode-config", "permission:\n  bash: allow\n"},
}

// assertNothingRan checks that a create was refused before it touched the
// host: no tool ran — not a version check, not a base image build, not a virsh
// query — no lock was taken, and no VM directory was made.
func assertNothingRan(t *testing.T, fake *hostexec.Fake, stateDir string) {
	t.Helper()
	if len(fake.Calls()) != 0 {
		t.Errorf("nothing may run before the input files are accepted:\n%s", fake)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "locks", "vm-agent-01.lock")); !os.IsNotExist(err) {
		t.Errorf("the VM was locked before its input files were accepted: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "vms", "agent-01")); !os.IsNotExist(err) {
		t.Errorf("the VM directory was made before its input files were accepted: %v", err)
	}
}

func TestCreate_RejectsBadInputFilesBeforeTouchingTheHost(t *testing.T) {
	t.Parallel()
	for _, tc := range badInputFiles {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// No cached base image: a create that got as far as ensuring it
			// would start a build.
			stateDir := t.TempDir()
			keyPath := filepath.Join(t.TempDir(), "id_ed25519.pub")
			if err := os.WriteFile(keyPath, []byte(publicKey), 0o600); err != nil {
				t.Fatalf("writing the key file: %v", err)
			}
			input := filepath.Join(t.TempDir(), "input")
			if err := os.WriteFile(input, []byte(tc.contents), 0o600); err != nil {
				t.Fatalf("writing the input file: %v", err)
			}

			fake := createHost(t)
			code, _, stderr := cliRun(t, fake, stateDir, createArgs(keyPath, tc.flag, input)...)
			if code != ExitUsage {
				t.Errorf("exit code = %d, want %d\n%s", code, ExitUsage, stderr)
			}
			if !strings.Contains(stderr, input) {
				t.Errorf("the refusal does not name the file:\n%s", stderr)
			}
			assertNothingRan(t, fake, stateDir)
		})
	}
}

func TestCreate_DryRunRejectsBadInputFiles(t *testing.T) {
	t.Parallel()
	for _, tc := range badInputFiles {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stateDir, keyPath := createEnv(t)
			input := filepath.Join(t.TempDir(), "input")
			if err := os.WriteFile(input, []byte(tc.contents), 0o600); err != nil {
				t.Fatalf("writing the input file: %v", err)
			}

			fake := createHost(t)
			args := append([]string{"--dry-run"}, createArgs(keyPath, tc.flag, input)...)
			code, stdout, stderr := cliRun(t, fake, stateDir, args...)
			if code != ExitUsage {
				t.Errorf("a dry run must refuse what the real run would: exit code = %d, want %d\nstdout:\n%s\nstderr:\n%s",
					code, ExitUsage, stdout, stderr)
			}
			if strings.Contains(stdout, "virt-install") {
				t.Errorf("a refused dry run must not print a plan:\n%s", stdout)
			}
			assertNothingRan(t, fake, stateDir)
		})
	}
}

func TestCreate_ChecksVirtMakeFSBeforeLocking(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)
	fake := createHost(t)
	// libguestfs 1.48 is below the 1.50 floor virt-make-fs is held to.
	fake.Respond("virt-make-fs --version", hostexec.FakeResponse{Stdout: "virt-make-fs 1.48.6\n"})

	code, _, stderr := cliRun(t, fake, stateDir, createArgs(keyPath)...)
	if code != ExitHostNotReady {
		t.Errorf("exit code = %d, want %d\n%s", code, ExitHostNotReady, stderr)
	}
	if !strings.Contains(stderr, "virt-make-fs") {
		t.Errorf("the refusal does not name the tool:\n%s", stderr)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "locks", "vm-agent-01.lock")); !os.IsNotExist(err) {
		t.Errorf("the VM was locked before its tools were checked: %v", err)
	}
	for _, argv := range fake.Argvs() {
		if strings.HasPrefix(argv, "virsh --connect") || strings.HasPrefix(argv, "virt-make-fs --type") {
			t.Errorf("create ran %q before refusing an unusable virt-make-fs", argv)
		}
	}
}

func TestCreate_PassesVirtInstallArgumentsThrough(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)
	fake := createHost(t)

	code, _, stderr := cliRun(t, fake, stateDir,
		createArgs(keyPath, "--virt-install-arg", "--tpm", "--virt-install-arg", "backend.type=emulator")...)
	if code != ExitOK {
		t.Fatalf("exit code = %d: %s", code, stderr)
	}
	if !strings.Contains(strings.Join(fake.Argvs(), "\n"), "--tpm backend.type=emulator") {
		t.Errorf("the passthrough arguments did not reach virt-install:\n%s", fake)
	}
}

func TestCreate_MaxMemoryReachesVirtInstallAndTheVMRecord(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)
	fake := createHost(t)

	code, _, stderr := cliRun(t, fake, stateDir,
		append(createArgs(keyPath), "--memory", "4G", "--max-memory", "16G")...)
	if code != ExitOK {
		t.Fatalf("exit code = %d: %s", code, stderr)
	}

	argv := strings.Join(fake.Argvs(), "\n")
	for _, want := range []string{
		"--memory 4096,maxMemory=16384,maxMemory.slots=16",
		"--memdev model=virtio-mem,target.node=0,target.block=2048,target.size=12288,target.requested=0",
	} {
		if !strings.Contains(argv, want) {
			t.Errorf("virt-install was not asked for %q:\n%s", want, fake)
		}
	}

	// The ceiling has to be recorded, because it is the only thing that says
	// how far `virsh update-memory-device` may grow this VM.
	vm := loadVM(t, stateDir, "agent-01")
	if vm.Resources.MaxMemory != 16*config.GiB {
		t.Errorf("recorded maxMemory = %s, want 16G", vm.Resources.MaxMemory)
	}
}

func TestCreate_RejectsAMaxMemoryBelowTheBootMemory(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)
	fake := createHost(t)

	code, _, _ := cliRun(t, fake, stateDir,
		append(createArgs(keyPath), "--memory", "4G", "--max-memory", "2G")...)
	if code != ExitUsage {
		t.Fatalf("exit code = %d, want %d for a ceiling under the boot memory", code, ExitUsage)
	}
	for _, argv := range fake.Argvs() {
		if strings.HasPrefix(argv, "virt-install ") {
			t.Errorf("nothing should have been defined: %v", argv)
		}
	}
}

func TestCreate_SwapReachesTheSeedAndTheVMRecord(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)

	code, stdout, stderr := cliRun(t, createHost(t), stateDir,
		append(createArgs(keyPath), "--swap", "4G")...)
	if code != ExitOK {
		t.Fatalf("exit code = %d: %s", code, stderr)
	}
	if !strings.Contains(stdout, "4.0G swap") {
		t.Errorf("create did not report the swap file:\n%s", stdout)
	}

	vm := loadVM(t, stateDir, "agent-01")
	if vm.Resources.Swap != 4*config.GiB {
		t.Errorf("recorded swap = %s, want 4G", vm.Resources.Swap)
	}
	userData, err := os.ReadFile(vm.Paths.UserData)
	if err != nil {
		t.Fatalf("reading the generated user-data: %v", err)
	}
	for _, want := range []string{"filename: /swapfile", `size: "4G"`} {
		if !strings.Contains(string(userData), want) {
			t.Errorf("user-data is missing %q:\n%s", want, userData)
		}
	}
	record, err := os.ReadFile(filepath.Join(vm.Paths.Dir, state.VMRecordFile))
	if err != nil {
		t.Fatalf("reading vm.json: %v", err)
	}
	if !strings.Contains(string(record), `"swap": "4G"`) {
		t.Errorf("vm.json does not record the swap size:\n%s", record)
	}
}

func TestCreate_WithoutSwapLeavesTheGuestWithoutASwapFile(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)

	code, _, stderr := cliRun(t, createHost(t), stateDir, createArgs(keyPath)...)
	if code != ExitOK {
		t.Fatalf("exit code = %d: %s", code, stderr)
	}
	vm := loadVM(t, stateDir, "agent-01")
	if vm.Resources.Swap != 0 {
		t.Errorf("recorded swap = %s, want none", vm.Resources.Swap)
	}
	userData, err := os.ReadFile(vm.Paths.UserData)
	if err != nil {
		t.Fatalf("reading the generated user-data: %v", err)
	}
	if strings.Contains(string(userData), "swap:") {
		t.Errorf("user-data asks for a swap file nobody requested:\n%s", userData)
	}
	record, err := os.ReadFile(filepath.Join(vm.Paths.Dir, state.VMRecordFile))
	if err != nil {
		t.Fatalf("reading vm.json: %v", err)
	}
	if strings.Contains(string(record), `"swap"`) {
		t.Errorf("vm.json records a swap the VM was not given:\n%s", record)
	}
}

func TestCreate_RejectsASwapThatFillsTheDisk(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)
	fake := createHost(t)

	code, _, stderr := cliRun(t, fake, stateDir,
		append(createArgs(keyPath), "--swap", "50G")...)
	if code != ExitUsage {
		t.Fatalf("exit code = %d, want %d for a swap file that fills the disk: %s", code, ExitUsage, stderr)
	}
	if !strings.Contains(stderr, "swap") {
		t.Errorf("the refusal should name swap:\n%s", stderr)
	}
	for _, argv := range fake.Argvs() {
		if strings.HasPrefix(argv, "virt-install ") {
			t.Errorf("nothing should have been defined: %v", argv)
		}
	}
}

func TestCreate_WithoutMaxMemoryRecordsNoCeiling(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)
	fake := createHost(t)

	code, _, stderr := cliRun(t, fake, stateDir, createArgs(keyPath)...)
	if code != ExitOK {
		t.Fatalf("exit code = %d: %s", code, stderr)
	}
	if vm := loadVM(t, stateDir, "agent-01"); vm.Resources.MaxMemory != 0 {
		t.Errorf("recorded maxMemory = %s, want none", vm.Resources.MaxMemory)
	}
	if strings.Contains(strings.Join(fake.Argvs(), "\n"), "--memdev") {
		t.Errorf("a VM without a ceiling must get no memory device:\n%s", fake)
	}
}

func TestCreate_DryRunPrintsThePlanAndChangesNothing(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)
	fake := createHost(t)

	code, stdout, stderr := cliRun(t, fake, stateDir, append([]string{"--dry-run"}, createArgs(keyPath)...)...)
	if code != ExitOK {
		t.Fatalf("exit code = %d: %s", code, stderr)
	}
	for _, want := range []string{"qemu-img create", "virt-install --connect", "user-data"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("the plan does not mention %q:\n%s", want, stdout)
		}
	}
	// NAT is the default. The plan must not tell the operator the guest will
	// appear on the LAN, and a create without a swap size must not name a
	// swap file.
	if strings.Contains(stdout, "mDNS") || strings.Contains(stdout, ".local") {
		t.Errorf("a NAT plan publishes mDNS:\n%s", stdout)
	}
	if strings.Contains(stdout, "/swapfile") {
		t.Errorf("a plan without a swap size names a swap file:\n%s", stdout)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "vms", "agent-01")); !os.IsNotExist(err) {
		t.Errorf("--dry-run created state: %v", err)
	}
	for _, argv := range fake.Argvs() {
		if strings.HasPrefix(argv, "virt-install --connect") || strings.HasPrefix(argv, "qemu-img create") {
			t.Errorf("--dry-run must not run a mutating command: %v", argv)
		}
	}
}

func TestCreate_WritesAGitConfigNamedAfterTheVM(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)

	code, _, stderr := cliRun(t, createHost(t), stateDir,
		append(createArgs(keyPath), "--git-domain", "Lab.Example")...)
	if code != ExitOK {
		t.Fatalf("exit code = %d: %s", code, stderr)
	}
	vm := loadVM(t, stateDir, "agent-01")
	userData, err := os.ReadFile(vm.Paths.UserData)
	if err != nil {
		t.Fatalf("reading the generated user-data: %v", err)
	}
	text := string(userData)
	for _, want := range []string{
		"path: /etc/gitconfig",
		"path: /etc/skel/.gitconfig",
		"path: /root/.gitconfig",
		"name = agent-01",
		"email = agent-01@lab.example",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("user-data is missing %q:\n%s", want, text)
		}
	}
}

func TestCreate_UsesLocalWhenNoGitDomainIsSet(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)

	code, _, stderr := cliRun(t, createHost(t), stateDir, createArgs(keyPath)...)
	if code != ExitOK {
		t.Fatalf("exit code = %d: %s", code, stderr)
	}
	vm := loadVM(t, stateDir, "agent-01")
	userData, err := os.ReadFile(vm.Paths.UserData)
	if err != nil {
		t.Fatalf("reading the generated user-data: %v", err)
	}
	if !strings.Contains(string(userData), "email = agent-01@local") {
		t.Errorf("user-data did not use the default domain:\n%s", userData)
	}
}

func TestCreate_RejectsAnInvalidGitDomain(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)
	fake := createHost(t)

	code, _, stderr := cliRun(t, fake, stateDir,
		append(createArgs(keyPath), "--git-domain", ".local")...)
	if code != ExitUsage {
		t.Fatalf("exit code = %d, want %d for a domain that starts with a dot: %s", code, ExitUsage, stderr)
	}
	if !strings.Contains(stderr, "git domain") {
		t.Errorf("the refusal should name the git domain:\n%s", stderr)
	}
	for _, argv := range fake.Argvs() {
		if strings.HasPrefix(argv, "virt-install ") {
			t.Errorf("nothing should have been defined: %v", argv)
		}
	}
}

func TestCreate_DryRunNamesTheGitConfig(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)
	fake := createHost(t)

	code, stdout, stderr := cliRun(t, fake, stateDir,
		append([]string{"--dry-run"}, createArgs(keyPath, "--git-domain", "example.com")...)...)
	if code != ExitOK {
		t.Fatalf("exit code = %d: %s", code, stderr)
	}
	const want = "write .gitconfig with user.name agent-01 and user.email agent-01@example.com"
	if !strings.Contains(stdout, want) {
		t.Errorf("the plan does not name the git identity:\n%s", stdout)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "vms", "agent-01")); !os.IsNotExist(err) {
		t.Errorf("--dry-run created state: %v", err)
	}
}

func TestCreate_DryRunNamesTheSwapFile(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)
	fake := createHost(t)

	code, stdout, stderr := cliRun(t, fake, stateDir,
		append([]string{"--dry-run"}, createArgs(keyPath, "--swap", "4G")...)...)
	if code != ExitOK {
		t.Fatalf("exit code = %d: %s", code, stderr)
	}
	const want = "create a 4G swap file at /swapfile on the root filesystem"
	if !strings.Contains(stdout, want) {
		t.Errorf("the plan does not name the swap file:\n%s", stdout)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "vms", "agent-01")); !os.IsNotExist(err) {
		t.Errorf("--dry-run created state: %v", err)
	}
	for _, argv := range fake.Argvs() {
		if strings.HasPrefix(argv, "virt-install --connect") || strings.HasPrefix(argv, "qemu-img create") {
			t.Errorf("--dry-run must not run a mutating command: %v", argv)
		}
	}
}

func TestCreate_DryRunNamesMDNSOnlyForABridge(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)
	fake := createHost(t)

	code, stdout, stderr := cliRun(t, fake, stateDir,
		append([]string{"--dry-run"}, createArgs(keyPath, "--network", "bridge", "--bridge", "br40")...)...)
	if code != ExitOK {
		t.Fatalf("exit code = %d: %s", code, stderr)
	}
	for _, want := range []string{"agent-01.local", "_ssh._tcp", "mDNS"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("the bridge plan does not mention %q:\n%s", want, stdout)
		}
	}
	if _, err := os.Stat(filepath.Join(stateDir, "vms", "agent-01")); !os.IsNotExist(err) {
		t.Errorf("--dry-run created state: %v", err)
	}
	for _, argv := range fake.Argvs() {
		if strings.HasPrefix(argv, "virt-install --connect") || strings.HasPrefix(argv, "qemu-img create") {
			t.Errorf("--dry-run must not run a mutating command: %v", argv)
		}
	}
}

func TestCreate_JSONOutputIsTheVMRecord(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)

	var stdout, stderr bytes.Buffer
	app := &App{Stdout: &stdout, Stderr: &stderr, Env: func(string) string { return "" }, Runner: createHost(t)}
	code := app.Main(context.Background(), append([]string{
		"--state-dir", stateDir,
		"--config", t.TempDir() + "/absent.toml",
		"--output", "json",
	}, createArgs(keyPath)...))
	if code != ExitOK {
		t.Fatalf("exit code = %d: %s", code, stderr.String())
	}

	var vm state.VM
	if err := json.Unmarshal(stdout.Bytes(), &vm); err != nil {
		t.Fatalf("stdout is not the VM record: %v\n%s", err, stdout.String())
	}
	if vm.Name != "agent-01" || vm.SchemaVersion == 0 {
		t.Errorf("record = %+v, want the stored vm.json", vm)
	}
}

// defaultIdentity writes a public key into a fake host account at the path
// `ssh` would pick an identity up from, and points HOME at it.
func defaultIdentity(t *testing.T, name, contents string) string {
	t.Helper()
	return hostAuthorizedKeysFile(t, filepath.Join(".ssh", name+".pub"), contents)
}

func TestCreate_AuthorizesTheDefaultIdentitiesWhenNoKeyIsNamed(t *testing.T) {
	stateDir, _ := createEnv(t)
	ed25519Path := defaultIdentity(t, "id_ed25519", publicKey)
	rsaKey := "ssh-rsa AAAAB3NzaC1yc2EAAAADAQABAAABgQDS8kRJ operator@laptop"
	rsaPath := defaultIdentity(t, "id_rsa", rsaKey+"\n")
	// A private key next to them must stay on the host.
	defaultIdentity(t, "id_ecdsa", "")

	code, _, stderr := cliRun(t, createHost(t), stateDir, "create", "agent-01")
	if code != ExitOK {
		t.Fatalf("exit code = %d: %s", code, stderr)
	}

	vm := loadVM(t, stateDir, "agent-01")
	userData, err := os.ReadFile(vm.Paths.UserData)
	if err != nil {
		t.Fatalf("reading the generated user-data: %v", err)
	}
	for _, want := range []string{strings.TrimSpace(publicKey), rsaKey} {
		if !strings.Contains(string(userData), want) {
			t.Errorf("%q was not authorized:\n%s", want, userData)
		}
	}
	// The identities are authorized in the documented order, and the empty
	// id_ecdsa.pub is not among them.
	if !slices.Equal(vm.Guest.SSHKeyPaths, []string{ed25519Path, rsaPath}) {
		t.Errorf("recorded key paths = %v, want %v", vm.Guest.SSHKeyPaths, []string{ed25519Path, rsaPath})
	}
}

func TestCreate_PrefersTheNamedKeyOverTheDefaultIdentities(t *testing.T) {
	stateDir, keyPath := createEnv(t)
	other := "ssh-rsa AAAAB3NzaC1yc2EAAAADAQABAAABgQDS8kRJ operator@laptop"
	defaultIdentity(t, "id_rsa", other+"\n")

	code, _, stderr := cliRun(t, createHost(t), stateDir, createArgs(keyPath)...)
	if code != ExitOK {
		t.Fatalf("exit code = %d: %s", code, stderr)
	}

	vm := loadVM(t, stateDir, "agent-01")
	userData, err := os.ReadFile(vm.Paths.UserData)
	if err != nil {
		t.Fatalf("reading the generated user-data: %v", err)
	}
	if strings.Contains(string(userData), other) {
		t.Errorf("--ssh-key must not be widened by the default identities:\n%s", userData)
	}
	if !slices.Equal(vm.Guest.SSHKeyPaths, []string{keyPath}) {
		t.Errorf("recorded key paths = %v, want %v", vm.Guest.SSHKeyPaths, []string{keyPath})
	}
}

func TestCreate_UpdatesTheGuestAfterItAcceptsSSH(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)
	fake := createHost(t)

	code, stdout, stderr := cliRun(t, fake, stateDir, createArgs(keyPath)...)
	if code != ExitOK {
		t.Fatalf("exit code = %d: %s\n%s", code, stderr, stdout)
	}

	guest := sshArgvs(fake)
	probeAt, updateAt := -1, -1
	for i, step := range guest {
		if step == "true" && probeAt < 0 {
			probeAt = i
		}
		if step == "sudo -n apt-get update" {
			updateAt = i
		}
	}
	if probeAt < 0 || updateAt < 0 || updateAt < probeAt {
		t.Fatalf("the update must follow the SSH readiness probe:\n%v", guest)
	}
	if !strings.Contains(stdout, "packages and tooling") {
		t.Errorf("the report does not say the guest was updated:\n%s", stdout)
	}
	for _, call := range fake.Calls() {
		if call.Name != "ssh" || !contains(call.Args, "apt-get") {
			continue
		}
		if !contains(call.Args, "BatchMode=yes") {
			t.Errorf("the update must not be able to sit on an ssh prompt: %v", call.Argv())
		}
	}
}

func TestCreate_NoUpdateLeavesTheGuestAsTheBaseImageShippedIt(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)
	fake := createHost(t)

	code, stdout, stderr := cliRun(t, fake, stateDir, createArgs(keyPath, "--no-update")...)
	if code != ExitOK {
		t.Fatalf("exit code = %d: %s", code, stderr)
	}
	for _, step := range sshArgvs(fake) {
		if strings.Contains(step, "apt-get") || strings.Contains(step, "mise") {
			t.Errorf("--no-update still updated the guest: %q", step)
		}
	}
	if strings.Contains(stdout, "packages and tooling") {
		t.Errorf("--no-update reported an update:\n%s", stdout)
	}
	if !strings.Contains(stderr, "as the base image shipped them") {
		t.Errorf("create did not say it was leaving the image alone:\n%s", stderr)
	}
}

func TestCreate_AnUpdateFailureLeavesTheVMAndSkipsGitHub(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)
	fake := withGitHub(createHost(t), "119548016")
	previous := fake.MatchFunc
	fake.MatchFunc = func(c hostexec.Command) (hostexec.FakeResponse, bool) {
		if c.Name == "ssh" && contains(c.Args, "apt-get") && contains(c.Args, "update") {
			return hostexec.FakeResponse{ExitCode: 100, Stderr: "Could not resolve 'archive.ubuntu.com'\n"}, true
		}
		if previous != nil {
			return previous(c)
		}
		return hostexec.FakeResponse{}, false
	}

	code, _, stderr := cliRun(t, fake, stateDir, createArgs(keyPath, "--github-ssh-key")...)
	if code != ExitFailure {
		t.Fatalf("exit code = %d, want %d\n%s", code, ExitFailure, stderr)
	}
	if !strings.Contains(stderr, "archive.ubuntu.com") || !strings.Contains(stderr, "still there") {
		t.Errorf("the failure should name the guest's diagnosis and that the VM remains:\n%s", stderr)
	}
	if !strings.Contains(stderr, "agent-vm update agent-01") || !strings.Contains(stderr, "GitHub SSH key registration did not run") {
		t.Errorf("the failure should say how to retry and what did not run:\n%s", stderr)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "vms", "agent-01", "vm.json")); err != nil {
		t.Errorf("the VM record was not kept: %v", err)
	}
	for _, argv := range fake.Argvs() {
		if strings.Contains(argv, "undefine") {
			t.Errorf("a failed update must not undefine the VM: %s", argv)
		}
		if strings.Contains(argv, "user/keys") {
			t.Errorf("GitHub key registration ran after the update failed: %s", argv)
		}
		if strings.Contains(argv, "dist-upgrade") {
			t.Errorf("a failed refresh must not be followed by an upgrade: %s", argv)
		}
	}
}

func TestCreate_DryRunListsTheUpdateAndNoUpdateOmitsIt(t *testing.T) {
	t.Parallel()
	stateDir, keyPath := createEnv(t)

	code, stdout, stderr := cliRun(t, createHost(t), stateDir, append([]string{"--dry-run"}, createArgs(keyPath)...)...)
	if code != ExitOK {
		t.Fatalf("exit code = %d: %s", code, stderr)
	}
	if !strings.Contains(stdout, "apt-get update") || !strings.Contains(stdout, "agent-vm update") {
		t.Errorf("the plan does not include the guest update:\n%s", stdout)
	}

	code, stdout, stderr = cliRun(t, createHost(t), stateDir, append([]string{"--dry-run"}, createArgs(keyPath, "--no-update")...)...)
	if code != ExitOK {
		t.Fatalf("exit code = %d: %s", code, stderr)
	}
	if strings.Contains(stdout, "apt-get") {
		t.Errorf("--no-update still plans an update:\n%s", stdout)
	}
}

func TestCreate_ReportsWhenNoKeyIsNamedAndNoneExist(t *testing.T) {
	stateDir, _ := createEnv(t)
	t.Setenv("HOME", t.TempDir())
	fake := createHost(t)

	code, _, stderr := cliRun(t, fake, stateDir, "create", "agent-01")
	if code != ExitUsage {
		t.Fatalf("exit code = %d, want %d: %s", code, ExitUsage, stderr)
	}
	if !strings.Contains(stderr, "--ssh-key") || !strings.Contains(stderr, "id_ed25519.pub") {
		t.Errorf("stderr does not say what to do or which files were looked for:\n%s", stderr)
	}
	if len(fake.Calls()) != 0 {
		t.Errorf("a keyless create must be refused before any tool runs:\n%s", fake)
	}
}
