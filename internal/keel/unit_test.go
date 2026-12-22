package keel

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCargoCountsOnlyTestsThatRanNeverIgnoredOrResultlessSubExecutors(t *testing.T) {
	out := "running 3 tests\ntest a ... ok\ntest b ... ignored\ntest c ... ok\n" +
		"test result: ok. 2 passed; 0 failed; 1 ignored; 0 measured; 0 filtered out\n" +
		"running 4 tests\n" + // a nested sub-executor: running N, then no result line
		"running 1 test\ntest d ... FAILED\n" +
		"test result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n"
	if s := ParseCargo(out); counts(s) != (tally{Selected: 3, Failed: 1, Skipped: 1}) {
		t.Fatalf("got %+v", s)
	}
}

func TestARealCargoTestFailureIsRedNotACompileError(t *testing.T) {
	out := "running 1 test\ntest damage::tests::coalesces ... FAILED\n\nfailures:\n    damage::tests::coalesces\n\n" +
		"test result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 226 filtered out; finished in 0.00s\n\n" +
		"error: test failed, to rerun pass `-p core --lib`\nerror: 1 target failed:\n    `-p core --lib`\n"
	if s := ParseCargo(out); counts(s) != (tally{Selected: 1, Failed: 1}) {
		t.Fatalf("got %+v", s)
	}
	for _, bad := range []string{"error[E0425]: cannot find value", "error: could not compile `core` (lib test) due to 1 previous error", "error: linking with `cc` failed"} {
		if ParseCargo(bad).Invalid == "" {
			t.Errorf("%q must be invalid", bad)
		}
	}
}

func TestACargoFilterThatOnlyHitsIgnoredTestsSelectsNothing(t *testing.T) {
	s := ParseCargo("running 1 test\ntest a ... ignored\ntest result: ok. 0 passed; 0 failed; 1 ignored; 0 measured; 9 filtered out\n")
	if s.Selected != 0 || s.Skipped != 1 {
		t.Fatalf("got %+v", s)
	}
}

// tally is what a summary counted, comparable with ==.
type tally struct {
	Selected, Failed, Skipped int
	Invalid                   string
}

func counts(s Summary) tally { return tally{s.Selected, s.Failed, s.Skipped, s.Invalid} }

func TestEachFormatNamesItsFailedTests(t *testing.T) {
	cargo := "running 2 tests\ntest a::ok ... ok\ntest a::bad ... FAILED\ntest result: FAILED. 1 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n"
	bun := "(fail) suite > a timing test [5002.08ms]\n(fail) plain\n 1 pass\n 2 fail\nRan 3 tests across 1 file. [9ms]\n"
	goj := `{"Action":"fail","Package":"p","Test":"TestC/sub"}` + "\n" + `{"Action":"fail","Package":"p","Test":"TestC"}`
	junit := `<testsuite><testcase classname="c" name="x"><failure/></testcase></testsuite>`
	for name, c := range map[string]struct {
		got  []string
		want []string
	}{
		"cargo": {ParseCargo(cargo).FailedNames, []string{"a::bad"}},
		"bun":   {ParseBun(bun).FailedNames, []string{"suite > a timing test", "plain"}},
		"go":    {ParseGoJSON(goj).FailedNames, []string{"p TestC/sub", "p TestC"}},
		"junit": {ParseJUnit(writeTemp(t, junit)).FailedNames, []string{"x"}},
	} {
		if !reflect.DeepEqual(c.got, c.want) {
			t.Errorf("%s: got %q, want %q", name, c.got, c.want)
		}
	}
}

const bunRed = "(fail) fixture proof\n 0 pass\n 1 fail\nRan 1 test across 1 file. [1ms]\n"

// Ported from xeno's red-evidence tests: a normal failed test, and nothing
// that merely looks like one.
func TestBunSummariesRequireANormalFailedTestAndRejectMixedLoaderOrDuplicateSummaries(t *testing.T) {
	if s := ParseBun(bunRed); counts(s) != (tally{Selected: 1, Failed: 1}) {
		t.Fatalf("got %+v", s)
	}
	for _, bad := range []string{"1 error\n" + bunRed, "Unhandled error between tests\n" + bunRed, bunRed + bunRed,
		strings.Replace(bunRed, "(fail)", "(pass)", 1), strings.Replace(bunRed, "Ran 1 test across 1 file.", "", 1)} {
		if ParseBun(bad).Invalid == "" {
			t.Errorf("must be invalid:\n%s", bad)
		}
	}
	if s := ParseBun(strings.Replace(bunRed, "1 fail", "0 fail", 1)); s.Failed != 0 {
		t.Errorf("zero fails: %+v", s)
	}
	if s := ParseBun(stripANSI("\x1b[31m" + bunRed + "\x1b[0m")); s.Invalid != "" || s.Failed != 1 {
		t.Errorf("ANSI must be stripped: %+v", s)
	}
}

func TestGoJSONCountsVerdictsNotRunsAndRejectsBuildAndPackageFailures(t *testing.T) {
	ev := func(action, test string) string {
		return `{"Action":"` + action + `","Package":"p","Test":"` + test + `"}`
	}
	out := strings.Join([]string{ev("run", "TestA"), ev("pass", "TestA"), ev("run", "TestB"), ev("skip", "TestB"),
		ev("run", "TestC"), ev("fail", "TestC/sub"), ev("fail", "TestC"), `{"Action":"fail","Package":"p"}`}, "\n")
	if s := ParseGoJSON(out); counts(s) != (tally{Selected: 3, Failed: 2, Skipped: 1}) {
		t.Fatalf("got %+v", s)
	}
	for _, bad := range []string{`{"Action":"build-fail","Package":"p"}`, "# p\n./x.go:3:1: syntax error",
		`{"Action":"output","Package":"p","Output":"FAIL\tp [build failed]\n"}`,
		ev("pass", "TestA") + "\n" + `{"Action":"fail","Package":"p"}`} {
		if ParseGoJSON(bad).Invalid == "" {
			t.Errorf("must be invalid: %s", bad)
		}
	}
}

