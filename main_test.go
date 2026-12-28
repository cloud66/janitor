package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/cloud66/janitor/core"
)

// captureOutput swaps the package-level out sink for a bytes.Buffer, runs fn,
// restores the original sink via t.Cleanup, and returns the captured output.
func captureOutput(t *testing.T, fn func()) string {
	t.Helper()
	// save previous sink so we can restore it after the test
	prev := out
	buf := &bytes.Buffer{}
	out = buf
	t.Cleanup(func() {
		out = prev
	})
	fn()
	return buf.String()
}

// withFlags sets the global test-affecting flags and registers a t.Cleanup
// to restore their prior values. Use this instead of mutating flagMock /
// flagMaxAgeNormal / flagMaxAgeLong directly so tests don't leak state
// across runs (especially with -shuffle=on).
func withFlags(t *testing.T, mock bool, normal, long float64) {
	t.Helper()
	// capture previous values
	prevMock := flagMock
	prevNormal := flagMaxAgeNormal
	prevLong := flagMaxAgeLong
	// apply new values
	flagMock = mock
	flagMaxAgeNormal = normal
	flagMaxAgeLong = long
	// restore on test end
	t.Cleanup(func() {
		flagMock = prevMock
		flagMaxAgeNormal = prevNormal
		flagMaxAgeLong = prevLong
	})
}

// --- requireYesGate tests (round-3 C9) ---

func TestRequireYesGate(t *testing.T) {
	t.Parallel()
	tests := []struct {
		desc       string
		mock, yes  bool
		wantRefuse bool
	}{
		{"mock=true,  yes=false → allow (dry-run)", true, false, false},
		{"mock=true,  yes=true  → allow (dry-run)", true, true, false},
		{"mock=false, yes=true  → allow (live opt-in)", false, true, false},
		{"mock=false, yes=false → REFUSE (the safety case)", false, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			t.Parallel()
			msg := requireYesGate(tt.mock, tt.yes)
			refused := msg != ""
			if refused != tt.wantRefuse {
				t.Errorf("requireYesGate(mock=%v,yes=%v): refused=%v want=%v (msg=%q)", tt.mock, tt.yes, refused, tt.wantRefuse, msg)
			}
			if refused && !strings.Contains(msg, "--yes") {
				t.Errorf("refusal message must mention --yes flag, got %q", msg)
			}
		})
	}
}

// --- credential flag tests ---

// credentialCases is written out rather than derived from credentialFlags, so
// that a flag paired with another cloud's variable fails.
var credentialCases = []struct {
	name  string
	env   string
	value *string
}{
	{"do-pat", "JANITOR_DO_PAT", &flagDOPat},
	{"aws-access-key-id", "JANITOR_AWS_ACCESS_KEY_ID", &flagAWSAccessKeyID},
	{"aws-secret-access-key", "JANITOR_AWS_SECRET_ACCESS_KEY", &flagAWSSecretAccessKey},
	{"vultr-pat", "JANITOR_VULTR_PAT", &flagVultrPat},
	{"hetzner-pat", "JANITOR_HETZNER_PAT", &flagHetznerPat},
	// not a secret, but a key pasted here by mistake must not be printed either
	{"gcp-project", "JANITOR_GCP_PROJECT", &flagGCPProject},
}

// parseCredentials sets every credential variable to "env-<flag name>", parses
// args like main() does, and returns the parse error and the usage text.
func parseCredentials(t *testing.T, args ...string) (string, error) {
	t.Helper()
	for _, tt := range credentialCases {
		value, prev := tt.value, *tt.value
		t.Cleanup(func() { *value = prev })
		t.Setenv(tt.env, "env-"+tt.name)
	}
	usage := &bytes.Buffer{}
	fs := flag.NewFlagSet("janitor", flag.ContinueOnError)
	fs.SetOutput(usage)
	registerCredentialFlags(fs)
	err := fs.Parse(args)
	return usage.String(), err
}

func TestCredentialFlags_UsageHidesSecrets(t *testing.T) {
	for _, arg := range []string{"--actoin=delete", "--help"} {
		t.Run(arg, func(t *testing.T) {
			usage, err := parseCredentials(t, arg)
			if err == nil {
				t.Fatalf("%s must stop parsing and print the usage text", arg)
			}
			checkCredentialUsage(t, usage)
		})
	}
}

// checkCredentialUsage wants every credential flag and its variable named, without the variable's value.
func checkCredentialUsage(t *testing.T, usage string) {
	t.Helper()
	for _, tt := range credentialCases {
		if strings.Contains(usage, "env-"+tt.name) {
			t.Errorf("usage text prints the value of %s", tt.env)
		}
		if !strings.Contains(usage, "-"+tt.name+" string") || !strings.Contains(usage, tt.env) {
			t.Errorf("usage text must name --%s and %s", tt.name, tt.env)
		}
	}
	if t.Failed() {
		t.Logf("usage text:\n%s", usage)
	}
}

