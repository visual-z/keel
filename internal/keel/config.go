package keel

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
)

// Config is keel.toml: the only machine configuration a project has. keel
// reads every command from here and never guesses the stack.
type Config struct {
	Keel     KeelSection
	Project  ProjectSection
	Paths    PathsSection
	Gate     GateSection
	Red      RedConfig
	Tests    TestsSection
	Guard    GuardSection
	Docs     DocsSection
	Mutate   MutateSection
	Sync     SyncSection
	Cache    CacheSection
	Worktree WorktreeSection
	Boundary BoundarySection
}

type KeelSection struct {
	// Version pins the keel release this repository was checked with, the
	// way rust-toolchain.toml pins rustc. A different release refuses to run.
	Version string `toml:"version"`
}

type ProjectSection struct {
	Name  string `toml:"name"`
	Stack string `toml:"stack"`
}

type PathsSection struct {
	Tasks          string `toml:"tasks"`
	LegacyManifest string `toml:"legacy_manifest"`
}

type GateSection struct {
	Step []GateStep `toml:"step"`
	// TimeoutS is the default wall-clock limit per step (default 1800s; 0 = unlimited).
	TimeoutS int `toml:"timeout_s"`
	// IdleTimeoutS is the default silence limit per step: a step that emits no
	// stdout or stderr for this long is killed as deadlocked (default 600s; 0 = unlimited).
	IdleTimeoutS int `toml:"idle_timeout_s"`
	// Unbound are paths a receipt is not bound to: editing them after the
	// gate (closing notes, the card itself) does not make the receipt stale.
	// Default: markdown outside the test paths; the hook still checks it.
	Unbound []string `toml:"unbound"`
	// ExactTree: a card closes only on exactly the tree its gate tested.
	// Default false: a branch closing whose tree differs only because the
	// branch moved onto a newer trunk (rebase, merge) passes when the
	// branch's own diff is identical to the tested one apart from line
	// positions. A closing on trunk itself always needs the exact tree.
	ExactTree bool `toml:"exact_tree"`
}

type GateStep struct {
	Name         string   `toml:"name"`
	Cmd          []string `toml:"cmd"`
	Runner       string   `toml:"runner"`
	Cwd          string   `toml:"cwd"`
	TimeoutS     int      `toml:"timeout_s"`
	IdleTimeoutS int      `toml:"idle_timeout_s"`
	// Tier: a step with a tier runs only in `gate --tier <tier>` (slow suites,
	// release builds). A card asks for it with `gate: <tier>` in front matter.
	Tier string `toml:"tier"`
	// Retries: a test that failed in the full run is re-run alone this many
	// times; if every run passes it is a flake, named in the receipt and the
	// record, and does not fail the step. 0 (default) never retries.
	Retries int `toml:"retries"`
	// MaxFlaky: more failures than this are not retried (default 3): many
	// failures at once are a broken build, not flakes.
	MaxFlaky int `toml:"max_flaky"`
	// Profile is the [red] profile whose command re-runs one test.
	Profile string `toml:"profile"`
	// External: the step depends on state outside the tree (an advisory
	// database, the network). Recorded for a card, a failure that the card's
	// anchor fails too is shown as `name=N(base)` and does not block.
	External bool `toml:"external"`
	// Parallel: consecutive steps with parallel = true run concurrently in one
	// wave; any step with parallel = false acts as a sequential barrier.
	Parallel bool `toml:"parallel"`
}

// RedConfig says how to run one selection of tests. [red] is the default
// runner; [red.profile.<name>] declares more for polyglot repositories.
type RedConfig struct {
	Runner       string            `toml:"runner"`
	Command      []string          `toml:"command"`
	Cwd          string            `toml:"cwd"`
	Link         []string          `toml:"link"`
	Env          map[string]string `toml:"env"`
	TimeoutS     int               `toml:"timeout_s"`
	IdleTimeoutS int               `toml:"idle_timeout_s"`
	Repeat       int               `toml:"repeat"`
	RefPrefix    string            `toml:"ref_prefix"`
	// Lockfiles: when a snapshot's copy differs from the working tree's, the
	// linked dependencies were installed for other code. With Prepare, the
	// worktree installs its own instead of linking; without, keel warns.
	Lockfiles []string `toml:"lockfiles"`
	Prepare   []string `toml:"prepare"`
	// custom runner only
	SelectedRe string `toml:"selected_re"`
	FailedRe   string `toml:"failed_re"`
	InvalidRe  string `toml:"invalid_re"`
	RedExit    []int  `toml:"red_exit"`

	Profile map[string]RedConfig `toml:"profile"`
}