func writeTemp(t *testing.T, text string) string {
	p := filepath.Join(t.TempDir(), "r.xml")
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestJUnitTreatsErrorsDuplicatesAndMissingReportsAsInvalid(t *testing.T) {
	ok := `<testsuites><testsuite name="s" errors="0"><testcase classname="c" name="a"/>` +
		`<testcase classname="c" name="b"><failure message="x"/></testcase>` +
		`<testcase classname="c" name="z"><skipped/></testcase></testsuite></testsuites>`
	if s := ParseJUnit(writeTemp(t, ok)); counts(s) != (tally{Selected: 2, Failed: 1, Skipped: 1}) {
		t.Fatalf("got %+v", s)
	}
	for name, bad := range map[string]string{
		"error":     `<testsuite><testcase classname="c" name="a"><error/></testcase></testsuite>`,
		"duplicate": `<testsuite><testcase classname="c" name="a"/><testcase classname="c" name="a"/></testsuite>`,
		"suite err": `<testsuite errors="1"><testcase classname="c" name="a"/></testsuite>`,
		"malformed": `<testsuite><testcase`,
	} {
		if ParseJUnit(writeTemp(t, bad)).Invalid == "" {
			t.Errorf("%s must be invalid", name)
		}
	}
	if ParseJUnit(filepath.Join(t.TempDir(), "missing.xml")).Invalid == "" {
		t.Error("a missing report must be invalid")
	}
	if s := ParseJUnit(writeTemp(t, `<testsuites/>`)); s.Selected != 0 || s.Invalid != "" {
		t.Errorf("an empty report selects nothing: %+v", s)
	}
}

// Ported from xeno: fixed seed, exact filters, and no mutable revisions.
func TestFixedSeedRedDeclarationsKeepExactFiltersAndRejectMutableOrOptionShapedRevisions(t *testing.T) {
	r := rand.New(rand.NewSource(1212))
	for n := 0; n < 250; n++ {
		b := make([]byte, 40)
		for i := range b {
			b[i] = "0123456789abcdef"[r.Intn(16)]
		}
		rev, filter := string(b), "fixture ("+strings.Repeat("x", n%7)+") / exact text"
		c := ParseCard("description\nRED: "+rev+" "+filter+"\n", "card.md")
		if len(c.Errors) != 0 || !reflect.DeepEqual(c.Reds, []RedClaim{{Revision: rev, Filter: filter, Line: 2}}) {
			t.Fatalf("got %+v %v", c.Reds, c.Errors)
		}
		for _, bad := range []string{"HEAD", "--all", "a;touch-file", "<commit>", rev[:6]} {
			if c := ParseCard("RED: "+bad+" "+filter, "card.md"); len(c.Errors) != 1 || len(c.Reds) != 0 {
				t.Fatalf("%q must be invalid: %+v", bad, c)
			}
		}
		if c := ParseCard("RED: "+rev+" ", "card.md"); len(c.Errors) != 1 {
			t.Fatalf("an empty filter must be invalid")
		}
	}
}

func TestClaimsInsideCodeFencesAndCommentsAreNotClaimsAndSuffixesAreStripped(t *testing.T) {
	c := ParseCard("```\nRED: abcdef1 not-a-claim\n```\n<!--\nRED: <commit> <filter>\n-->\nRED: abcdef1 real one  # D1, D2\nRED(web): abcdef2 web one\n", "x.md")
	want := []RedClaim{{Revision: "abcdef1", Filter: "real one", Line: 7}, {Revision: "abcdef2", Filter: "web one", Profile: "web", Line: 8}}
	if len(c.Errors) != 0 || !reflect.DeepEqual(c.Reds, want) {
		t.Fatalf("got %+v %v", c.Reds, c.Errors)
	}
}

func TestReceiptsMustShowEveryStepExitingZero(t *testing.T) {
	steps := []string{"web-paint", "build", "test"}
	cases := map[string]bool{
		"web-paint=0 build=0 test=0[812p/0f/2skip]": true,
		"build=0 test=0":                      false,
		"web-paint=0 build=0 test=1":          false,
		"web-paint=0 build=0 test=0[0 tests]": true,
	}
	for r, want := range cases {
		if ReceiptCovers(" "+r, ReceiptRule{Steps: steps}) != want {
			t.Errorf("%q: want %v", r, want)
		}
	}
}

func TestOnlyAnExternalStepMayShowAFailureItsAnchorShares(t *testing.T) {
	rule := ReceiptRule{Steps: []string{"test", "deny"}, External: map[string]bool{"deny": true}}
	if !ReceiptCovers(" test=0[3p/0f] deny=1(base)", rule) {
		t.Error("an external step failing at its anchor too must not block")
	}
	if ReceiptCovers(" test=1(base) deny=0", rule) {
		t.Error("a non-external step must exit 0")
	}
	if ReceiptCovers(" test=0 deny=1", rule) {
		t.Error("an external failure the anchor does not share blocks")
	}
}

func TestArgsSplitWithShellRulesAndExistingKeepsOnlyPresentPaths(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "test"), 0o755)
	got, err := BuildCommand([]string{"cargo", "test", "{args}", "{existing:./test,./eval/test}", "--out={junit}"},
		`-p core --test 'a b' name::`, "/r.xml", dir)
	want := []string{"cargo", "test", "-p", "core", "--test", "a b", "name::", "./test", "--out=/r.xml"}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q %v", got, err)
	}
	if got, _ := BuildCommand([]string{"x", "-k", "{filter}"}, "a b", "", dir); !reflect.DeepEqual(got, []string{"x", "-k", "a b"}) {
		t.Errorf("filter is one argument: %q", got)
	}
	if _, err := BuildCommand([]string{"x"}, "a", "", dir); err == nil {
		t.Error("a command with no selection must be refused")
	}
	if _, err := ShellSplit(`a 'b`); err == nil {
		t.Error("an unterminated quote must be refused")
	}
}