// runMain runs main itself in a child process, because it exits, and returns its output and exit code.
func runMain(t *testing.T, env []string, args ...string) (string, int) {
	t.Helper()
	const childMarker = "JANITOR_TEST_RUN_MAIN"
	if os.Getenv(childMarker) != "" {
		os.Args = append([]string{"janitor"}, strings.Split(os.Getenv(childMarker), "\n")...)
		flag.CommandLine = flag.NewFlagSet(os.Args[0], flag.ExitOnError)
		main()
		os.Exit(0)
	}
	child := exec.Command(os.Args[0], "-test.run=^"+strings.Split(t.Name(), "/")[0]+"$")
	// a bare environment, so that no real credential of this machine can reach a live run
	child.Env = append([]string{childMarker + "=" + strings.Join(args, "\n")}, env...)
	output, err := child.CombinedOutput()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatalf("run main: %v", err)
	}
	return string(output), child.ProcessState.ExitCode()
}

// the other tests only call registerCredentialFlags. --help stops main before any action.
func TestCredentialFlags_RegisteredByMain(t *testing.T) {
	// has no flag on purpose, so it is not in credentialCases
	const gcpKey = "env-gcp-credentials"
	env := []string{"JANITOR_GCP_CREDENTIALS=" + gcpKey}
	for _, tt := range credentialCases {
		env = append(env, tt.env+"=env-"+tt.name)
	}
	usage, code := runMain(t, env, "--help")
	if code != 0 {
		t.Errorf("janitor --help: want exit code 0, got %d", code)
	}
	if strings.Contains(usage, gcpKey) {
		t.Error("usage text prints the value of JANITOR_GCP_CREDENTIALS")
	}
	checkCredentialUsage(t, usage)
}

// every case names a cloud without credentials, so nothing can be deleted even when a check is broken.
func TestMain_RefusesUnsafeSettings(t *testing.T) {
	live := []string{"--action=delete", "--clouds=googlecloud", "--mock=false", "--yes"}
	cases := []struct {
		name string
		env  []string
		args []string
		want string
	}{
		{"live without --yes", nil, []string{"--action=delete", "--clouds=googlecloud", "--mock=false"}, "--yes"},
		{"MOCK=false without --yes", []string{"MOCK=false"}, []string{"--action=delete", "--clouds=googlecloud"}, "--yes"},
		{"a stray word hides the flags after it", nil, append(slices.Clone(live), "true", "--mock=true"), "after the flags"},
		{"decimal comma", []string{"MAX_AGE_NORMAL=0,8"}, live, "MAX_AGE_NORMAL"},
		{"unit in the long limit", []string{"MAX_AGE_LONG=5d"}, live, "MAX_AGE_LONG"},
		{"zero limit", []string{"MAX_AGE_NORMAL=0"}, live, "max-age-regular"},
		{"negative limit", nil, append(slices.Clone(live), "--max-age-long=-1"), "max-age-long"},
		{"zero long limit", []string{"MAX_AGE_LONG=0"}, live, "max-age-long"},
		{"long limit that is not a number", nil, append(slices.Clone(live), "--max-age-long=NaN"), "max-age-long"},
		{"limit that is not a number", nil, append(slices.Clone(live), "--max-age-regular=NaN"), "max-age-regular"},
		{"unreadable number of SSH keys", []string{"SSH_KEYS_KEEP_COUNT=ten"}, live, "SSH_KEYS_KEEP_COUNT"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			output, code := runMain(t, tc.env, tc.args...)
			if code != 2 || !strings.Contains(output, tc.want) {
				t.Errorf("want exit code 2 and %q, got %d and:\n%s", tc.want, code, output)
			}
			if strings.Contains(output, "[GOOGLECLOUD]") {
				t.Errorf("must stop before any cloud is touched, got:\n%s", output)
			}
		})
	}
}

// a leftover word can be a token, so it is counted but not shown.
func TestMain_DoesNotPrintStrayWords(t *testing.T) {
	output, _ := runMain(t, nil, "--action=delete", "--clouds=googlecloud", "stray-token")
	if strings.Contains(output, "stray-token") {
		t.Errorf("the stray word must not be printed, got:\n%s", output)
	}
}

func TestMain_DefaultsAndGoogleCloudWiring(t *testing.T) {
	const googleOnly = "no google cloud project configured"
	output, code := runMain(t, nil, "--action=delete", "--clouds=googlecloud")
	if code != 0 {
		t.Errorf("want exit code 0, got %d", code)
	}
	for _, want := range []string{"[MOCK] [GOOGLECLOUD]", googleOnly, "NORMAL ALLOWANCE: 0.380 days", "LONG ALLOWANCE: 5.000 days"} {
		if !strings.Contains(output, want) {
			t.Errorf("want %q in the output, got:\n%s", want, output)
		}
	}

	output, _ = runMain(t, []string{"MAX_AGE_NORMAL=0.8", "MAX_AGE_LONG=6", "MOCK=false"}, "--action=delete", "--clouds=googlecloud", "--yes")
	for _, want := range []string{"LIVE DELETION MODE", googleOnly, "NORMAL ALLOWANCE: 0.800 days", "LONG ALLOWANCE: 6.000 days"} {
		if !strings.Contains(output, want) {
			t.Errorf("want %q in the live output, got:\n%s", want, output)
		}
	}
	if strings.Contains(output, "[MOCK]") {
		t.Errorf("a live run must not call itself a mock run, got:\n%s", output)
	}
}