type TestsSection struct {
	Paths       []string `toml:"paths"`
	InlinePaths []string `toml:"inline_paths"`
	// InlineMarker: a regex for the line that opens an inline test region in
	// inline_paths (Rust: `#\[cfg\(test\)\]`). Unset, the whole file counts.
	InlineMarker       string   `toml:"inline_marker"`
	AssertPatterns     []string `toml:"assert_patterns"`
	SkipPatterns       []string `toml:"skip_patterns"`
	SuspiciousPatterns []string `toml:"suspicious_patterns"`
}

type GuardSection struct {
	Base string `toml:"base"`
}

type DocsSection struct {
	Agents             string   `toml:"agents"`
	AgentsMaxLines     int      `toml:"agents_max_lines"`
	Playbook           string   `toml:"playbook"`
	PlaybookMaxRules   int      `toml:"playbook_max_rules"`
	Progress           string   `toml:"progress"`
	Plan               string   `toml:"plan"`
	DecisionsHeading   string   `toml:"decisions_heading"`
	Invariants         string   `toml:"invariants"`
	Fixtures           string   `toml:"fixtures"`
	Glossary           string   `toml:"glossary"`
	GlossarySourceDirs []string `toml:"glossary_source_dirs"`
	LinkExclude        []string `toml:"link_exclude"`
	// Historical documents are records of their day (research notes, closed
	// cards). A link in one whose target has since moved is followed through
	// git's renames instead of demanding the record be rewritten.
	Historical []string `toml:"historical"`
	MapFiles   []string `toml:"map_files"`
}

// SyncSection: evidence (refs/keel/*) is shared through a git remote.
type SyncSection struct {
	// Remote is where `keel sync` and the pre-push hook exchange evidence
	// (default: origin).
	Remote string `toml:"remote"`
	// Auto: the pre-push hook also pushes the evidence for what is being
	// pushed (default true). It never blocks a push.
	Auto *bool `toml:"auto"`
	// TimeoutS limits each git network transfer in sync and pre-push
	// (default 120s; explicit 0 = unlimited), so a stalled remote never hangs push.
	TimeoutS int `toml:"timeout_s"`
}

type MutateSection struct {
	Command []string `toml:"command"`
}

// CacheSection governs automatic and manual pruning of .keel/cache.
type CacheSection struct {
	// MaxAgeDays evicts top-level entries in .keel/cache untouched for longer
	// than this many days (default 14; explicit 0 = unlimited).
	MaxAgeDays int `toml:"max_age_days"`
	// MaxSizeMB caps total .keel/cache disk usage by evicting oldest-modified
	// entries first (default 10240 = 10 GiB; explicit 0 = unlimited).
	MaxSizeMB int `toml:"max_size_mb"`
	// Keep lists top-level entry names in .keel/cache protected from automatic
	// pruning (e.g. ["bin"] for pinned helper binaries).
	Keep []string `toml:"keep"`
}

// WorktreeSection configures `keel worktree add`. keel never guesses stack
// directories (such as target/ or node_modules/); a project opts in here.
type WorktreeSection struct {
	// Seed lists repo-relative directories or files to copy-on-write clone
	// from the current worktree into a newly created one.
	Seed []string `toml:"seed"`
}

type BoundarySection struct {
	Rule []BoundaryRule `toml:"rule"`
}

type BoundaryRule struct {
	Name   string   `toml:"name"`
	Paths  []string `toml:"paths"`
	Except []string `toml:"except"`
	Forbid []string `toml:"forbid"`
}

const configFile = "keel.toml"