func TestGlobsCrossDirectoriesAndDoubleStarMatchesZeroDirectories(t *testing.T) {
	for _, c := range []struct {
		path, pat string
		want      bool
	}{{"a/b/c_test.go", "**/*_test.go", true}, {"c_test.go", "**/*_test.go", true}, {"tests/x/y.rs", "tests/**", true},
		{"src/core/a.ts", "src/core/**", true}, {"src/other/a.ts", "src/core/**", false}, {"web/src/a.test.tsx", "**/*.test.*", true}} {
		if GlobMatch(c.path, []string{c.pat}) != c.want {
			t.Errorf("%s ~ %s: want %v", c.path, c.pat, c.want)
		}
	}
}

func TestAVersionMismatchRefusesToRunAndAMissingPinIsAnError(t *testing.T) {
	dir := t.TempDir()
	old := Version
	t.Cleanup(func() { Version = old })
	write := func(s string) { os.WriteFile(filepath.Join(dir, configFile), []byte(s), 0o644) }
	Version = "1.2.0"
	t.Setenv("KEEL_TOOLCHAIN", "local")
	t.Setenv("KEEL_HOME", t.TempDir())
	write("[keel]\nversion = \"1.1.0\"\n")
	if _, err := loadPinned(dir, os.Stderr); err == nil || !strings.Contains(err.Error(), "pins 1.1.0") {
		t.Fatalf("mismatch must fail: %v", err)
	}
	write("[keel]\nversion = \"1.2.0\"\n")
	if _, err := loadPinned(dir, os.Stderr); err != nil {
		t.Fatalf("matching pin must pass: %v", err)
	}
	write("[project]\nname = \"x\"\n")
	if _, err := loadPinned(dir, os.Stderr); err == nil || !strings.Contains(err.Error(), "must pin") {
		t.Fatalf("missing pin must fail: %v", err)
	}
	write("[keel]\nversion = \"1.2.0\"\n[gaet]\nx = 1\n")
	if _, err := loadPinned(dir, os.Stderr); err == nil || !strings.Contains(err.Error(), "unknown key") {
		t.Fatalf("a misspelt section must fail: %v", err)
	}
}

func TestAProfileInheritsUnsetFieldsAndCanClearAnInheritedList(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, configFile), []byte(`[keel]
version = "1.0.0"
[red]
runner = "cargo"
command = ["cargo", "test", "{args}"]
link = ["node_modules"]
timeout_s = 99
[red.profile.web]
runner = "junit"
cwd = "web"
link = []
`), 0o644)
	cfg, err := LoadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	web, _ := cfg.RedFor("web")
	if web.Runner != "junit" || web.Cwd != "web" || web.TimeoutS != 99 || len(web.Link) != 0 || web.Command[0] != "cargo" {
		t.Fatalf("got %+v", web)
	}
	if _, err := cfg.RedFor("ios"); err == nil || !strings.Contains(err.Error(), "declared: web") {
		t.Fatalf("unknown profile: %v", err)
	}
}

func TestMapPathsMayNameSymbolsAndGoPatterns(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "pkg/release"), 0o755)
	os.WriteFile(filepath.Join(dir, "pkg/mod.rs"), nil, 0o644)
	for tok, want := range map[string]bool{"pkg/release.Parse": true, "pkg/...": true, "pkg/mod.rs::item": true, "pkg/gone": false} {
		if mapPathExists(dir, tok) != want {
			t.Errorf("%s: want %v", tok, want)
		}
	}
}

func TestCommitMessagesFollowConventionalCommits(t *testing.T) {
	dir := t.TempDir()
	for msg, ok := range map[string]bool{"feat(api): accept tokens\n": true, "# comment\nfix: x\n": true,
		"Merge branch 'a'\n": true, "updated stuff\n": false, "\n": false, "feat:missing space\n": false} {
		p := filepath.Join(dir, "m")
		os.WriteFile(p, []byte(msg), 0o644)
		if (CommitMsg(p) == nil) != ok {
			t.Errorf("%q: want ok=%v", msg, ok)
		}
	}
}

func TestOnlyACleanReleaseVersionCountsAsARelease(t *testing.T) {
	for v, want := range map[string]string{"v1.2.3": "1.2.3", "1.2.3": "1.2.3", "(devel)": "dev", "": "dev",
		"v0.0.0-20261023111357-0243325c703a+dirty": "dev", "v1.2.4-0.20261023111357-0243325c703a": "dev", "v1.2.3-rc.1": "dev"} {
		if got := releaseOrDev(v); got != want {
			t.Errorf("%q: got %q want %q", v, got, want)
		}
	}
}

func TestRunKeepsStdoutAndStderrInTheCombinedOutput(t *testing.T) {
	for i := 0; i < 20; i++ {
		r, err := Run(t.TempDir(), nil, 0, "", "sh", "-c", "for n in 1 2 3 4 5; do echo out$n; echo err$n >&2; done")
		if err != nil || r.Code != 0 {
			t.Fatal(err, r.Code)
		}
		for n := 1; n <= 5; n++ {
			for _, s := range []string{"out", "err"} {
				if !strings.Contains(r.Out, s+string(rune('0'+n))) {
					t.Fatalf("combined output lost %s%d: %q", s, n, r.Out)
				}
			}
		}
		if strings.Contains(r.Stdout, "err") {
			t.Fatalf("stdout must not contain stderr: %q", r.Stdout)
		}
	}
}