func TestCredentialFlags_FallBackToEnv(t *testing.T) {
	if _, err := parseCredentials(t); err != nil {
		t.Fatal(err)
	}
	for _, tt := range credentialCases {
		if want := "env-" + tt.name; *tt.value != want {
			t.Errorf("--%s = %q, want %q from %s", tt.name, *tt.value, want, tt.env)
		}
	}
}

func TestCredentialFlags_CommandLineWins(t *testing.T) {
	// an empty value counts as given: it must not send a run to the account of the variable
	for _, value := range []string{"cli-value", ""} {
		for _, given := range credentialCases {
			arg := "--" + given.name + "=" + value
			t.Run(arg, func(t *testing.T) {
				if _, err := parseCredentials(t, arg); err != nil {
					t.Fatal(err)
				}
				for _, tt := range credentialCases {
					want := "env-" + tt.name
					if tt.name == given.name {
						want = value
					}
					if *tt.value != want {
						t.Errorf("--%s = %q, want %q", tt.name, *tt.value, want)
					}
				}
			})
		}
	}
}

// --- isPermanent tests ---

func TestIsPermanent_NameContainsPermanent(t *testing.T) {
	// pure-function test — safe to run in parallel
	t.Parallel()
	tests := []struct {
		desc     string
		name     string
		tags     []string
		expected bool
	}{
		// match on name
		{"lowercase permanent in name", "my-permanent-server", nil, true},
		{"uppercase PERMANENT in name", "PERMANENT-box", nil, true},
		{"mixed case Permanent in name", "test-Permanent-lb", nil, true},
		// no match
		{"plain name no match", "my-server", nil, false},
		{"prefix perm not full word", "perm-server", nil, false},
		{"empty name", "", nil, false},
		// B4 fixed: word-boundary matching on `-`/`_`/`.` delimiters. The
		// single token "supermanent" no longer matches "permanent".
		{"B4 supermanent no longer matches", "supermanent-name", nil, false},
	}

	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			t.Parallel()
			result := isPermanent(tt.name, tt.tags)
			if result != tt.expected {
				t.Errorf("isPermanent(%q, %v) = %v, want %v", tt.name, tt.tags, result, tt.expected)
			}
		})
	}
}

func TestIsPermanent_TagContainsPermanent(t *testing.T) {
	// pure-function test — safe to run in parallel
	t.Parallel()
	tests := []struct {
		desc     string
		name     string
		tags     []string
		expected bool
	}{
		// match on tag value
		{"tag value permanent", "my-server", []string{"lifecycle=permanent"}, true},
		{"tag value permanent-resource", "my-server", []string{"type=permanent-resource"}, true},
		// tag KEY containing "permanent" must NOT pin (security fix from PR
		// review #5: keys are excluded — only the value half is scanned, mirroring
		// the B3 hasSampleTag fix). a key like `permanent-override=false` would
		// otherwise pin a resource forever.
		{"tag key permanent does not match", "my-server", []string{"permanent=true"}, false},
		// case insensitive
		{"tag value uppercase PERMANENT", "my-server", []string{"lifecycle=PERMANENT"}, true},
		// no match in tags
		{"tag value temporary no match", "my-server", []string{"lifecycle=temporary"}, false},
		{"empty tags no match", "my-server", []string{}, false},
		// match in name even if tags don't match
		{"name match overrides tag miss", "permanent-box", []string{"lifecycle=temporary"}, true},
		// TODO(B4): known-limitation pin, NOT a contract. Tag VALUES containing
		// "permanent" match by substring. Won't-fix per PR #5 panel review; if a
		// tightening lands, FLIP this expectation — don't delete the case.
		{"TODO(B4) tag value permanent-core substring", "my-server", []string{"env=prod", "C66=permanent-core"}, true},
	}

	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			t.Parallel()
			result := isPermanent(tt.name, tt.tags)
			if result != tt.expected {
				t.Errorf("isPermanent(%q, %v) = %v, want %v", tt.name, tt.tags, result, tt.expected)
			}
		})
	}
}

// --- hasLongName tests ---

func TestHasLongName(t *testing.T) {
	// pure-function test — safe to run in parallel
	t.Parallel()
	tests := []struct {
		desc     string
		name     string
		tags     []string
		expected bool
	}{
		// match on name
		{"name contains long", "my-long-running-job", nil, true},
		{"name contains LONG uppercase", "LONG-server", nil, true},
		{"name contains Long mixed case", "test-Long-task", nil, true},
		// no match on name
		{"name without long", "my-server", nil, false},
		{"empty name", "", nil, false},
		// match on tag
		{"tag value contains long", "my-server", []string{"lifecycle=long-running"}, true},
		// tag KEY containing "long" must NOT pin (security fix; symmetric with
		// isPermanent). only the value half is scanned.
		{"tag key contains long does not match", "my-server", []string{"long-lived=true"}, false},
		// no match on tags
		{"tag without long", "my-server", []string{"lifecycle=temporary"}, false},
		{"empty tags", "my-server", []string{}, false},
		{"nil tags", "my-server", nil, false},
		// name match overrides tag miss
		{"long in name, no tag match", "long-box", []string{"env=prod"}, true},
		// B4 fixed: tokens are split on `-`/`_`/`.`/space; "prolonged" and
		// "belonging" are single tokens that don't equal "long".
		{"B4 prolonged no longer matches", "prolonged-task", nil, false},
		{"B4 belonging no longer matches", "belonging", nil, false},
	}

	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			t.Parallel()
			result := hasLongName(tt.name, tt.tags)
			if result != tt.expected {
				t.Errorf("hasLongName(%q, %v) = %v, want %v", tt.name, tt.tags, result, tt.expected)
			}
		})
	}
}

