package keel

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

// Reading history in bulk. The pre-commit hook judges every card, and a
// process per card (`git log` for its freeze point, `git show` for its text
// in a parent) made a commit in a 300-card repository take over 20 seconds.
// The same questions are answered here with one history walk per directory
// and one long-lived `git cat-file --batch`, so the cost of a commit stops
// growing with the number of cards. The answers are the same as before.

// ---- blobs: one cat-file process per repository

type catFile struct {
	mu  sync.Mutex
	in  io.WriteCloser
	out *bufio.Reader
	bad bool
}

var (
	catMu    sync.Mutex
	catFiles = map[string]*catFile{}
)

func catFileFor(root string) *catFile {
	catMu.Lock()
	defer catMu.Unlock()
	if c, ok := catFiles[root]; ok {
		return c
	}
	c := &catFile{}
	cmd := exec.Command("git", "cat-file", "--batch")
	cmd.Dir = root
	configureChildProc(cmd)
	in, err1 := cmd.StdinPipe()
	out, err2 := cmd.StdoutPipe()
	if err1 != nil || err2 != nil || cmd.Start() != nil {
		c.bad = true
	} else {
		c.in, c.out = in, bufio.NewReader(out)
	}
	catFiles[root] = c
	return c
}

// blob reads sha:path. ok=false when it does not exist or is not a file.
// Only an immutable full sha is asked this way: a symbolic name would be
// resolved once by the long-lived process and could go stale.
func (c *catFile) blob(sha, p string) (text string, ok, answered bool) {
	if c.bad || strings.ContainsAny(p, "\n") {
		return "", false, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, err := fmt.Fprintf(c.in, "%s:%s\n", sha, p); err != nil {
		c.bad = true
		return "", false, false
	}
	head, err := c.out.ReadString('\n')
	if err != nil {
		c.bad = true
		return "", false, false
	}
	f := strings.Fields(head)
	if len(f) != 3 { // "<spec> missing" or "<spec> ambiguous"
		return "", false, true
	}
	size, err := strconv.Atoi(f[2])
	if err != nil {
		c.bad = true
		return "", false, false
	}
	buf := make([]byte, size+1) // content and its trailing newline
	if _, err := io.ReadFull(c.out, buf); err != nil {
		c.bad = true
		return "", false, false
	}
	if f[1] != "blob" {
		return "", false, true
	}
	return string(buf[:size]), true, true
}

func gitShow(root, sha, p string) (string, bool) {
	if fullSHA.MatchString(sha) {
		if text, ok, answered := catFileFor(root).blob(sha, p); answered {
			return text, ok
		}
	}
	r, err := Run(root, nil, 0, "", "git", "show", sha+":"+p)
	if err != nil || r.Code != 0 {
		return "", false
	}
	return r.Stdout, true
}

// ---- freeze points: one history walk per directory

// freezePoints answers FirstCommitted for many cards with one history walk
// per directory. It is built for one check and dropped with it, so it never
// outlives the history it read.
type freezePoints struct {
	root string
	dirs map[string]*addIndex
}

type addIndex struct {
	first map[string]string // path -> the oldest commit that added it
	many  map[string]bool   // added more than once (deleted and re-added, or on two branches)
}

func newFreezePoints(root string) *freezePoints {
	return &freezePoints{root: root, dirs: map[string]*addIndex{}}
}

// under lists, for every path under dir, the commits that added it.
// --no-renames: a rename inside the directory must read as an add of the
// new path, exactly as a per-file `git log -- path` sees it.
func (fp *freezePoints) under(dir string) *addIndex {
	if ix, ok := fp.dirs[dir]; ok {
		return ix
	}
	var ix *addIndex
	if out, ok := Git(fp.root, "-c", "core.quotePath=false", "log", "--no-renames", "--diff-filter=A", "--format=@%H", "--name-only", "--", dir); ok {
		ix = &addIndex{first: map[string]string{}, many: map[string]bool{}}
		sha := ""
		for _, l := range lines(out) {
			switch {
			case strings.HasPrefix(l, "@"):
				sha = l[1:]
			case l != "" && sha != "":
				if _, seen := ix.first[l]; seen {
					ix.many[l] = true
				}
				ix.first[l] = sha // newest first: the last one seen is the oldest
			}
		}
	}
	fp.dirs[dir] = ix
	return ix
}

// FirstCommitted is the package-level FirstCommitted, answered from the
// directory's history. A path added more than once is asked about on its
// own: history simplification for one file and for its directory can take
// different sides of a merge.
func (fp *freezePoints) FirstCommitted(rel string) (sha, text string, ok bool, err error) {
	ix := fp.under(path.Dir(rel))
	if ix == nil || ix.many[rel] {
		return FirstCommitted(fp.root, rel)
	}
	if sha, ok = ix.first[rel]; !ok {
		return "", "", false, nil
	}
	return frozenText(fp.root, sha, rel)
}

// ---- commits: one cat-file --batch-check process per bulk operation

// commitResolver resolves many abbreviated commit ids with one scoped
// `git cat-file --batch-check` process instead of spawning `git rev-parse`
// per claim. Always Close() when done so no child outlives the operation.
type commitResolver struct {
	root  string
	cmd   *exec.Cmd
	in    io.WriteCloser
	out   *bufio.Reader
	bad   bool
	cache map[string]string // rev -> full sha, or "" when missing
}

func newCommitResolver(root string) *commitResolver {
	r := &commitResolver{root: root, cache: map[string]string{}}
	cmd := exec.Command("git", "cat-file", "--batch-check=%(objectname) %(objecttype)")
	cmd.Dir = root
	configureChildProc(cmd)
	in, err1 := cmd.StdinPipe()
	out, err2 := cmd.StdoutPipe()
	if err1 != nil || err2 != nil || cmd.Start() != nil {
		r.bad = true
		return r
	}
	r.cmd, r.in, r.out = cmd, in, bufio.NewReader(out)
	return r
}

func (r *commitResolver) Close() {
	if r.in != nil {
		_ = r.in.Close()
		r.in = nil
	}
	if r.cmd != nil {
		_ = r.cmd.Wait()
		r.cmd = nil
	}
}

func (r *commitResolver) Resolve(rev string) (string, bool) {
	if rev == "HEAD" {
		return ResolveCommit(r.root, rev)
	}
	if !hexRev.MatchString(rev) {
		return "", false
	}
	if sha, seen := r.cache[rev]; seen {
		return sha, sha != ""
	}
	if !r.bad {
		if _, err := fmt.Fprintf(r.in, "%s^{commit}\n", rev); err == nil {
			if line, err := r.out.ReadString('\n'); err == nil {
				f := strings.Fields(line)
				if len(f) == 2 && f[1] == "commit" && fullSHA.MatchString(f[0]) {
					r.cache[rev] = f[0]
					return f[0], true
				}
				r.cache[rev] = ""
				return "", false
			}
		}
		r.bad = true
	}
	sha, ok := ResolveCommit(r.root, rev)
	if ok {
		r.cache[rev] = sha
	} else {
		r.cache[rev] = ""
	}
	return sha, ok
}

// ---- refs: one for-each-ref scan per bulk retention audit

type refEntry struct {
	symref string
	oid    string
}

// refSnapshot answers RefStateOf for hundreds or thousands of retained commits
// with a single `git for-each-ref` call. Because `for-each-ref` omits dangling
// symbolic refs, any ref absent from its output is checked for a loose ref
// file (in the `files` ref backend) before falling back to RefStateOf.
type refSnapshot struct {
	root        string
	prefix      string
	entries     map[string]refEntry
	commonDir   string
	filesFormat bool
}

func newRefSnapshot(root, prefix string) *refSnapshot {
	rs := &refSnapshot{root: root, prefix: prefix, entries: map[string]refEntry{}}
	if out, ok := Git(root, "for-each-ref", "--format=%(refname)%00%(symref)%00%(objectname)", prefix); ok {
		for _, l := range lines(out) {
			if l == "" {
				continue
			}
			parts := strings.Split(l, "\x00")
			if len(parts) == 3 {
				rs.entries[parts[0]] = refEntry{symref: parts[1], oid: parts[2]}
			}
		}
	}
	if dir, ok := Git(root, "rev-parse", "--git-common-dir"); ok && dir != "" {
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(root, dir)
		}
		rs.commonDir = dir
	}
	if fmtOut, ok := Git(root, "rev-parse", "--show-ref-format"); !ok || fmtOut == "files" {
		// Older git versions without --show-ref-format only supported `files`.
		rs.filesFormat = true
	}
	return rs
}

func (rs *refSnapshot) StateOf(sha string) RefState {
	ref := rs.prefix + sha
	if e, ok := rs.entries[ref]; ok {
		if e.symref != "" || e.oid != sha {
			return RefConflict
		}
		return RefRetained
	}
	if rs.filesFormat && rs.commonDir != "" {
		if _, err := os.Lstat(filepath.Join(rs.commonDir, filepath.FromSlash(ref))); os.IsNotExist(err) {
			return RefMissing
		}
	}
	return RefStateOf(rs.root, rs.prefix, sha)
}
