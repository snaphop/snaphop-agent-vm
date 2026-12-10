package distro

import (
	"reflect"
	"strings"
	"testing"
)

func TestParseRef_AppliesTheFamilyDefaultTag(t *testing.T) {
	t.Parallel()
	// These pairings are ADR-0006's decision table; changing one changes what
	// `agent-vm create --distro fedora` boots.
	tests := []struct {
		in        string
		want      string
		sourceRef string
	}{
		{"ubuntu", "ubuntu:26.04", "docker.io/library/ubuntu:26.04"},
		{"fedora", "fedora:44", "registry.fedoraproject.org/fedora:44"},
		{"arch", "arch:base-20260927.0.600689", "docker.io/library/archlinux:base-20260927.0.600689"},
		{"ubuntu:24.04", "ubuntu:24.04", "docker.io/library/ubuntu:24.04"},
		{"ubuntu:22.04", "ubuntu:22.04", "docker.io/library/ubuntu:22.04"},
		{"fedora:43", "fedora:43", "registry.fedoraproject.org/fedora:43"},
		{"arch:base", "arch:base", "docker.io/library/archlinux:base"},
	}
	for _, tt := range tests {
		ref, err := ParseRef(tt.in)
		if err != nil {
			t.Errorf("ParseRef(%q): %v", tt.in, err)
			continue
		}
		if ref.String() != tt.want {
			t.Errorf("ParseRef(%q) = %s, want %s", tt.in, ref, tt.want)
		}
		if ref.SourceRef() != tt.sourceRef {
			t.Errorf("ParseRef(%q).SourceRef() = %s, want %s", tt.in, ref.SourceRef(), tt.sourceRef)
		}
	}
}