// --- hasSampleTag tests ---

func TestHasSampleTag(t *testing.T) {
	// pure-function test — safe to run in parallel
	t.Parallel()
	tests := []struct {
		desc     string
		tags     []string
		expected bool
	}{
		{
			desc:     "matches C66-STACK with sample in value",
			tags:     []string{"C66-STACK=maestro-sample-prd"},
			expected: true,
		},
		{
			desc:     "case insensitive key",
			tags:     []string{"c66-stack=maestro-sample-prd"},
			expected: true,
		},
		{
			desc:     "case insensitive value",
			tags:     []string{"C66-STACK=MAESTRO-SAMPLE-PRD"},
			expected: true,
		},
		{
			desc:     "the key Cloud 66 uses today",
			tags:     []string{"c66-app=shop-sample-prd"},
			expected: true,
		},
		{
			desc:     "a key that only starts the same",
			tags:     []string{"c66-app-env=sample"},
			expected: false,
		},
		{
			desc:     "no match without sample in value",
			tags:     []string{"C66-STACK=maestro-production-prd"},
			expected: false,
		},
		{
			desc:     "no match with different key",
			tags:     []string{"OTHER-KEY=maestro-sample-prd"},
			expected: false,
		},
		{
			desc:     "no match with empty tags",
			tags:     []string{},
			expected: false,
		},
		{
			desc:     "no match with nil tags",
			tags:     nil,
			expected: false,
		},
		{
			desc:     "matches among multiple tags",
			tags:     []string{"env=staging", "C66-STACK=test-sample-app", "team=dev"},
			expected: true,
		},
		// B3 FIXED: tag without "=" is not a key=value tag and is ignored.
		{
			desc:     "tag with no equals sign — no match",
			tags:     []string{"c66-stack"},
			expected: false,
		},
		// B3 FIXED: whitespace around the key is now trimmed before compare.
		{
			desc:     "whitespace around key — now matches after B3 fix",
			tags:     []string{" C66-STACK=x-sample"},
			expected: true,
		},
		// B3 FIXED: "sample" in a different key's key-portion must NOT trigger;
		// only the value of c66-stack is scanned. Pre-fix this was coincidentally
		// correct but for the wrong reason; post-fix it's structurally correct.
		{
			desc:     "sample in a different key portion — no match",
			tags:     []string{"samplekey=x", "c66-stack=nope"},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			t.Parallel()
			result := hasSampleTag(tt.tags)
			if result != tt.expected {
				t.Errorf("hasSampleTag(%v) = %v, want %v", tt.tags, result, tt.expected)
			}
		})
	}
}

// --- deleteServers classification tests ---
// these test the classification logic by running in mock mode and checking output

func TestDeleteServers_Classification(t *testing.T) {
	// mutates global flags — must not be parallel; withFlags restores on cleanup
	withFlags(t, true, 0.38, 5.0)

	tests := []struct {
		desc           string
		cloud          string
		server         core.Server
		expectCategory string // PERM, SMPL, LONG, NORM
	}{
		{
			desc:           "permanent server by name",
			cloud:          "vultr",
			server:         core.Server{Name: "my-permanent-server", Age: 10, Region: "us", State: "RUNNING"},
			expectCategory: "PERM",
		},
		{
			desc:           "permanent server by tag",
			cloud:          "vultr",
			server:         core.Server{Name: "my-server", Age: 10, Region: "us", State: "RUNNING", Tags: []string{"lifecycle=permanent"}},
			expectCategory: "PERM",
		},
		{
			desc:           "vultr sample server skipped",
			cloud:          "vultr",
			server:         core.Server{Name: "test-app", Age: 10, Region: "us", State: "RUNNING", Tags: []string{"C66-STACK=maestro-sample-prd"}},
			expectCategory: "SMPL",
		},
		{
			// security fix from PR review #5: hasSampleTag now applies to all
			// clouds, not just vultr. previously AWS/DO/Hetzner servers tagged
			// `C66-STACK=...sample...` could be deleted.
			desc:           "sample tag honored for non-vultr",
			cloud:          "aws",
			server:         core.Server{Name: "test-app", Age: 10, Region: "us", State: "RUNNING", Tags: []string{"C66-STACK=maestro-sample-prd"}},
			expectCategory: "SMPL",
		},
		{
			desc:           "long server",
			cloud:          "aws",
			server:         core.Server{Name: "my-long-running-job", Age: 10, Region: "us", State: "RUNNING"},
			expectCategory: "LONG",
		},
		{
			desc:           "normal server",
			cloud:          "aws",
			server:         core.Server{Name: "my-server", Age: 10, Region: "us", State: "RUNNING"},
			expectCategory: "NORM",
		},
	}

	// add round-3 C9 cases: Age<=0 must skip with WARN before any
	// LONG/NORM predicate runs.
	tests = append(tests,
		struct {
			desc           string
			cloud          string
			server         core.Server
			expectCategory string
		}{
			desc:           "Age=0 skipped with WARN (malformed Created)",
			cloud:          "aws",
			server:         core.Server{Name: "long-name-here", Age: 0, Region: "us", State: "RUNNING"},
			expectCategory: "WARN",
		},
		struct {
			desc           string
			cloud          string
			server         core.Server
			expectCategory string
		}{
			desc:           "Age<0 skipped with WARN (clock skew)",
			cloud:          "aws",
			server:         core.Server{Name: "my-server", Age: -1.5, Region: "us", State: "RUNNING"},
			expectCategory: "WARN",
		},
	)

	// all possible category tags — used for negative assertions
	allCategories := []string{"PERM", "SMPL", "LONG", "NORM", "WARN"}

	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			// capture printed output and assert the classification tag shows up
			got := captureOutput(t, func() {
				deleteServers(nil, tt.cloud, []core.Server{tt.server})
			})
			// anchor with bracket-space-bracket on BOTH sides so a loose
			// substring like "[PERM]" embedded in a name cannot match
			want := "] [" + tt.expectCategory + "] ["
			if !strings.Contains(got, want) {
				t.Errorf("expected output to contain %q, got %q", want, got)
			}
			// negative assertion: none of the OTHER category tags appear in
			// the slot — catches mis-classifications and loose substring hits
			for _, cat := range allCategories {
				if cat == tt.expectCategory {
					continue
				}
				bad := "] [" + cat + "] ["
				if strings.Contains(got, bad) {
					t.Errorf("unexpected category tag %q in output %q", bad, got)
				}
			}
		})
	}
}