// LoadConfig reads keel.toml. Unknown keys are an error: a misspelt key is a
// check that silently does not run, and keel fails closed.
func LoadConfig(root string) (*Config, error) {
	cfg := &Config{}
	path := filepath.Join(root, configFile)
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%s not found in %s (run `keel init` or `keel adopt`)", configFile, root)
		}
		return nil, err
	}
	md, err := toml.Decode(string(data), cfg)
	if err != nil {
		return nil, fmt.Errorf("%s: %v", configFile, err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, 0, len(undecoded))
		for _, k := range undecoded {
			keys = append(keys, k.String())
		}
		sort.Strings(keys)
		return nil, fmt.Errorf("%s: unknown key(s) %s; a misspelt key is a check that never runs", configFile, strings.Join(keys, ", "))
	}
	// Resolve timeouts before profile inheritance so omitted fields get safe
	// defaults while an explicit `= 0` in keel.toml disables that timeout.
	cfg.resolveTimeouts(string(data))
	// A profile inherits every field it does not set. IsDefined tells "set to
	// empty" apart from "not set", so a profile can clear an inherited list.
	for name, p := range cfg.Red.Profile {
		cfg.Red.Profile[name] = mergeProfile(cfg.Red, p, func(field string) bool {
			return md.IsDefined("red", "profile", name, field)
		})
	}
	cfg.applyDefaults()
	return cfg, nil
}

func mergeProfile(base, p RedConfig, set func(string) bool) RedConfig {
	out := base
	out.Profile = nil
	if set("runner") {
		out.Runner = p.Runner
	}
	if set("command") {
		out.Command = p.Command
	}
	if set("cwd") {
		out.Cwd = p.Cwd
	}
	if set("link") {
		out.Link = p.Link
	}
	if set("env") {
		out.Env = p.Env
	}
	if set("timeout_s") {
		out.TimeoutS = p.TimeoutS
	}
	if set("idle_timeout_s") {
		out.IdleTimeoutS = p.IdleTimeoutS
	}
	if set("repeat") {
		out.Repeat = p.Repeat
	}
	if set("selected_re") {
		out.SelectedRe = p.SelectedRe
	}
	if set("failed_re") {
		out.FailedRe = p.FailedRe
	}
	if set("invalid_re") {
		out.InvalidRe = p.InvalidRe
	}
	if set("red_exit") {
		out.RedExit = p.RedExit
	}
	if set("ref_prefix") {
		out.RefPrefix = p.RefPrefix
	}
	if set("lockfiles") {
		out.Lockfiles = p.Lockfiles
	}
	if set("prepare") {
		out.Prepare = p.Prepare
	}
	return out
}