func TestRetainRefusesToMoveAnExistingRefOrASymbolicOne(t *testing.T) {
	dir := t.TempDir()
	env := append(os.Environ(), "GIT_AUTHOR_NAME=fixture", "GIT_AUTHOR_EMAIL=f@example.invalid",
		"GIT_COMMITTER_NAME=fixture", "GIT_COMMITTER_EMAIL=f@example.invalid")
	run := func(args ...string) string {
		out, msg, ok := GitIn(dir, "", env, args...)
		if !ok {
			t.Fatalf("git %v: %s", args, msg)
		}
		return out
	}
	run("init", "-q")
	run("commit", "-q", "--allow-empty", "-m", "a")
	a := run("rev-parse", "HEAD")
	run("commit", "-q", "--allow-empty", "-m", "b")
	b := run("rev-parse", "HEAD")
	const prefix = "refs/keel/red/"
	run("update-ref", prefix+b, a)
	if err := Retain(dir, prefix, b); err == nil || !strings.Contains(err.Error(), "refusing to move it") {
		t.Fatalf("a conflicting ref must be refused: %v", err)
	}
	if got := run("rev-parse", prefix+b); got != a {
		t.Fatalf("the ref moved to %s", got)
	}
	run("update-ref", "-d", prefix+b)
	run("symbolic-ref", prefix+b, "refs/heads/missing")
	if err := Retain(dir, prefix, b); err == nil {
		t.Fatal("a symbolic ref must be refused")
	}
	run("symbolic-ref", "--delete", prefix+b)
	if err := Retain(dir, prefix, b); err != nil {
		t.Fatalf("a free ref must be created: %v", err)
	}
	if RefStateOf(dir, prefix, b) != RefRetained {
		t.Fatal("not retained")
	}
}