func TestParseRef_RejectsAnUnsupportedFamilyAndSaysWhatIsSupported(t *testing.T) {
	t.Parallel()
	_, err := ParseRef("alpine")
	if err == nil {
		t.Fatal("ParseRef accepted an unsupported distro")
	}
	for _, want := range []string{"ubuntu", "fedora", "arch", "ADR"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}

func TestParseRef_RejectsTagsThatWouldEscapeTheStateDirectory(t *testing.T) {
	t.Parallel()
	// A tag becomes a path segment under images/<distro>/<tag>/.
	for _, in := range []string{
		"ubuntu:../../etc",
		"ubuntu:",
		"ubuntu:with spaces",
		"ubuntu:/absolute",
		"ubuntu:" + strings.Repeat("x", 65),
	} {
		if ref, err := ParseRef(in); err == nil {
			t.Errorf("ParseRef(%q) = %s, want an error", in, ref)
		}
	}
}

func TestSupportedTags_AreTheMaintainedReleases(t *testing.T) {
	t.Parallel()
	// Host setup accepts these same releases (ADR-0018). The default tag is
	// one of them. Arch tags are container images of the rolling release.
	want := map[string]string{
		"ubuntu": "26.04,24.04",
		"fedora": "44,43",
		"arch":   "base-20260927.0.600689,base",
	}
	for _, name := range Names() {
		d, ok := Lookup(name)
		if !ok {
			t.Fatalf("Names() returned %q, which Lookup does not know", name)
		}
		if strings.Join(d.SupportedTags, ",") != want[name] {
			t.Errorf("%s supported tags = %v, want %s", name, d.SupportedTags, want[name])
		}
		found := false
		for _, tag := range d.SupportedTags {
			if tag == d.DefaultTag {
				found = true
			}
		}
		if !found {
			t.Errorf("%s default tag %s is not a supported tag", name, d.DefaultTag)
		}
	}
}

func TestDefault_IsUbuntu(t *testing.T) {
	t.Parallel()
	if Default.Name != "ubuntu" {
		t.Errorf("Default = %s, want ubuntu (docs/cli.md and ADR-0006)", Default.Name)
	}
}

func TestNames_ListsEverySupportedFamilyInAStableOrder(t *testing.T) {
	t.Parallel()
	got := strings.Join(Names(), ",")
	if got != "arch,fedora,ubuntu" {
		t.Errorf("Names() = %s, want arch,fedora,ubuntu", got)
	}
}

func TestToolingUpdate_UpgradesBothAccountsMiseInstallations(t *testing.T) {
	t.Parallel()
	steps := ToolingUpdate("agent")

	var perUser []string
	for _, step := range steps {
		if !step.Root {
			perUser = append(perUser, strings.Join(step.Argv, " "))
			if !strings.Contains(step.Name, "agent") {
				t.Errorf("the step name should say whose tools it changes: %q", step.Name)
			}
		}
	}
	want := []string{
		"env " + miseMinimumReleaseAge + " mise unuse --global --yes " + npmGrokPackage,
		"env " + miseMinimumReleaseAge + " mise use --global --yes grok",
		"env " + miseMinimumReleaseAge + " mise upgrade --yes",
	}
	if !reflect.DeepEqual(perUser, want) {
		t.Errorf("unelevated steps = %q, want %q", perUser, want)
	}
}

// TestToolingUpdate_InstallsGrokFromTheUnifiedFeed covers an image that
// recorded npm:@xai-official/grok. Upgrade would keep moving that package, so
// each account drops it and requests mise's grok tool after mise itself is
// current and, for the guest user, after the selector links are handed over.
func TestToolingUpdate_InstallsGrokFromTheUnifiedFeed(t *testing.T) {
	t.Parallel()
	steps := ToolingUpdate("agent")
	index := map[string]int{}
	for i, step := range steps {
		index[strings.Join(step.Argv, " ")] = i
		if !strings.Contains(strings.Join(step.Argv, " "), "grok") {
			continue
		}
		if step.Requires != "mise" {
			t.Errorf("%q runs in a guest with no mise; Requires = %q", step.Name, step.Requires)
		}
	}
	at := func(argv string) int {
		t.Helper()
		i, ok := index[argv]
		if !ok {
			t.Fatalf("update has no step %q", argv)
		}
		return i
	}
	rootEnv := "env HOME=/root TMPDIR=" + rootMiseTmpDir + " " + miseMinimumReleaseAge
	userEnv := "env " + miseMinimumReleaseAge
	self := at(rootEnv + " mise self-update --yes")
	rootUnuse := at(rootEnv + " mise unuse --global --yes " + npmGrokPackage)
	rootUse := at(rootEnv + " mise use --global --yes grok")
	rootUpgrade := at(rootEnv + " mise upgrade --yes")
	userUnuse := at(userEnv + " mise unuse --global --yes " + npmGrokPackage)
	userUse := at(userEnv + " mise use --global --yes grok")
	userUpgrade := at(userEnv + " mise upgrade --yes")
	handoff := -1
	for i, step := range steps {
		if strings.HasPrefix(strings.Join(step.Argv, " "), "find "+miseStore+"/installs ") {
			handoff = i
		}
	}
	order := []int{self, rootUnuse, rootUse, rootUpgrade, handoff, userUnuse, userUse, userUpgrade}
	for i := 1; i < len(order); i++ {
		if order[i-1] < 0 || order[i] < 0 || order[i-1] > order[i] {
			t.Fatalf("grok switch order = %v, want self-update, root unuse, root use, root upgrade, handoff, user unuse, user use, user upgrade", order)
		}
	}

	for _, step := range ToolingUpdate("root") {
		joined := strings.Join(step.Argv, " ")
		if strings.Contains(joined, "grok") && !step.Root {
			t.Errorf("a root guest has a separate grok step: %+v", step)
		}
	}
}

// TestToolingUpdate_LetsTheGuestUserReplaceRuntimeSymlinks covers mise
// 2026.10.3 exiting the guest user's upgrade with "Operation not permitted"
// while it rebuilds selector symlinks. Root's upgrade runs first and owns
// the links it rewrites. The shared store is sticky, so the guest user cannot
// unlink them. The hand-off is root, names that user, and stays on the
// symlinks: a deeper find would walk into the version directories, and chown
// without -h would change the install the link points at.
func TestToolingUpdate_LetsTheGuestUserReplaceRuntimeSymlinks(t *testing.T) {
	t.Parallel()
	steps := ToolingUpdate("agent")
	rootUpgradeAt, handoffAt, userUpgradeAt := -1, -1, -1
	for i, step := range steps {
		joined := strings.Join(step.Argv, " ")
		switch {
		case strings.Contains(joined, "HOME=/root") && strings.Contains(joined, "mise upgrade"):
			rootUpgradeAt = i
		case strings.HasPrefix(joined, "find "+miseStore+"/installs "):
			handoffAt = i
			if !step.Root {
				t.Errorf("only root can give the links away: %+v", step)
			}
			if step.Requires != "mise" {
				t.Errorf("a guest without mise has no store to hand over; Requires = %q", step.Requires)
			}
			for _, want := range []string{"-mindepth", "2", "-maxdepth", "2", "-type", "l", "-exec", "chown", "-h", "agent", "{}", "+"} {
				if !containsArg(step.Argv, want) {
					t.Errorf("handoff argv missing %q: %v", want, step.Argv)
				}
			}
			if containsArg(step.Argv, "-R") || containsArg(step.Argv, miseStore+"/shims") {
				t.Errorf("handoff reaches past the selector symlinks: %v", step.Argv)
			}
		case !step.Root && strings.Contains(joined, "mise upgrade"):
			userUpgradeAt = i
		}
	}
	if rootUpgradeAt < 0 || handoffAt < 0 || userUpgradeAt < 0 {
		t.Fatalf("root upgrade %d, handoff %d, guest upgrade %d", rootUpgradeAt, handoffAt, userUpgradeAt)
	}
	if rootUpgradeAt > handoffAt || handoffAt > userUpgradeAt {
		t.Errorf("order is root upgrade %d, handoff %d, guest upgrade %d; root recreates the links, so the handoff has to follow it", rootUpgradeAt, handoffAt, userUpgradeAt)
	}

	for _, step := range ToolingUpdate("root") {
		if strings.HasPrefix(strings.Join(step.Argv, " "), "find ") {
			t.Errorf("a root guest already owns the links: %+v", step)
		}
	}
	other := ToolingUpdate("devops")
	sawDevops := false
	for _, step := range other {
		if containsArg(step.Argv, "devops") && containsArg(step.Argv, "chown") {
			sawDevops = true
		}
	}
	if !sawDevops {
		t.Error("the handoff names a fixed account rather than the guest user")
	}
}

func TestToolingUpdate_DoesNotUpgradeRootsMiseTwiceForARootGuest(t *testing.T) {
	t.Parallel()
	steps := ToolingUpdate("root")
	upgrades := 0
	for _, step := range steps {
		if strings.Join(step.Argv, " ") == "env HOME=/root TMPDIR="+rootMiseTmpDir+" "+miseMinimumReleaseAge+" mise upgrade --yes" {
			upgrades++
		}
		if !step.Root {
			t.Errorf("a guest whose user is root has no separate per-user installation: %+v", step)
		}
	}
	if upgrades != 1 {
		t.Errorf("root's mise tools were upgraded %d times, want 1", upgrades)
	}
}

func TestToolingUpdate_SkipsWhatAGuestDoesNotHave(t *testing.T) {
	t.Parallel()
	for _, step := range ToolingUpdate("agent") {
		if step.Requires == "" {
			t.Errorf("%q would fail an update in a guest built from an image without it", step.Name)
		}
	}
}

// TestToolingUpdate_HandsARunnersRustToolchainBackToItsJobAccount covers a
// runner guest (ADR-0022): root's rustup update leaves what it replaced owned
// by root, and a workflow step running rustup as github-runner then fails.
func TestToolingUpdate_HandsARunnersRustToolchainBackToItsJobAccount(t *testing.T) {
	t.Parallel()
	steps := ToolingUpdate("agent")
	update, handBack := -1, -1
	for i, step := range steps {
		if containsArg(step.Argv, "rustup") && containsArg(step.Argv, "update") {
			update = i
		}
		if step.Argv[0] == "chown" && containsArg(step.Argv, "/usr/local/rustup") {
			handBack = i
			want := []string{"chown", "-R", "github-runner:github-runner", "--", "/usr/local/rustup"}
			if !reflect.DeepEqual(step.Argv, want) {
				t.Errorf("hand-back argv = %q, want %q", step.Argv, want)
			}
			if !step.Root {
				t.Error("the hand-back chown does not run as root")
			}
			if step.Requires != "agent-vm-github-runner" {
				t.Errorf("hand-back Requires = %q, want agent-vm-github-runner so only runner guests run it", step.Requires)
			}
		}
	}
	if update < 0 || handBack < 0 {
		t.Fatalf("rustup update at %d, hand-back at %d; want both", update, handBack)
	}
	if handBack < update {
		t.Error("the Rust toolchain is handed back before rustup update rewrites it")
	}
}

// TestToolingUpdate_KeepsARunnersGoCurrent covers a runner guest (ADR-0023):
// it has no mise, so the installer the image keeps is what moves Go to the
// newest stable release, and only a guest that has that installer runs it.
func TestToolingUpdate_KeepsARunnersGoCurrent(t *testing.T) {
	t.Parallel()
	found := 0
	for _, step := range ToolingUpdate("agent") {
		if !containsArg(step.Argv, "agent-vm-runner-go") {
			continue
		}
		found++
		if want := []string{"agent-vm-runner-go"}; !reflect.DeepEqual(step.Argv, want) {
			t.Errorf("Go update argv = %q, want %q", step.Argv, want)
		}
		if !step.Root {
			t.Error("the Go update does not run as root; /usr/local/go is root-owned")
		}
		if step.Requires != "agent-vm-runner-go" {
			t.Errorf("Go update Requires = %q, want agent-vm-runner-go so only runner guests run it", step.Requires)
		}
	}
	if found != 1 {
		t.Errorf("the runner's Go installer runs %d times in an update, want 1", found)
	}
}

// TestToolingUpdate_KeepsRootOutOfTheGuestUsersMiseLockDirectory covers the
// ordering hazard in an update: root's mise runs first, and mise's npm backend
// locks each install under $TMPDIR/fslock -- a directory owned by whoever
// created it, at mode 0755. Left at the default /tmp, root's steps create it
// and the guest user's `mise upgrade` after them fails with "failed to acquire
// project lock: Permission denied" before installing anything.
func TestToolingUpdate_KeepsRootOutOfTheGuestUsersMiseLockDirectory(t *testing.T) {
	t.Parallel()
	sawMise := false
	for _, step := range ToolingUpdate("agent") {
		// The mkdir that creates the directory is a mise prerequisite, not a
		// mise invocation, and it does not itself consult TMPDIR.
		if step.Requires != "mise" || !step.Root || !containsArg(step.Argv, "mise") {
			continue
		}
		sawMise = true
		if !containsArg(step.Argv, "TMPDIR="+rootMiseTmpDir) {
			t.Errorf("%q runs mise as root with the default TMPDIR: %v", step.Name, step.Argv)
		}
	}
	if !sawMise {
		t.Fatal("root's mise steps disappeared")
	}
	if strings.HasPrefix(rootMiseTmpDir, "/tmp/") || rootMiseTmpDir == "/tmp" {
		t.Errorf("rootMiseTmpDir = %q, which is the shared directory the guest user's mise locks in", rootMiseTmpDir)
	}
}

// TestToolingUpdate_CreatesTheMiseTmpDirBeforeSelfUpdate covers mise
// self-update failing with "No such file or directory" at
// $TMPDIR/.tmpXXXXXX. The self_update crate creates that tempfile directly in
// $TMPDIR and does not create the directory, and a guest has no
// /root/.cache/mise-tmp until an update makes one.
func TestToolingUpdate_CreatesTheMiseTmpDirBeforeSelfUpdate(t *testing.T) {
	t.Parallel()
	steps := ToolingUpdate("agent")
	mkdirAt, selfUpdateAt := -1, -1
	for i, step := range steps {
		joined := strings.Join(step.Argv, " ")
		if joined == "mkdir -p -- "+rootMiseTmpDir {
			mkdirAt = i
			if !step.Root {
				t.Errorf("creating %s has to run as root, which is the only account that can write under /root", rootMiseTmpDir)
			}
			if step.Requires != "mise" {
				t.Errorf("the directory is only needed in a guest that has mise; Requires = %q", step.Requires)
			}
		}
		if strings.Contains(joined, "mise self-update") {
			selfUpdateAt = i
		}
	}
	if mkdirAt < 0 {
		t.Fatalf("root's TMPDIR %s is never created", rootMiseTmpDir)
	}
	if selfUpdateAt < 0 {
		t.Fatal("no mise self-update step")
	}
	if mkdirAt > selfUpdateAt {
		t.Errorf("mkdir at step %d runs after mise self-update at step %d", mkdirAt, selfUpdateAt)
	}
}

// TestToolingUpdate_CorrectsABareMiseReleaseAge covers an image that wrote
// MISE_MINIMUM_RELEASE_AGE=0. mise 2026.10.2 rejects that while choosing a
// self-update, and sshd applies the file to later sessions, so the line has
// to be 0s before mise runs. The expression is anchored: a second update must
// not turn 0s into 0ss. touch runs first because sed refuses a missing file.
func TestToolingUpdate_CorrectsABareMiseReleaseAge(t *testing.T) {
	t.Parallel()
	steps := ToolingUpdate("agent")
	touchAt, sedAt, selfUpdateAt := -1, -1, -1
	for i, step := range steps {
		joined := strings.Join(step.Argv, " ")
		switch {
		case joined == "touch -- "+miseReleaseAgeFile:
			touchAt = i
		case strings.HasPrefix(joined, "sed "):
			sedAt = i
		case strings.Contains(joined, "mise self-update"):
			selfUpdateAt = i
		default:
			continue
		}
		if !step.Root {
			t.Errorf("%q edits a root-owned file as the guest user: %v", step.Name, step.Argv)
		}
		if step.Requires != "mise" {
			t.Errorf("%q runs in a guest with no mise; Requires = %q", step.Name, step.Requires)
		}
	}
	if touchAt < 0 || sedAt < 0 || selfUpdateAt < 0 {
		t.Fatalf("release-age correction or self-update is missing: touch=%d sed=%d self-update=%d", touchAt, sedAt, selfUpdateAt)
	}
	if touchAt > sedAt || sedAt > selfUpdateAt {
		t.Errorf("correction order is touch %d, sed %d, self-update %d", touchAt, sedAt, selfUpdateAt)
	}
	script := steps[sedAt].Argv[3]
	if script != "s/^"+bareMiseReleaseAgeLine+"$/"+miseMinimumReleaseAge+"/" {
		t.Errorf("sed script = %q, which would miss a bare 0 or rewrite 0s on the next update", script)
	}
}

// TestToolingUpdate_DoesNotHoldBackMiseReleases covers mise's default of
// skipping a release for 24 hours after it is published. Every mise step has
// to set the cutoff to zero, including the guest user's: sudo is not the only
// way to lose /etc/environment, and a guest built before that line existed
// has none.
func TestToolingUpdate_DoesNotHoldBackMiseReleases(t *testing.T) {
	t.Parallel()
	sawMise := false
	for _, step := range ToolingUpdate("agent") {
		if !containsArg(step.Argv, "mise") {
			continue
		}
		sawMise = true
		if !containsArg(step.Argv, miseMinimumReleaseAge) {
			t.Errorf("%q lets mise skip releases from the last 24 hours: %v", step.Name, step.Argv)
		}
	}
	if !sawMise {
		t.Fatal("the mise steps disappeared")
	}
}

func containsArg(argv []string, want string) bool {
	for _, arg := range argv {
		if arg == want {
			return true
		}
	}
	return false
}

func TestParseRef_ReadsTheVariantsOfAFamily(t *testing.T) {
	t.Parallel()
	// A variant is the same family and the same source image, built from that
	// family's variant recipe and cached under its own name.
	tests := []struct {
		in            string
		variant       Variant
		want          string
		imageName     string
		containerfile string
		sourceRef     string
	}{
		{"ubuntu-slim", Slim, "ubuntu-slim:26.04", "ubuntu-slim", "ubuntu-slim.Containerfile", "docker.io/library/ubuntu:26.04"},
		{"fedora-slim", Slim, "fedora-slim:44", "fedora-slim", "fedora-slim.Containerfile", "registry.fedoraproject.org/fedora:44"},
		{"fedora-slim:41", Slim, "fedora-slim:41", "fedora-slim", "fedora-slim.Containerfile", "registry.fedoraproject.org/fedora:41"},
		{"arch-slim", Slim, "arch-slim:base-20260927.0.600689", "arch-slim", "arch-slim.Containerfile", "docker.io/library/archlinux:base-20260927.0.600689"},
		{"ubuntu-nix", Nix, "ubuntu-nix:26.04", "ubuntu-nix", "ubuntu-nix.Containerfile", "docker.io/library/ubuntu:26.04"},
		{"fedora-nix", Nix, "fedora-nix:44", "fedora-nix", "fedora-nix.Containerfile", "registry.fedoraproject.org/fedora:44"},
		{"fedora-nix:41", Nix, "fedora-nix:41", "fedora-nix", "fedora-nix.Containerfile", "registry.fedoraproject.org/fedora:41"},
		{"arch-nix", Nix, "arch-nix:base-20260927.0.600689", "arch-nix", "arch-nix.Containerfile", "docker.io/library/archlinux:base-20260927.0.600689"},
		{"ubuntu-runner", Runner, "ubuntu-runner:26.04", "ubuntu-runner", "ubuntu-runner.Containerfile", "docker.io/library/ubuntu:26.04"},
		{"ubuntu-runner:24.04", Runner, "ubuntu-runner:24.04", "ubuntu-runner", "ubuntu-runner.Containerfile", "docker.io/library/ubuntu:24.04"},
		{"fedora-runner", Runner, "fedora-runner:44", "fedora-runner", "fedora-runner.Containerfile", "registry.fedoraproject.org/fedora:44"},
		{"fedora-runner:43", Runner, "fedora-runner:43", "fedora-runner", "fedora-runner.Containerfile", "registry.fedoraproject.org/fedora:43"},
		{"fedora-runner:41", Runner, "fedora-runner:41", "fedora-runner", "fedora-runner.Containerfile", "registry.fedoraproject.org/fedora:41"},
		{"arch-runner", Runner, "arch-runner:base-20260927.0.600689", "arch-runner", "arch-runner.Containerfile", "docker.io/library/archlinux:base-20260927.0.600689"},
		{"arch-runner:base", Runner, "arch-runner:base", "arch-runner", "arch-runner.Containerfile", "docker.io/library/archlinux:base"},
	}
	for _, tt := range tests {
		ref, err := ParseRef(tt.in)
		if err != nil {
			t.Errorf("ParseRef(%q): %v", tt.in, err)
			continue
		}
		if ref.Variant != tt.variant {
			t.Errorf("ParseRef(%q).Variant = %q, want %q", tt.in, ref.Variant, tt.variant)
		}
		if ref.String() != tt.want {
			t.Errorf("ParseRef(%q) = %s, want %s", tt.in, ref, tt.want)
		}
		if ref.ImageName() != tt.imageName {
			t.Errorf("ParseRef(%q).ImageName() = %s, want %s", tt.in, ref.ImageName(), tt.imageName)
		}
		if ref.Containerfile() != tt.containerfile {
			t.Errorf("ParseRef(%q).Containerfile() = %s, want %s", tt.in, ref.Containerfile(), tt.containerfile)
		}
		// A variant is a different recipe, not a different source: the image
		// it is built from is the family's.
		if ref.SourceRef() != tt.sourceRef {
			t.Errorf("ParseRef(%q).SourceRef() = %s, want %s", tt.in, ref.SourceRef(), tt.sourceRef)
		}
	}
}

func TestParseRef_KeepsAFamilyAndItsVariantsApart(t *testing.T) {
	t.Parallel()
	// Every variant of a family shares the family but never a cache directory
	// or a recipe: all four may be cached at once, and rebuilding one must not
	// touch the others.
	names, recipes := map[string]string{}, map[string]string{}
	for _, name := range []string{"ubuntu", "ubuntu-slim", "ubuntu-nix", "ubuntu-runner"} {
		ref, err := ParseRef(name)
		if err != nil {
			t.Fatalf("ParseRef(%s): %v", name, err)
		}
		if other, seen := names[ref.ImageName()]; seen {
			t.Errorf("%s and %s share the image name %q", other, name, ref.ImageName())
		}
		if other, seen := recipes[ref.Containerfile()]; seen {
			t.Errorf("%s and %s share the recipe %q", other, name, ref.Containerfile())
		}
		names[ref.ImageName()], recipes[ref.Containerfile()] = name, name
	}

	full, err := ParseRef("ubuntu")
	if err != nil {
		t.Fatalf("ParseRef(ubuntu): %v", err)
	}
	if full.Variant != Full {
		t.Errorf("ParseRef(ubuntu).Variant = %q, want the full recipe", full.Variant)
	}
}

func TestLookupImage_ReadsBackTheNameARecordCarries(t *testing.T) {
	t.Parallel()
	// vm.json and manifest.json record only the image name, and `agent-vm
	// update` has to find the family from it again.
	for _, tt := range []struct {
		name    string
		family  string
		variant Variant
	}{
		{"ubuntu", "ubuntu", Full},
		{"ubuntu-slim", "ubuntu", Slim},
		{"fedora-slim", "fedora", Slim},
		{"ubuntu-nix", "ubuntu", Nix},
		{"arch-nix", "arch", Nix},
		{"ubuntu-runner", "ubuntu", Runner},
		{"fedora-runner", "fedora", Runner},
		{"arch-runner", "arch", Runner},
	} {
		d, variant, ok := LookupImage(tt.name)
		if !ok {
			t.Errorf("LookupImage(%q) found nothing", tt.name)
			continue
		}
		if d.Name != tt.family || variant != tt.variant {
			t.Errorf("LookupImage(%q) = %s variant=%q, want %s variant=%q", tt.name, d.Name, variant, tt.family, tt.variant)
		}
	}
	for _, name := range []string{"alpine-slim", "slim", "-slim", "ubuntu-slim-slim", "nix", "-nix", "alpine-nix", "ubuntu-nix-nix", "-runner", "runner", "ubuntu-runner-runner"} {
		if d, _, ok := LookupImage(name); ok {
			t.Errorf("LookupImage(%q) = %s, want no match", name, d.Name)
		}
	}
}

func TestImageNames_ListEveryBuildableImage(t *testing.T) {
	t.Parallel()
	got := strings.Join(ImageNames(), " ")
	want := "arch arch-slim arch-nix arch-runner fedora fedora-slim fedora-nix fedora-runner ubuntu ubuntu-slim ubuntu-nix ubuntu-runner"
	if got != want {
		t.Errorf("ImageNames() = %q, want %q", got, want)
	}
}