// Age<=0 LB skip — round-3 C9 defense-in-depth coverage.
func TestDeleteLoadBalancers_ZeroAgeSkippedWARN(t *testing.T) {
	withFlags(t, true, 0.38, 5.0)
	lbs := []core.LoadBalancer{
		// would normally be DEAD (0 instances, age 0) — must skip with WARN
		{Name: "should-be-warn", Age: 0, InstanceCount: 0, Region: "us", Type: "alb"},
		// negative age (clock skew) — same WARN treatment
		{Name: "negative-age", Age: -0.5, InstanceCount: 0, Region: "us", Type: "alb"},
	}
	got := captureOutput(t, func() { deleteLoadBalancers(context.Background(), lbs) })
	if !strings.Contains(got, "] [WARN] [") {
		t.Errorf("expected WARN state tag, got %q", got)
	}
	if strings.Contains(got, "] [DEAD] [") {
		t.Errorf("Age<=0 must NOT be classified DEAD, got %q", got)
	}
}

// Volume sample-tag + Age<=0 — round-3 C9 coverage of both new branches.
func TestDeleteVolumes_SampleTagAndZeroAgeSkipped(t *testing.T) {
	withFlags(t, true, 0.38, 5.0)
	volumes := []core.Volume{
		// sample-tagged unattached old volume — must be skipped (sample tag)
		{Name: "sample-vol", Age: 10, Region: "us", Attached: false, Tags: []string{"C66-STACK=maestro-sample-prd"}},
		// Age=0 unattached — must be skipped (unknown age)
		{Name: "zero-age-vol", Age: 0, Region: "us", Attached: false},
	}
	got := captureOutput(t, func() { deleteVolumes(context.Background(), volumes) })
	if !strings.Contains(got, "skipped (sample tag)") {
		t.Errorf("expected sample-tag skip line, got %q", got)
	}
	if !strings.Contains(got, "unknown age") {
		t.Errorf("expected unknown-age skip line for Age=0 volume, got %q", got)
	}
	if strings.Contains(got, "Mock deleted!") {
		t.Errorf("nothing should be deleted, got %q", got)
	}
}

// --- deleteLoadBalancers classification tests ---

func TestDeleteLoadBalancers_PermanentSkipped(t *testing.T) {
	// mutates flagMock; withFlags restores after the test
	withFlags(t, true, flagMaxAgeNormal, flagMaxAgeLong)

	lbs := []core.LoadBalancer{
		{Name: "permanent-lb", Age: 2.0, InstanceCount: 0, Region: "us", Type: "alb"},
	}
	// capture output and assert the permanent skip reason appears
	got := captureOutput(t, func() {
		deleteLoadBalancers(nil, lbs)
	})
	// anchor the state tag with bracket-space-bracket on both sides
	if !strings.Contains(got, "] [PERM] [") {
		t.Errorf("expected output to contain \"] [PERM] [\", got %q", got)
	}
	// negative assertions: no OTHER LB state tag should appear in the slot
	for _, bad := range []string{"] [LIVE] [", "] [ NEW] [", "] [ N/A] [", "] [DEAD] ["} {
		if strings.Contains(got, bad) {
			t.Errorf("unexpected state tag %q in output %q", bad, got)
		}
	}
	if !strings.Contains(got, "skipped (permanent)") {
		t.Errorf("expected output to contain skipped (permanent), got %q", got)
	}
}

func TestDeleteLoadBalancers_LiveSkipped(t *testing.T) {
	withFlags(t, true, flagMaxAgeNormal, flagMaxAgeLong)

	lbs := []core.LoadBalancer{
		{Name: "active-lb", Age: 2.0, InstanceCount: 3, Region: "us", Type: "alb"},
	}
	// should be skipped because it has instances — the message includes the count
	got := captureOutput(t, func() {
		deleteLoadBalancers(nil, lbs)
	})
	if !strings.Contains(got, "skipped (has 3 instances)") {
		t.Errorf("expected output to contain skipped (has 3 instances), got %q", got)
	}
}