func orStr(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

const (
	defaultTimeoutS     = 1800
	defaultIdleTimeoutS = 600
	defaultSyncTimeoutS = 120
)

func (c *Config) resolveTimeouts(text string) {
	var raw struct {
		Gate struct {
			TimeoutS     *int `toml:"timeout_s"`
			IdleTimeoutS *int `toml:"idle_timeout_s"`
			Step         []struct {
				TimeoutS     *int `toml:"timeout_s"`
				IdleTimeoutS *int `toml:"idle_timeout_s"`
			} `toml:"step"`
		} `toml:"gate"`
		Red struct {
			TimeoutS     *int `toml:"timeout_s"`
			IdleTimeoutS *int `toml:"idle_timeout_s"`
		} `toml:"red"`
		Sync struct {
			TimeoutS *int `toml:"timeout_s"`
		} `toml:"sync"`
		Cache struct {
			MaxAgeDays *int `toml:"max_age_days"`
			MaxSizeMB  *int `toml:"max_size_mb"`
		} `toml:"cache"`
	}
	_, _ = toml.Decode(text, &raw)

	if raw.Red.TimeoutS == nil {
		c.Red.TimeoutS = defaultTimeoutS
	}
	if raw.Red.IdleTimeoutS == nil {
		c.Red.IdleTimeoutS = defaultIdleTimeoutS
	}
	if raw.Sync.TimeoutS == nil {
		c.Sync.TimeoutS = defaultSyncTimeoutS
	}
	if raw.Cache.MaxAgeDays == nil {
		c.Cache.MaxAgeDays = defaultCacheMaxAgeDays
	}
	if raw.Cache.MaxSizeMB == nil {
		c.Cache.MaxSizeMB = defaultCacheMaxSizeMB
	}

	gateTimeout := defaultTimeoutS
	if raw.Gate.TimeoutS != nil {
		gateTimeout = *raw.Gate.TimeoutS
	}
	gateIdle := defaultIdleTimeoutS
	if raw.Gate.IdleTimeoutS != nil {
		gateIdle = *raw.Gate.IdleTimeoutS
	}
	c.Gate.TimeoutS = gateTimeout
	c.Gate.IdleTimeoutS = gateIdle

	for i := range c.Gate.Step {
		if i < len(raw.Gate.Step) && raw.Gate.Step[i].TimeoutS != nil {
			c.Gate.Step[i].TimeoutS = *raw.Gate.Step[i].TimeoutS
		} else {
			c.Gate.Step[i].TimeoutS = gateTimeout
		}
		if i < len(raw.Gate.Step) && raw.Gate.Step[i].IdleTimeoutS != nil {
			c.Gate.Step[i].IdleTimeoutS = *raw.Gate.Step[i].IdleTimeoutS
		} else {
			c.Gate.Step[i].IdleTimeoutS = gateIdle
		}
	}
}

func (c *Config) applyDefaults() {
	c.Paths.Tasks = orStr(c.Paths.Tasks, "docs/tasks")
	c.Paths.LegacyManifest = orStr(c.Paths.LegacyManifest, "docs/tasks/legacy.txt")
	c.Guard.Base = orStr(c.Guard.Base, "main")
	c.Sync.Remote = orStr(c.Sync.Remote, "origin")
	d := &c.Docs
	d.Agents = orStr(d.Agents, "AGENTS.md")
	d.Playbook = orStr(d.Playbook, "docs/PLAYBOOK.md")
	d.Progress = orStr(d.Progress, "docs/PROGRESS.md")
	d.Plan = orStr(d.Plan, "PLAN.md")
	d.DecisionsHeading = orStr(d.DecisionsHeading, "决策记录")
	d.Invariants = orStr(d.Invariants, "docs/INVARIANTS.md")
	d.Fixtures = orStr(d.Fixtures, "docs/FIXTURES.md")
	d.Glossary = orStr(d.Glossary, "CONTEXT.md")
	if d.AgentsMaxLines == 0 {
		d.AgentsMaxLines = 150
	}
	if d.PlaybookMaxRules == 0 {
		d.PlaybookMaxRules = 120
	}
	for i := range c.Gate.Step {
		if c.Gate.Step[i].MaxFlaky == 0 {
			c.Gate.Step[i].MaxFlaky = 3
		}
	}
	fill := func(r *RedConfig) {
		r.Cwd = orStr(r.Cwd, ".")
		r.RefPrefix = orStr(r.RefPrefix, "refs/keel/red/")
		if r.Repeat == 0 {
			r.Repeat = 1
		}
	}
	fill(&c.Red)
	for name, p := range c.Red.Profile {
		fill(&p)
		c.Red.Profile[name] = p
	}
}

// RedFor returns the runner settings a claim selects with RED(<profile>).
func (c *Config) RedFor(profile string) (RedConfig, error) {
	if profile == "" {
		base := c.Red
		base.Profile = nil
		return base, nil
	}
	p, ok := c.Red.Profile[profile]
	if !ok {
		names := make([]string, 0, len(c.Red.Profile))
		for n := range c.Red.Profile {
			names = append(names, n)
		}
		sort.Strings(names)
		declared := "none"
		if len(names) > 0 {
			declared = strings.Join(names, ", ")
		}
		return RedConfig{}, fmt.Errorf("unknown RED profile `%s`; declared: %s", profile, declared)
	}
	return p, nil
}

// StepNames lists the gate steps a receipt must cover, in order: the steps
// without a tier, plus those of the given tiers.
func (c *Config) StepNames(tiers ...string) []string {
	out := make([]string, 0, len(c.Gate.Step))
	for _, s := range c.Gate.Step {
		if s.Tier == "" || contains(tiers, s.Tier) {
			out = append(out, s.Name)
		}
	}
	return out
}

// Tiers lists the declared gate tiers.
func (c *Config) Tiers() []string {
	var out []string
	for _, s := range c.Gate.Step {
		if s.Tier != "" && !contains(out, s.Tier) {
			out = append(out, s.Tier)
		}
	}
	return out
}