// fakeRelease serves a release the way GitHub does: an archive per platform
// and a checksums.txt. corrupt serves an archive that does not match.
func fakeRelease(t *testing.T, version string, corrupt bool) string {
	name := fmt.Sprintf("keel_%s_%s_%s", version, runtime.GOOS, runtime.GOARCH)
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	body := []byte("#!/bin/sh\necho pinned\n")
	tw.WriteHeader(&tar.Header{Name: name + "/keel", Mode: 0o755, Size: int64(len(body))})
	tw.Write(body)
	tw.Close()
	gz.Close()
	archive := buf.Bytes()
	sum := sha256.Sum256(archive)
	if corrupt {
		archive = append([]byte{}, archive...)
		archive[len(archive)-1] ^= 0xff
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v" + version + "/checksums.txt":
			fmt.Fprintf(w, "%s  %s.tar.gz\n", hex.EncodeToString(sum[:]), name)
		case "/v" + version + "/" + name + ".tar.gz":
			w.Write(archive)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestAMismatchRunsThePinnedReleaseInstallingItFromAVerifiedDownload(t *testing.T) {
	dir, home := t.TempDir(), t.TempDir()
	old, oldExec, oldInv := Version, execFn, invocation
	t.Cleanup(func() { Version, execFn, invocation = old, oldExec, oldInv })
	Version = "1.2.0"
	invocation = []string{"gate", "--record", "x.md"}
	var ran []string
	var ranEnv []string
	execFn = func(bin string, argv, env []string) error { ran, ranEnv = argv, env; return nil }
	t.Setenv("KEEL_HOME", home)
	t.Setenv("KEEL_TOOLCHAIN", "")
	t.Setenv(switchedEnv, "")
	os.WriteFile(filepath.Join(dir, configFile), []byte("[keel]\nversion = \"1.1.0\"\n"), 0o644)

	t.Setenv("KEEL_DOWNLOAD_BASE", fakeRelease(t, "1.1.0", true))
	if _, err := loadPinned(dir, io.Discard); err == nil || !strings.Contains(err.Error(), "does not match checksums.txt") {
		t.Fatalf("a corrupt download must be refused: %v", err)
	}
	if exists(toolchainPath("1.1.0")) || ran != nil {
		t.Fatal("a refused download must install and run nothing")
	}

	t.Setenv("KEEL_DOWNLOAD_BASE", fakeRelease(t, "1.1.0", false))
	if _, err := loadPinned(dir, io.Discard); err != nil {
		t.Fatalf("switch: %v", err)
	}
	if want := []string{toolchainPath("1.1.0"), "gate", "--record", "x.md"}; !reflect.DeepEqual(ran, want) {
		t.Fatalf("ran %q, want %q", ran, want)
	}
	if !contains(ranEnv, switchedEnv+"=1.1.0") {
		t.Fatal("the switched process must know it was switched to")
	}
	if b, _ := os.ReadFile(toolchainPath("1.1.0")); !strings.Contains(string(b), "pinned") {
		t.Fatal("the release binary was not installed")
	}

	// Installed now: no download needed (the server is gone).
	ran = nil
	t.Setenv("KEEL_DOWNLOAD_BASE", "http://127.0.0.1:1")
	if _, err := loadPinned(dir, io.Discard); err != nil || ran == nil {
		t.Fatalf("an installed release must run without downloading: %v", err)
	}

	// A switched binary that still disagrees refuses instead of looping.
	ran = nil
	t.Setenv(switchedEnv, "1.1.0")
	if _, err := loadPinned(dir, io.Discard); err == nil || !strings.Contains(err.Error(), "already switched") || ran != nil {
		t.Fatalf("a second switch must refuse: %v", err)
	}
}

func TestStagedWorktreeLinksEveryProfileFromTheRepositoryRoot(t *testing.T) {
	cfg := &Config{Red: RedConfig{Link: []string{"node_modules"}, Profile: map[string]RedConfig{
		"web": {Cwd: "web", Link: []string{"web/node_modules"}},
		"dup": {Link: []string{"node_modules"}},
	}}}
	got := strings.Join(linkAll(cfg).Link, ",")
	if got != "node_modules,web/node_modules" {
		t.Fatalf("links = %s", got)
	}
}

func TestInlineTestRegionsEndWithTheirBlockOrItem(t *testing.T) {
	text := "fn main() {\n    exit(0);\n}\n#[cfg(test)]\nmod tests {\n    fn a() {\n    }\n}\nfn after() {}\n#[cfg(test)] mod more;\nfn last() {}\n"
	reg := testRegions(text, regexp.MustCompile(`#\[cfg\(test\)\]`))
	want := []int{4, 5, 6, 7, 8, 10}
	for ln := 1; ln <= 11; ln++ {
		in := false
		for _, w := range want {
			in = in || w == ln
		}
		if reg[ln] != in {
			t.Fatalf("line %d: in test region = %v, want %v", ln, reg[ln], in)
		}
	}
}

func TestConcurrentInstallsOfOneReleaseLeaveOneIntactBinaryAndNoTemporaryFiles(t *testing.T) {
	t.Setenv("KEEL_HOME", t.TempDir())
	t.Setenv("KEEL_DOWNLOAD_BASE", fakeRelease(t, "1.1.0", false))
	bin := toolchainPath("1.1.0")
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := installRelease("1.1.0", bin); err != nil {
				errs <- err
				return
			}
			// Every installer may run the binary as soon as it returns.
			if b, err := os.ReadFile(bin); err != nil || string(b) != "#!/bin/sh\necho pinned\n" {
				errs <- fmt.Errorf("installed binary is %q (%v)", b, err)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(filepath.Dir(bin))
	if len(entries) != 1 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("the release directory must hold only keel, has %v", names)
	}
}

// The bulk readers (one history walk, one cat-file process) must answer
// exactly what the per-file commands they replace answer: renames inside the
// directory, a card deleted and re-added, a card added on two branches, a
// path that is a directory, and paths that never existed.
func TestBulkHistoryReadsAgreeWithPerFileGit(t *testing.T) {
	dir := t.TempDir()
	env := append(os.Environ(), "GIT_AUTHOR_NAME=fixture", "GIT_AUTHOR_EMAIL=f@example.invalid",
		"GIT_COMMITTER_NAME=fixture", "GIT_COMMITTER_EMAIL=f@example.invalid", "GIT_CONFIG_NOSYSTEM=1")
	run := func(args ...string) string {
		out, msg, ok := GitIn(dir, "", env, args...)
		if !ok {
			t.Fatalf("git %v: %s", args, msg)
		}
		return out
	}
	write := func(p, text string) {
		full := filepath.Join(dir, p)
		os.MkdirAll(filepath.Dir(full), 0o755)
		if err := os.WriteFile(full, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	commit := func(msg string) { run("add", "-A"); run("commit", "-q", "--allow-empty", "-m", msg) }
	run("init", "-q", "-b", "main")
	write("t/a.md", "a\n")
	write("t/b.md", "same\n")
	commit("add a b")
	run("mv", "t/b.md", "t/c.md") // identical content: a rename to the eye
	commit("rename b")
	os.Remove(filepath.Join(dir, "t/a.md"))
	commit("drop a")
	write("t/a.md", "a again\n")
	commit("re-add a")
	run("checkout", "-q", "-b", "side")
	write("t/d.md", "side\n")
	commit("d on side")
	run("checkout", "-q", "main")
	write("t/d.md", "main\n")
	commit("d on main")
	run("merge", "-q", "-s", "ours", "-m", "merge side", "side")
	write("t/sub/e.md", "e\n")
	commit("nested")

	fp := newFreezePoints(dir)
	for _, p := range []string{"t/a.md", "t/b.md", "t/c.md", "t/d.md", "t/sub/e.md", "t/missing.md"} {
		s1, x1, ok1, e1 := FirstCommitted(dir, p)
		s2, x2, ok2, e2 := fp.FirstCommitted(p)
		if s1 != s2 || x1 != x2 || ok1 != ok2 || (e1 == nil) != (e2 == nil) {
			t.Errorf("%s: per-file (%s %q %v %v) != bulk (%s %q %v %v)", p, s1, x1, ok1, e1, s2, x2, ok2, e2)
		}
	}
	head := run("rev-parse", "HEAD")
	for _, p := range []string{"t/a.md", "t/sub", "t/missing.md", "t/sub/e.md"} {
		want, wantOK := "", false
		if r, err := Run(dir, nil, 0, "", "git", "cat-file", "-e", head+":"+p); err == nil && r.Code == 0 {
			if ty, _ := Git(dir, "cat-file", "-t", head+":"+p); ty == "blob" {
				want, _ = Git(dir, "cat-file", "blob", head+":"+p)
				want += "\n"
				wantOK = true
			}
		}
		got, ok := gitShow(dir, head, p)
		if ok != wantOK || got != want {
			t.Errorf("gitShow %s: got (%q, %v), want (%q, %v)", p, got, ok, want, wantOK)
		}
	}
}

// A transfer that only met refs the remote has differently is fine; any
// refusal by the host fails it, also mixed with such rejections.
func TestATransferFailsWhenTheHostRefusesAnyRef(t *testing.T) {
	differ := "To remote\n ! [rejected]        refs/keel/fault/a -> refs/keel/fault/a (fetch first)\nerror: failed to push some refs"
	if note, ok := transferOutcome(differ); !ok || !strings.Contains(note, "1 ref(s) differ") {
		t.Fatalf("a differing ref alone is not a failure: %q %v", note, ok)
	}
	mixed := differ + "\n ! [remote rejected] refs/keel/closed/b -> refs/keel/closed/b (pre-receive hook declined)"
	if _, ok := transferOutcome(mixed); ok {
		t.Fatal("a host refusal must fail the transfer even beside a differing ref")
	}
	if _, ok := transferOutcome("fatal: could not read from remote repository"); ok {
		t.Fatal("an unreachable remote must fail the transfer")
	}
}

func TestPruneLogsKeepsNewestEntries(t *testing.T) {
	dir := t.TempDir()
	for i := 1; i <= 5; i++ {
		name := fmt.Sprintf("2026010%d-000000-1-test.log", i)
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "keep.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	pruneLogs(dir, 2)
	for _, gone := range []string{"20260101-000000-1-test.log", "20260102-000000-1-test.log", "20260103-000000-1-test.log"} {
		if exists(filepath.Join(dir, gone)) {
			t.Fatalf("%s should have been pruned", gone)
		}
	}
	for _, kept := range []string{"20260104-000000-1-test.log", "20260105-000000-1-test.log", "keep.txt"} {
		if !exists(filepath.Join(dir, kept)) {
			t.Fatalf("%s should have been kept", kept)
		}
	}
}

func TestRunIdleTimeoutKillsSilentStallsWhileActiveOutputContinues(t *testing.T) {
	oldGrace := procKillGrace
	procKillGrace = 50 * time.Millisecond
	t.Cleanup(func() { procKillGrace = oldGrace })

	// Emitting output every 60ms stays alive past a 220ms idle window.
	active, err := RunWith(RunOpts{
		Dir:         t.TempDir(),
		Timeout:     5 * time.Second,
		IdleTimeout: 220 * time.Millisecond,
	}, "sh", "-c", "for n in 1 2 3 4 5; do echo tick$n; sleep 0.06; done")
	if err != nil || active.TimedOut || active.Code != 0 || !strings.Contains(active.Out, "tick5") {
		t.Fatalf("active stream must not idle-timeout: err=%v res=%+v", err, active)
	}

	// Emitting one line and going silent is terminated by IdleTimeout well before Timeout.
	start := time.Now()
	stalled, err := RunWith(RunOpts{
		Dir:         t.TempDir(),
		Timeout:     10 * time.Second,
		IdleTimeout: 160 * time.Millisecond,
	}, "sh", "-c", "echo booted; sleep 10")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if !stalled.TimedOut || !stalled.IdleTimedOut || stalled.Code != -1 {
		t.Fatalf("silent stall must hit idle timeout: %+v", stalled)
	}
	if !strings.Contains(stalled.Out, "booted") {
		t.Fatalf("partial output before stall must be preserved: %q", stalled.Out)
	}
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Fatalf("idle timeout took %v instead of firing before 10s wall timeout", elapsed)
	}
}

func TestConfigTimeoutsApplySafeDefaultsAndRespectExplicitZero(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, configFile), []byte(`[keel]
version = "1.5.0"

[[gate.step]]
name = "defaulted"
cmd = ["true"]

[[gate.step]]
name = "unlimited"
cmd = ["true"]
timeout_s = 0
idle_timeout_s = 0

[red]
runner = "cargo"
command = ["cargo", "test", "{args}"]

[red.profile.fast]
timeout_s = 120
idle_timeout_s = 30

[red.profile.unbounded]
timeout_s = 0
idle_timeout_s = 0
`), 0o644)
	cfg, err := LoadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Gate.Step[0].TimeoutS != defaultTimeoutS || cfg.Gate.Step[0].IdleTimeoutS != defaultIdleTimeoutS {
		t.Fatalf("omitted step timeouts must use defaults: %+v", cfg.Gate.Step[0])
	}
	if cfg.Gate.Step[1].TimeoutS != 0 || cfg.Gate.Step[1].IdleTimeoutS != 0 {
		t.Fatalf("explicit zero step timeouts must stay 0 (unlimited): %+v", cfg.Gate.Step[1])
	}
	if cfg.Red.TimeoutS != defaultTimeoutS || cfg.Red.IdleTimeoutS != defaultIdleTimeoutS {
		t.Fatalf("omitted red timeouts must use defaults: %+v", cfg.Red)
	}
	fast, _ := cfg.RedFor("fast")
	if fast.TimeoutS != 120 || fast.IdleTimeoutS != 30 {
		t.Fatalf("fast profile timeouts: %+v", fast)
	}
	unbounded, _ := cfg.RedFor("unbounded")
	if unbounded.TimeoutS != 0 || unbounded.IdleTimeoutS != 0 {
		t.Fatalf("explicit zero profile timeouts must stay 0: %+v", unbounded)
	}
}

func TestCargoParserExtractsTargetFlagsAndRetryFilterScopesToExactTarget(t *testing.T) {
	out := strings.Join([]string{
		"     Running unittests src/lib.rs (target/debug/deps/app_gpui-111)",
		"running 3 tests",
		"test settings::tests::fast ... FAILED",
		"test common::dup ... FAILED",
		"test settings::tests::ok ... ok",
		"test result: FAILED. 1 passed; 2 failed; 0 ignored; 0 measured; 0 filtered out",
		"error: test failed, to rerun pass `-p app-gpui --lib`",
		"     Running tests/ssh_agent.rs (target/debug/deps/ssh_agent-222)",
		"running 2 tests",
		"test live_policy::works ... FAILED",
		"test common::dup ... FAILED",
		"test result: FAILED. 0 passed; 2 failed; 0 ignored; 0 measured; 0 filtered out",
		"error: test failed, to rerun pass `-p horizynd --test ssh_agent`",
	}, "\n")
	s := ParseCargo(out)
	if s.Selected != 5 || s.Failed != 4 {
		t.Fatalf("unexpected counts: %+v", s)
	}
	if s.RetryTargets["settings::tests::fast"] != "-p app-gpui --lib" {
		t.Fatalf("expected app-gpui target, got %q", s.RetryTargets["settings::tests::fast"])
	}
	if s.RetryTargets["live_policy::works"] != "-p horizynd --test ssh_agent" {
		t.Fatalf("expected horizynd target, got %q", s.RetryTargets["live_policy::works"])
	}
	if _, ambiguous := s.RetryTargets["common::dup"]; ambiguous {
		t.Fatalf("duplicate failure name across two targets must not be narrowed to one: %+v", s.RetryTargets)
	}

	cargoRed := RedConfig{Runner: "cargo", Command: []string{"cargo", "test", "--locked", "--no-fail-fast", "{args}"}}
	if got := retryFilter(cargoRed, "settings::tests::fast", s.RetryTargets["settings::tests::fast"]); got != "-p app-gpui --lib -- --exact settings::tests::fast" {
		t.Fatalf("scoped retry filter = %q", got)
	}
	if got := retryFilter(cargoRed, "common::dup", s.RetryTargets["common::dup"]); got != "-- --exact common::dup" {
		t.Fatalf("unscoped cargo retry filter = %q", got)
	}
	scriptRed := RedConfig{Runner: "cargo", Command: []string{"bash", "scripts/check.sh", "{args}"}}
	if got := retryFilter(scriptRed, "Suite/testOne", ""); got != "Suite/testOne" {
		t.Fatalf("custom wrapper script must keep raw name, got %q", got)
	}
}

func TestGateStepStreamsLogLiveBeforeProcessExits(t *testing.T) {
	dir := t.TempDir()
	env := append(os.Environ(), "GIT_AUTHOR_NAME=fixture", "GIT_AUTHOR_EMAIL=f@example.invalid",
		"GIT_COMMITTER_NAME=fixture", "GIT_COMMITTER_EMAIL=f@example.invalid", "GIT_CONFIG_NOSYSTEM=1")
	if _, msg, ok := GitIn(dir, "", env, "init", "-q", "-b", "main"); !ok {
		t.Fatalf("git init: %s", msg)
	}
	cfg := &Config{
		Gate: GateSection{
			Step: []GateStep{{
				Name: "live",
				// Succeeds only if LINE_ONE is already on disk in .keel/logs/*-live.log
				// BEFORE this child process exits.
				Cmd: []string{"sh", "-c", "echo LINE_ONE; for n in 1 2 3 4 5 6 7 8 9 10; do grep -q LINE_ONE .keel/logs/*-live.log 2>/dev/null && exit 0; sleep 0.03; done; exit 1"},
			}},
		},
	}
	cfg.applyDefaults()
	var out bytes.Buffer
	if err := Gate(dir, cfg, gateOpts{}, &out); err != nil {
		t.Fatalf("gate step could not observe its own live log on disk while running: %v\n%s", err, out.String())
	}
}

func TestFilterUnpushedRefsRespectsCustomRefPrefixes(t *testing.T) {
	remote := t.TempDir()
	local := t.TempDir()
	env := append(os.Environ(), "GIT_AUTHOR_NAME=fixture", "GIT_AUTHOR_EMAIL=f@example.invalid",
		"GIT_COMMITTER_NAME=fixture", "GIT_COMMITTER_EMAIL=f@example.invalid", "GIT_CONFIG_NOSYSTEM=1")
	mustGit := func(dir string, args ...string) string {
		t.Helper()
		out, msg, ok := GitIn(dir, "", env, args...)
		if !ok {
			t.Fatalf("git %v in %s failed: %s", args, dir, msg)
		}
		return out
	}
	mustGit(remote, "init", "--bare", "-q")
	mustGit(local, "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(local, "a.txt"), []byte("1\n"), 0o644)
	mustGit(local, "add", "a.txt")
	mustGit(local, "commit", "-q", "-m", "chore: init")
	sha1 := mustGit(local, "rev-parse", "HEAD")
	os.WriteFile(filepath.Join(local, "a.txt"), []byte("2\n"), 0o644)
	mustGit(local, "add", "a.txt")
	mustGit(local, "commit", "-q", "-m", "chore: second")
	sha2 := mustGit(local, "rev-parse", "HEAD")
	mustGit(local, "remote", "add", "origin", remote)

	ref1 := "refs/xeno/red/" + sha1
	ref2 := "refs/xeno/red/" + sha2
	mustGit(local, "update-ref", ref1, sha1)
	mustGit(local, "update-ref", ref2, sha2)
	mustGit(local, "push", "-q", "origin", ref1+":"+ref1)

	prefixes := []string{closedRefPrefix, verifiedRefPrefix, faultRefPrefix, "refs/xeno/red/"}
	got := filterUnpushedRefs(local, "origin", prefixes, []string{ref1, ref2}, 10*time.Second)
	if !reflect.DeepEqual(got, []string{ref2}) {
		t.Fatalf("filterUnpushedRefs must skip already-pushed custom-prefix ref1 and keep ref2, got %v", got)
	}
}

func TestCargoIgnoresTargetDirOmitsRedEnvAndExportsKeelCache(t *testing.T) {
	root := t.TempDir()
	red := RedConfig{Env: map[string]string{
		"CARGO_TARGET_DIR": "{cache}/cargo-target",
		"CUSTOM_CACHE":     "{cache}/custom",
	}}
	envMap := func(kvs []string) map[string]string {
		m := map[string]string{}
		for _, kv := range kvs {
			if k, v, ok := strings.Cut(kv, "="); ok {
				m[k] = v
			}
		}
		return m
	}

	t.Setenv("CARGO_TARGET_DIR", "")
	t.Setenv("KEEL_CARGO_TARGET_DIR", "omit")
	omitted := envMap(TestEnv(root, red, true, ""))
	if omitted["CARGO_TARGET_DIR"] != "" {
		t.Fatalf("expected CARGO_TARGET_DIR omitted under huacnlee/cargo, got %q", omitted["CARGO_TARGET_DIR"])
	}
	if omitted["CUSTOM_CACHE"] != filepath.Join(root, ".keel", "cache", "custom") {
		t.Fatalf("non-cargo cache env must remain set, got %q", omitted["CUSTOM_CACHE"])
	}
	if omitted["KEEL_CACHE"] != filepath.Join(root, ".keel", "cache") {
		t.Fatalf("KEEL_CACHE must be exported, got %q", omitted["KEEL_CACHE"])
	}

	t.Setenv("KEEL_CARGO_TARGET_DIR", "keep")
	kept := envMap(TestEnv(root, red, true, ""))
	if kept["CARGO_TARGET_DIR"] != filepath.Join(root, ".keel", "cache", "cargo-target") {
		t.Fatalf("expected CARGO_TARGET_DIR kept under stock cargo, got %q", kept["CARGO_TARGET_DIR"])
	}
}

func TestCachePlanEvictsByAgeAndSizeRespectingKeepAndActiveGrace(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	mb := int64(1024 * 1024)
	entries := []cacheEntry{
		{name: "bin", size: 200 * mb, newest: now.Add(-60 * 24 * time.Hour), kept: true},
		{name: "active", size: 500 * mb, newest: now.Add(-2 * time.Minute)},
		{name: "ancient", size: 300 * mb, newest: now.Add(-20 * 24 * time.Hour)},
		{name: "older-big", size: 600 * mb, newest: now.Add(-3 * 24 * time.Hour)},
		{name: "newer-small", size: 100 * mb, newest: now.Add(-1 * time.Hour)},
	}
	// Total without ancient = 1400 MB; cap at 1000 MB -> older-big evicted, bin/active/newer-small kept.
	plan := planCachePrune(entries, 14, 1000, now, now.Add(-10*time.Minute), false)
	var removed []string
	for _, e := range plan.remove {
		removed = append(removed, e.name)
	}
	if !reflect.DeepEqual(removed, []string{"ancient", "older-big"}) {
		t.Fatalf("unexpected eviction plan: removed=%v reasons=%v", removed, plan.reasons)
	}
	if plan.freed != 900*mb {
		t.Fatalf("freed=%d want %d", plan.freed, 900*mb)
	}
}

func TestGateParallelWaveRunsConcurrentlyAndPreservesReceiptOrder(t *testing.T) {
	dir := t.TempDir()
	env := append(os.Environ(), "GIT_AUTHOR_NAME=fixture", "GIT_AUTHOR_EMAIL=f@example.invalid",
		"GIT_COMMITTER_NAME=fixture", "GIT_COMMITTER_EMAIL=f@example.invalid", "GIT_CONFIG_NOSYSTEM=1")
	if _, msg, ok := GitIn(dir, "", env, "init", "-q", "-b", "main"); !ok {
		t.Fatalf("git init: %s", msg)
	}
	// Deterministic rendezvous barrier: each parallel step creates its marker
	// and waits for its sibling's marker. Concurrent execution finishes in
	// milliseconds; sequential execution times out and fails cleanly.
	rendezvous := func(mine, peer string) string {
		return fmt.Sprintf("touch %q; for n in $(seq 1 40); do [ -f %q ] && exit 0; sleep 0.025; done; exit 1", mine, peer)
	}
	cfg := &Config{
		Gate: GateSection{
			Step: []GateStep{
				{Name: "p1", Cmd: []string{"sh", "-c", rendezvous("p1.ready", "p2.ready")}, Parallel: true},
				{Name: "p2", Cmd: []string{"sh", "-c", rendezvous("p2.ready", "p1.ready")}, Parallel: true},
				{Name: "seq", Cmd: []string{"true"}},
			},
		},
	}
	cfg.applyDefaults()
	var out bytes.Buffer
	if err := Gate(dir, cfg, gateOpts{}, &out); err != nil {
		t.Fatalf("parallel gate failed (steps did not overlap): %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "p1=0 p2=0 seq=0") {
		t.Fatalf("receipt must preserve configured step order:\n%s", out.String())
	}
}

func TestGateHeartbeatReportsProgressForSlowSteps(t *testing.T) {
	oldHB := gateHeartbeatInterval
	gateHeartbeatInterval = 70 * time.Millisecond
	t.Cleanup(func() { gateHeartbeatInterval = oldHB })

	dir := t.TempDir()
	env := append(os.Environ(), "GIT_AUTHOR_NAME=fixture", "GIT_AUTHOR_EMAIL=f@example.invalid",
		"GIT_COMMITTER_NAME=fixture", "GIT_COMMITTER_EMAIL=f@example.invalid", "GIT_CONFIG_NOSYSTEM=1")
	if _, msg, ok := GitIn(dir, "", env, "init", "-q", "-b", "main"); !ok {
		t.Fatalf("git init: %s", msg)
	}
	cfg := &Config{
		Gate: GateSection{
			Step: []GateStep{
				{Name: "slow", Cmd: []string{"sh", "-c", "echo compiling crate-alpha; sleep 0.22"}},
			},
		},
	}
	cfg.applyDefaults()
	var out bytes.Buffer
	if err := Gate(dir, cfg, gateOpts{}, &out); err != nil {
		t.Fatalf("gate failed: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "... slow") || !strings.Contains(out.String(), "compiling crate-alpha") {
		t.Fatalf("expected heartbeat with last line in gate output:\n%s", out.String())
	}
}

func TestCommitResolverAndRefSnapshotMatchSingleQueries(t *testing.T) {
	dir := t.TempDir()
	env := append(os.Environ(), "GIT_AUTHOR_NAME=fixture", "GIT_AUTHOR_EMAIL=f@example.invalid",
		"GIT_COMMITTER_NAME=fixture", "GIT_COMMITTER_EMAIL=f@example.invalid", "GIT_CONFIG_NOSYSTEM=1")
	mustGit := func(args ...string) string {
		t.Helper()
		out, msg, ok := GitIn(dir, "", env, args...)
		if !ok {
			t.Fatalf("git %v: %s", args, msg)
		}
		return out
	}
	mustGit("init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(dir, "f.txt"), []byte("a\n"), 0o644)
	mustGit("add", "f.txt")
	mustGit("commit", "-q", "-m", "chore: c1")
	c1 := mustGit("rev-parse", "HEAD")
	os.WriteFile(filepath.Join(dir, "f.txt"), []byte("b\n"), 0o644)
	mustGit("add", "f.txt")
	mustGit("commit", "-q", "-m", "chore: c2")
	c2 := mustGit("rev-parse", "HEAD")
	c3 := strings.Repeat("a", 40)

	mustGit("update-ref", "refs/keel/red/"+c1, c1)
	mustGit("update-ref", "refs/keel/red/"+c2, c1) // conflict: wrong target
	mustGit("symbolic-ref", "refs/keel/red/"+c3, "refs/heads/nonexistent")

	res := newCommitResolver(dir)
	defer res.Close()
	if got, ok := res.Resolve(c1[:10]); !ok || got != c1 {
		t.Fatalf("Resolve(c1[:10]) = %q %v, want %q true", got, ok, c1)
	}
	if _, ok := res.Resolve(c3[:10]); ok {
		t.Fatal("missing commit must not resolve")
	}
	if _, ok := res.Resolve("main"); ok {
		t.Fatal("branch name must not resolve")
	}

	snap := newRefSnapshot(dir, "refs/keel/red/")
	if snap.StateOf(c1) != RefRetained {
		t.Fatalf("c1 state = %v, want RefRetained", snap.StateOf(c1))
	}
	if snap.StateOf(c2) != RefConflict {
		t.Fatalf("c2 state = %v, want RefConflict", snap.StateOf(c2))
	}
	if snap.StateOf(c3) != RefConflict {
		t.Fatalf("dangling symref c3 state = %v, want RefConflict", snap.StateOf(c3))
	}
	missingSHA := strings.Repeat("b", 40)
	if snap.StateOf(missingSHA) != RefMissing {
		t.Fatalf("missingSHA state = %v, want RefMissing", snap.StateOf(missingSHA))
	}
}