func TestDeleteLoadBalancers_NewSkipped(t *testing.T) {
	withFlags(t, true, flagMaxAgeNormal, flagMaxAgeLong)

	lbs := []core.LoadBalancer{
		// age is 30 minutes (0.5 hours = 0.02 days), less than 1 hour threshold
		{Name: "new-lb", Age: 0.02, InstanceCount: 0, Region: "us", Type: "alb"},
	}
	got := captureOutput(t, func() {
		deleteLoadBalancers(nil, lbs)
	})
	if !strings.Contains(got, "less than 1 hour old") {
		t.Errorf("expected output to contain less than 1 hour old, got %q", got)
	}
}

// TestDeleteLoadBalancers_AgeBoundary probes values either side of the
// 1-hour-in-days threshold (1.0/24.0 ≈ 0.04167) to pin the boundary
// semantics. 0.04 is just below (~57.6m), 0.05 is just above (72m).
func TestDeleteLoadBalancers_AgeBoundary(t *testing.T) {
	withFlags(t, true, flagMaxAgeNormal, flagMaxAgeLong)

	t.Run("just below threshold still too new", func(t *testing.T) {
		// 0.04 days ≈ 57.6 minutes, still < 1 hour threshold
		lbs := []core.LoadBalancer{
			{Name: "near-new-lb", Age: 0.04, InstanceCount: 0, Region: "us", Type: "alb"},
		}
		got := captureOutput(t, func() {
			deleteLoadBalancers(nil, lbs)
		})
		if !strings.Contains(got, "less than 1 hour old") {
			t.Errorf("expected 'less than 1 hour old' at Age=0.04, got %q", got)
		}
		// must not be classified as DEAD
		if strings.Contains(got, "] [DEAD] [") {
			t.Errorf("unexpected DEAD classification at Age=0.04, got %q", got)
		}
	})

	t.Run("just above threshold eligible for delete", func(t *testing.T) {
		// 0.05 days = 72 minutes, > 1 hour threshold; 0 instances → DEAD path
		lbs := []core.LoadBalancer{
			{Name: "just-old-lb", Age: 0.05, InstanceCount: 0, Region: "us", Type: "alb"},
		}
		got := captureOutput(t, func() {
			deleteLoadBalancers(nil, lbs)
		})
		// should NOT be skipped as too new
		if strings.Contains(got, "less than 1 hour old") {
			t.Errorf("did not expect 'less than 1 hour old' at Age=0.05, got %q", got)
		}
		// should proceed to delete path in mock mode
		if !strings.Contains(got, "Mock deleted!") {
			t.Errorf("expected 'Mock deleted!' at Age=0.05 with 0 instances, got %q", got)
		}
	})
}

func TestDeleteLoadBalancers_UnknownInstanceCountSkipped(t *testing.T) {
	withFlags(t, true, flagMaxAgeNormal, flagMaxAgeLong)

	lbs := []core.LoadBalancer{
		// instanceCount -1 means health check failed — should be skipped
		{Name: "mystery-lb", Age: 2.0, InstanceCount: -1, Region: "us", Type: "alb"},
	}
	got := captureOutput(t, func() {
		deleteLoadBalancers(nil, lbs)
	})
	if !strings.Contains(got, "instance count unknown") {
		t.Errorf("expected output to contain instance count unknown, got %q", got)
	}
}

func TestDeleteLoadBalancers_DeadDeletedInMock(t *testing.T) {
	withFlags(t, true, flagMaxAgeNormal, flagMaxAgeLong)

	lbs := []core.LoadBalancer{
		// 2 days old, 0 instances — should be deleted
		{Name: "dead-lb", Age: 2.0, InstanceCount: 0, Region: "us", Type: "alb"},
	}
	got := captureOutput(t, func() {
		deleteLoadBalancers(nil, lbs)
	})
	if !strings.Contains(got, "Mock deleted!") {
		t.Errorf("expected output to contain Mock deleted!, got %q", got)
	}
}

// --- deleteVolumes classification tests ---

func TestDeleteVolumes_PermanentSkipped(t *testing.T) {
	withFlags(t, true, flagMaxAgeNormal, flagMaxAgeLong)

	volumes := []core.Volume{
		{Name: "permanent-volume", Age: 2.0, Region: "us", Attached: false},
	}
	got := captureOutput(t, func() {
		deleteVolumes(nil, volumes)
	})
	if !strings.Contains(got, "skipped (permanent)") {
		t.Errorf("expected output to contain skipped (permanent), got %q", got)
	}
}

func TestDeleteVolumes_AttachedSkipped(t *testing.T) {
	withFlags(t, true, flagMaxAgeNormal, flagMaxAgeLong)

	volumes := []core.Volume{
		{Name: "data-vol", Age: 2.0, Region: "us", Attached: true},
	}
	got := captureOutput(t, func() {
		deleteVolumes(nil, volumes)
	})
	if !strings.Contains(got, "skipped (attached to instance)") {
		t.Errorf("expected output to contain skipped (attached to instance), got %q", got)
	}
}

func TestDeleteVolumes_TooNewSkipped(t *testing.T) {
	withFlags(t, true, flagMaxAgeNormal, flagMaxAgeLong)

	volumes := []core.Volume{
		// 30 minutes old
		{Name: "new-vol", Age: 0.02, Region: "us", Attached: false},
	}
	got := captureOutput(t, func() {
		deleteVolumes(nil, volumes)
	})
	if !strings.Contains(got, "skipped (too new)") {
		t.Errorf("expected output to contain skipped (too new), got %q", got)
	}
}

func TestDeleteVolumes_OldUnattachedDeletedInMock(t *testing.T) {
	withFlags(t, true, flagMaxAgeNormal, flagMaxAgeLong)

	volumes := []core.Volume{
		{Name: "orphan-vol", Age: 2.0, Region: "us", Attached: false},
	}
	got := captureOutput(t, func() {
		deleteVolumes(nil, volumes)
	})
	if !strings.Contains(got, "Mock deleted!") {
		t.Errorf("expected output to contain Mock deleted!, got %q", got)
	}
}

func TestDeleteVolumes_PermanentByTagSkipped(t *testing.T) {
	withFlags(t, true, flagMaxAgeNormal, flagMaxAgeLong)

	volumes := []core.Volume{
		{Name: "data-vol", Age: 2.0, Region: "us", Attached: false, Tags: []string{"lifecycle=permanent"}},
	}
	got := captureOutput(t, func() {
		deleteVolumes(nil, volumes)
	})
	if !strings.Contains(got, "skipped (permanent)") {
		t.Errorf("expected output to contain skipped (permanent), got %q", got)
	}
}

// --- behavior assertions via fakeExecutor (reviewer panel must-fix #2) ---
// these tests verify the executor's Delete methods are/aren't INVOKED on
// each path, not just that the right stdout text appeared. A broken skip
// that still printed the tag but silently deleted would pass the stdout-
// only tests; these won't.

// ctxWithExec wires a fakeExecutor under core.ExecutorKey on a fresh ctx.
func ctxWithExec(fe *fakeExecutor) context.Context {
	return context.WithValue(context.Background(), core.ExecutorKey, fe)
}

func TestDeleteServers_CallLog(t *testing.T) {
	const normal, long = 1.0, 5.0
	cases := []struct {
		desc       string
		server     core.Server
		wantDelete bool
	}{
		{"unmarked and too old", core.Server{Name: "web", Age: normal + 0.1}, true},
		{"unmarked and young", core.Server{Name: "web", Age: normal - 0.1}, false},
		{"long and too old", core.Server{Name: "long-web", Age: long + 0.1}, true},
		{"long and young", core.Server{Name: "long-web", Age: long - 0.1}, false},
		{"permanent name", core.Server{Name: "permanent-web", Age: 100}, false},
		{"permanent tag", core.Server{Name: "web", Age: 100, Tags: []string{"lifecycle=permanent"}}, false},
		{"sample tag", core.Server{Name: "web", Age: 100, Tags: []string{"C66-STACK=shop-sample"}}, false},
		{"unknown age", core.Server{Name: "web", Age: 0}, false},
		{"kept by the executor", core.Server{Name: "web", Age: 100, KeepReason: "no label"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.desc, func(t *testing.T) {
			withFlags(t, false, normal, long)
			fe := &fakeExecutor{}
			got := captureOutput(t, func() { deleteServers(ctxWithExec(fe), "aws", []core.Server{tc.server}) })
			if deleted := len(fe.deletedServers) == 1; deleted != tc.wantDelete {
				t.Errorf("deleted = %v, want %v; output %q", deleted, tc.wantDelete, got)
			}
		})
	}
}

// a server marked long must never go sooner than an unmarked one.
func TestDeleteServers_LongIsNeverShorter(t *testing.T) {
	withFlags(t, false, 30, 5)
	fe := &fakeExecutor{}
	captureOutput(t, func() {
		deleteServers(ctxWithExec(fe), "aws", []core.Server{{Name: "long-young", Age: 6}, {Name: "long-old", Age: 31}})
	})
	if len(fe.deletedServers) != 1 || fe.deletedServers[0].Name != "long-old" {
		t.Errorf("want only long-old deleted, got %+v", fe.deletedServers)
	}
}

// an executor's reason to keep something wins over every rule in main, and is shown.
func TestKeepReason_SkipsAndIsPrinted(t *testing.T) {
	const reason = "no c66-stack label"
	withFlags(t, false, 0.38, 5.0)
	fe := &fakeExecutor{}
	ctx := ctxWithExec(fe)
	for kind, run := range map[string]func(){
		"server": func() { deleteServers(ctx, "googlecloud", []core.Server{{Name: "web", Age: 10, KeepReason: reason}}) },
		"load balancer": func() {
			deleteLoadBalancers(ctx, []core.LoadBalancer{{Name: "lb", Age: 10, KeepReason: reason}})
		},
		"volume": func() { deleteVolumes(ctx, []core.Volume{{Name: "disk", Age: 10, KeepReason: reason}}) },
	} {
		if got := captureOutput(t, run); !strings.Contains(got, "skipped ("+reason+")") {
			t.Errorf("%s: want the reason printed, got %q", kind, got)
		}
	}
	if len(fe.deletedServers)+len(fe.deletedLBs)+len(fe.deletedVolumes) != 0 {
		t.Errorf("nothing may be deleted, got %+v", fe)
	}
}

func TestDeleteLoadBalancers_CallLog(t *testing.T) {
	// non-mock: exercise the real executor path so LoadBalancerDelete fires.
	withFlags(t, false, flagMaxAgeNormal, flagMaxAgeLong)
	fe := &fakeExecutor{}
	ctx := ctxWithExec(fe)

	lbs := []core.LoadBalancer{
		// each skip reason should NOT hit LoadBalancerDelete
		{Name: "permanent-lb", Age: 2.0, InstanceCount: 0, Region: "us", Type: "alb"},                    // PERM
		{Name: "active-lb", Age: 2.0, InstanceCount: 3, Region: "us", Type: "alb"},                       // LIVE
		{Name: "new-lb", Age: 0.01, InstanceCount: 0, Region: "us", Type: "alb"},                         // NEW
		{Name: "mystery-lb", Age: 2.0, InstanceCount: -1, Region: "us", Type: "alb"},                     // N/A
		{Name: "labelled-lb", Age: 2.0, Type: "googlecloud", Tags: []string{"c66-stack=permanent-shop"}}, // PERM
		{Name: "sample-lb", Age: 2.0, Type: "googlecloud", Tags: []string{"c66-stack=shop-sample"}},      // SMPL
		// only this one is eligible for delete
		{Name: "dead-lb", Age: 2.0, InstanceCount: 0, Region: "us", Type: "alb"},
	}
	captureOutput(t, func() { deleteLoadBalancers(ctx, lbs) })

	if len(fe.deletedLBs) != 1 {
		t.Fatalf("expected exactly 1 LoadBalancerDelete call, got %d: %+v", len(fe.deletedLBs), fe.deletedLBs)
	}
	if fe.deletedLBs[0].Name != "dead-lb" {
		t.Errorf("expected dead-lb deleted, got %q", fe.deletedLBs[0].Name)
	}
}

func TestDeleteLoadBalancers_SkipPathsDoNotInvokeDelete(t *testing.T) {
	// dedicated negative test: skip-only input → zero executor calls.
	withFlags(t, false, flagMaxAgeNormal, flagMaxAgeLong)
	fe := &fakeExecutor{}
	ctx := ctxWithExec(fe)

	lbs := []core.LoadBalancer{
		{Name: "permanent-lb", Age: 2.0, InstanceCount: 0, Region: "us", Type: "alb"},
		{Name: "active-lb", Age: 2.0, InstanceCount: 3, Region: "us", Type: "alb"},
		{Name: "new-lb", Age: 0.01, InstanceCount: 0, Region: "us", Type: "alb"},
		{Name: "mystery-lb", Age: 2.0, InstanceCount: -1, Region: "us", Type: "alb"},
	}
	captureOutput(t, func() { deleteLoadBalancers(ctx, lbs) })

	if len(fe.deletedLBs) != 0 {
		t.Fatalf("expected no LoadBalancerDelete calls on skip-only input, got %d: %+v", len(fe.deletedLBs), fe.deletedLBs)
	}
}

func TestDeleteVolumes_CallLog(t *testing.T) {
	withFlags(t, false, flagMaxAgeNormal, flagMaxAgeLong)
	fe := &fakeExecutor{}
	ctx := ctxWithExec(fe)

	volumes := []core.Volume{
		{Name: "permanent-volume", Age: 2.0, Region: "us", Attached: false},                                        // PERM → skip
		{Name: "attached-volume", Age: 2.0, Region: "us", Attached: true},                                          // attached → skip
		{Name: "new-volume", Age: 0.01, Region: "us", Attached: false},                                             // too new → skip
		{Name: "permanent-by-tag", Age: 2.0, Region: "us", Attached: false, Tags: []string{"lifecycle=permanent"}}, // PERM → skip
		{Name: "dead-volume", Age: 2.0, Region: "us", Attached: false},                                             // delete
	}
	captureOutput(t, func() { deleteVolumes(ctx, volumes) })

	if len(fe.deletedVolumes) != 1 {
		t.Fatalf("expected exactly 1 VolumeDelete call, got %d: %+v", len(fe.deletedVolumes), fe.deletedVolumes)
	}
	if fe.deletedVolumes[0].Name != "dead-volume" {
		t.Errorf("expected dead-volume deleted, got %q", fe.deletedVolumes[0].Name)
	}
}

func TestDeleteVolumes_SkipPathsDoNotInvokeDelete(t *testing.T) {
	withFlags(t, false, flagMaxAgeNormal, flagMaxAgeLong)
	fe := &fakeExecutor{}
	ctx := ctxWithExec(fe)

	volumes := []core.Volume{
		{Name: "permanent-volume", Age: 2.0, Region: "us", Attached: false},
		{Name: "attached-volume", Age: 2.0, Region: "us", Attached: true},
		{Name: "new-volume", Age: 0.01, Region: "us", Attached: false},
	}
	captureOutput(t, func() { deleteVolumes(ctx, volumes) })

	if len(fe.deletedVolumes) != 0 {
		t.Fatalf("expected no VolumeDelete calls on skip-only input, got %d: %+v", len(fe.deletedVolumes), fe.deletedVolumes)
	}
}
