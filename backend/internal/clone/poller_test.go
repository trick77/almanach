package clone

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/trick77/almanach/internal/gitrepo"
	"github.com/trick77/almanach/internal/secret"
	"github.com/trick77/almanach/internal/store"
	"github.com/trick77/ship/kit/waittest"
)

type fakeStore struct {
	mu      sync.Mutex
	sources []store.SourceRow
	jobs    []store.SyncJob
	offJobs map[string][]store.SourceRepo
	listed  map[string][]store.ListedRepo
	listErr map[string]string
	states  map[string]string
	heads   map[string]string
	branch  map[string]string
	errs    map[string]string
	// The baseline runs: what was queued, the newest and the documented.
	enqueued   []string
	enqueueErr error
	last       store.BaselineRun
	documented store.BaselineRun
	runErr     error
	failed     int
	retried    int
	docAsked   int
	pageAsked  int
	// page is the repository page, none when its scope is "".
	page store.Page
	// restyleDue is what RestyleState answers; restyleAsked is its questions
	// ("epoch failedBefore").
	restyleDue   bool
	restyleAsked []string
	// reasons is why each queued run was, by its id (len(enqueued)).
	reasons map[int64]store.RunReason
	// conflicts is what ApplyListing reports left out; listedAt whether a
	// listing's time was recorded, by key.
	conflicts []string
	elsewhere []string
	listedAt  map[string]bool
}

func newFakeStore() *fakeStore {
	return &fakeStore{listed: map[string][]store.ListedRepo{}, listErr: map[string]string{}, states: map[string]string{},
		heads: map[string]string{}, branch: map[string]string{}, errs: map[string]string{}}
}

func (f *fakeStore) Sources(context.Context) ([]store.SourceRow, error) { return f.sources, nil }
func (f *fakeStore) ApplyListing(_ context.Context, key string, l []store.ListedRepo) (store.ListingResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listed[key] = l
	return store.ListingResult{Added: len(l) - len(f.conflicts) - len(f.elsewhere), Conflicts: f.conflicts, Elsewhere: f.elsewhere}, nil
}
func (f *fakeStore) MarkSourceListed(_ context.Context, key, e string, listed bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listErr[key] = e
	if f.listedAt == nil {
		f.listedAt = map[string]bool{}
	}
	f.listedAt[key] = listed
	return nil
}
func (f *fakeStore) SyncJobs(context.Context) ([]store.SyncJob, error) { return f.jobs, nil }

// SourceRepos is every row of the source: its jobs' and the rows no job
// carries (missing ones), as the store answers it.
func (f *fakeStore) SourceRepos(_ context.Context, key string) ([]store.SourceRepo, error) {
	out := []store.SourceRepo{}
	for _, j := range f.jobs {
		if j.Source.ProjectKey == key {
			out = append(out, j.Repo)
		}
	}
	return append(out, f.offJobs[key]...), nil
}
func (f *fakeStore) MarkRepoSyncing(_ context.Context, _, slug string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.states[slug] = store.RepoSyncing
	return nil
}
func (f *fakeStore) MarkRepoReady(_ context.Context, _, slug, branch, head string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.states[slug], f.branch[slug], f.heads[slug], f.errs[slug] = store.RepoReady, branch, head, ""
	return nil
}
func (f *fakeStore) MarkRepoFailed(_ context.Context, _, slug, e string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.states[slug], f.errs[slug] = store.RepoFailed, e
	return nil
}

func (f *fakeStore) EnqueueRun(_ context.Context, key, slug, mode, trigger, base, commit string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.enqueueErr != nil {
		return 0, f.enqueueErr
	}
	f.enqueued = append(f.enqueued, strings.Join([]string{key, slug, mode, trigger, base, commit}, " "))
	return int64(len(f.enqueued)), nil
}
func (f *fakeStore) EnqueueRestyle(_ context.Context, key, slug, commit string, epoch int, _ bool) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.enqueueErr != nil {
		return 0, f.enqueueErr
	}
	f.enqueued = append(f.enqueued, strings.Join([]string{key, slug, store.RunRestyle, store.TriggerEpoch, commit, fmt.Sprint(epoch)}, " "))
	return int64(len(f.enqueued)), nil
}

// RestyleState answers restyleDue as the repository page's being due.
func (f *fakeStore) RestyleState(_ context.Context, _, _ string, e store.Epochs, failedBefore time.Time) (store.RestyleState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.restyleAsked = append(f.restyleAsked, fmt.Sprintf("%d/%d %s", e.Repo, e.Project, failedBefore.UTC().Format(time.RFC3339)))
	return store.RestyleState{RepoDue: f.restyleDue}, f.runErr
}

// SetRunReason records why run id was queued.
func (f *fakeStore) SetRunReason(_ context.Context, id int64, r store.RunReason) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.reasons == nil {
		f.reasons = map[int64]store.RunReason{}
	}
	f.reasons[id] = r
	return nil
}
func (f *fakeStore) RepoIDs(_ context.Context, key, slug string) (int64, int64, bool, error) {
	return idOf(key), idOf(key + "/" + slug), true, nil
}

// idOf is the fake's id for a name: stable, so a test can say where a
// clone lives without a store.
func idOf(name string) int64 { return int64(crc32.ChecksumIEEE([]byte(name)) % 100000) }

// dirOf is where the poller keeps key/slug's clone: by ids, under the
// fake's root.
func dirOf(key, slug string) string {
	return "/base/" + projectSeg(idOf(key)) + "/" + repoSeg(idOf(key+"/"+slug))
}

func (f *fakeStore) LastRun(context.Context, string, string) (store.BaselineRun, store.RunStreak, bool, error) {
	return f.last, store.RunStreak{Failed: f.failed, Retried: f.retried}, f.last.ID != 0, f.runErr
}
func (f *fakeStore) CurrentPage(context.Context, string, string, string) (store.Page, bool, error) {
	f.mu.Lock()
	f.pageAsked++
	f.mu.Unlock()
	return f.page, f.page.Scope != "", nil
}
func (f *fakeStore) DocumentedRun(context.Context, string, string) (store.BaselineRun, bool, error) {
	f.mu.Lock()
	f.docAsked++
	f.mu.Unlock()
	return f.documented, f.documented.ID != 0, f.runErr
}

// state reads a repo's state under the lock, for a test that polls while
// the poller runs.
func (f *fakeStore) state(slug string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.states[slug]
}

type fakeGit struct {
	origins  map[string]string // dir → origin ("" = no checkout)
	heads    map[string]string
	fetchErr map[string]error
	cloneErr map[string]error
	calls    []string
	access   []gitrepo.Access
	accessBy map[string]gitrepo.Access
	onClone  func(dir string)
}

func newFakeGit() *fakeGit {
	return &fakeGit{origins: map[string]string{}, heads: map[string]string{}, fetchErr: map[string]error{},
		cloneErr: map[string]error{}, accessBy: map[string]gitrepo.Access{}}
}

func (g *fakeGit) Dir(key, slug string) (string, error) {
	if !gitrepo.ValidSegment(key) || !gitrepo.ValidSegment(slug) {
		return "", gitrepo.ErrBadSegment
	}
	return "/base/" + key + "/" + slug, nil
}
func (g *fakeGit) OriginURL(_ context.Context, dir string) (string, error) {
	return g.origins[dir], nil
}
func (g *fakeGit) EnsureCloned(_ context.Context, dir, url string, a gitrepo.Access) error {
	g.access = append(g.access, a)
	g.accessBy[dir] = a
	if err := g.cloneErr[dir]; err != nil {
		return err
	}
	if g.origins[dir] == "" {
		g.calls = append(g.calls, "clone "+dir)
		g.origins[dir] = url
	}
	if g.onClone != nil {
		g.onClone(dir)
	}
	return nil
}
func (g *fakeGit) DefaultBranch(context.Context, string, gitrepo.Access) (string, error) {
	g.calls = append(g.calls, "default-branch")
	return "main", nil
}
func (g *fakeGit) Fetch(_ context.Context, dir, _ string, _ gitrepo.Access) error {
	g.calls = append(g.calls, "fetch "+dir)
	return g.fetchErr[dir]
}
func (g *fakeGit) HeadSHA(_ context.Context, dir, branch string) (string, error) {
	if h, ok := g.heads[dir+"@"+branch]; ok {
		return h, nil
	}
	return "", gitrepo.ErrBranchGone
}
func (g *fakeGit) ProjectDir(key string) (string, error) { return "/base/" + key, nil }
func (g *fakeGit) Remove(key, slug string) error {
	dir := "/base/" + key + "/" + slug
	g.calls = append(g.calls, "remove "+dir)
	delete(g.origins, dir)
	return nil
}
func (g *fakeGit) RemoveProject(key string) error {
	g.calls = append(g.calls, "remove-project /base/"+key)
	return nil
}

type fakeLister struct {
	repos []store.ListedRepo
	err   error
	seen  []gitrepo.Access
}

func (l *fakeLister) ListRepos(_ context.Context, _, _ string, a gitrepo.Access) ([]store.ListedRepo, error) {
	l.seen = append(l.seen, a)
	return l.repos, l.err
}

func testKey(t *testing.T) secret.Key {
	t.Helper()
	raw := make([]byte, secret.KeySize)
	k, err := secret.Parse(base64.StdEncoding.EncodeToString(raw))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func poller(s Store, g Git, l Lister, k secret.Key) *Poller {
	return New(Deps{Store: s, Git: g, Lister: l, Key: k, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
}

func job(key, slug, url, branch, head string, src store.ProjectSource) store.SyncJob {
	src.ProjectKey, src.ProjectID = key, idOf(key)
	return store.SyncJob{Source: src, Repo: store.SourceRepo{ProjectID: idOf(key), RepoID: idOf(key + "/" + slug), ProjectKey: key, Slug: slug,
		CloneURL: url, Branch: branch, HeadCommit: head, State: store.RepoPending}}
}

func TestCycle_ClonesResolvesFetchesMarksReady(t *testing.T) {
	s, g, l, k := newFakeStore(), newFakeGit(), &fakeLister{}, testKey(t)
	sealed, _ := k.Seal("tok")
	src := store.ProjectSource{Kind: store.SourceStatic, TokenAuth: store.TokenBasic, TokenUser: "me", TokenEnc: sealed}
	s.jobs = []store.SyncJob{job("tools", "cli", "https://x/cli.git", "", "", src)}
	g.heads[dirOf("tools", "cli")+"@main"] = "abc"

	if err := poller(s, g, l, k).CycleOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s.states["cli"] != store.RepoReady || s.branch["cli"] != "main" || s.heads["cli"] != "abc" {
		t.Fatalf("row after cycle: state=%s branch=%s head=%s", s.states["cli"], s.branch["cli"], s.heads["cli"])
	}
	want := "clone " + dirOf("tools", "cli") + ",default-branch,fetch " + dirOf("tools", "cli")
	if got := strings.Join(g.calls, ","); got != want {
		t.Fatalf("git calls = %s, want %s", got, want)
	}
	if len(g.access) != 1 || g.access[0].Token != "tok" || g.access[0].Auth != store.TokenBasic || g.access[0].User != "me" ||
		g.access[0].Origin != "https://x" {
		t.Fatalf("access handed to git = %+v", g.access)
	}
}

// A listed slug another repository had is left out by the store; the
// source's error says which, so the source page shows it.
func TestList_ReportsNameConflicts(t *testing.T) {
	s, g, k := newFakeStore(), newFakeGit(), testKey(t)
	s.conflicts = []string{"ui"}
	l := &fakeLister{repos: []store.ListedRepo{{Slug: "ui", CloneURL: "https://x/ui.git", ForgeID: 12}}}
	s.sources = []store.SourceRow{{ProjectSource: store.ProjectSource{ProjectKey: "SHOP", Kind: store.SourceBitbucket, Host: "https://x"}}}
	if err := poller(s, g, l, k).CycleOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(s.listErr["SHOP"], "ui") {
		t.Fatalf("listing error = %q, want the conflicting slug named", s.listErr["SHOP"])
	}
	s.elsewhere = []string{"wire"}
	if err := poller(s, g, l, k).CycleOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(s.listErr["SHOP"], "slug was another repository's: ui; left out, another source clones it already: wire") {
		t.Fatalf("listing error = %q, want both reasons named", s.listErr["SHOP"])
	}
	if !s.listedAt["SHOP"] {
		t.Error("an applied listing with conflicts did not record its time")
	}
}

// A token reaches one host. A static folder whose rows span several hosts
// (from before the API kept them on one; a missing row counts, as in the
// API) and a Bitbucket row off the source's host go anonymous: a public
// repository still syncs, a private one fails naming why the token was
// withheld. The source host on its default port is the same host.
func TestCycle_TokenOnlyToItsOrigin(t *testing.T) {
	s, g, l, k := newFakeStore(), newFakeGit(), &fakeLister{}, testKey(t)
	sealed, _ := k.Seal("tok")
	static := store.ProjectSource{Kind: store.SourceStatic, TokenAuth: store.TokenBasic, TokenEnc: sealed}
	bb := store.ProjectSource{Kind: store.SourceBitbucket, Host: "https://forge.example.invalid", TokenAuth: store.TokenBearer, TokenEnc: sealed}
	anon := store.ProjectSource{Kind: store.SourceStatic, TokenAuth: store.TokenBasic}
	s.jobs = []store.SyncJob{
		job("mixed", "pub", "https://github.com/acme/pub.git", "main", "", static),
		job("mixed", "priv", "https://gitlab.com/acme/priv.git", "main", "", static),
		job("hidden", "h", "https://github.com/acme/h.git", "main", "", static),
		job("SHOP", "off", "https://elsewhere.example.invalid/scm/shop/off.git", "main", "", bb),
		job("SHOP", "ui", "https://FORGE.example.invalid:443/scm/shop/ui.git", "main", "", bb),
		job("open", "c", "https://github.com/acme/c.git", "main", "", anon),
		job("open", "d", "https://gitlab.com/acme/d.git", "main", "", anon),
	}
	// hidden's other host is on a missing row, which no job carries.
	s.offJobs = map[string][]store.SourceRepo{"hidden": {{ProjectKey: "hidden", Slug: "gone", CloneURL: "https://gitlab.com/acme/gone.git", State: store.RepoMissing}}}
	authFailed := errors.New("git clone: exit status 128: fatal: could not read Username")
	g.cloneErr[dirOf("mixed", "priv")] = authFailed
	g.cloneErr[dirOf("SHOP", "off")] = authFailed
	for _, dir := range []string{dirOf("mixed", "pub"), dirOf("hidden", "h"), dirOf("SHOP", "ui"), dirOf("open", "c"), dirOf("open", "d")} {
		g.heads[dir+"@main"] = "abc"
	}
	if err := poller(s, g, l, k).CycleOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	for slug, want := range map[string]string{
		"priv": "token withheld: the folder's repositories are on several hosts (https://github.com, https://gitlab.com); git clone",
		"off":  "token withheld: clone URL is on https://elsewhere.example.invalid, the source's token belongs to https://forge.example.invalid; git clone",
	} {
		if s.states[slug] != store.RepoFailed || !strings.Contains(s.errs[slug], want) {
			t.Errorf("%s: %s %q, want failed with %q", slug, s.states[slug], s.errs[slug], want)
		}
	}
	for _, slug := range []string{"pub", "h", "ui", "c", "d"} {
		if s.states[slug] != store.RepoReady {
			t.Errorf("%s: %s %q, want ready", slug, s.states[slug], s.errs[slug])
		}
	}
	for dir, a := range g.accessBy {
		withToken := dir == dirOf("SHOP", "ui")
		if (a.Token != "") != withToken {
			t.Errorf("%s: token handed to git = %v, want %v", dir, a.Token != "", withToken)
		}
	}
	if a := g.accessBy[dirOf("SHOP", "ui")]; a.Origin != "https://forge.example.invalid" {
		t.Errorf("ui bound to %q", a.Origin)
	}
}

func TestCycle_ReclonesOnOriginMismatch_AndRecordsFailures(t *testing.T) {
	s, g, l, k := newFakeStore(), newFakeGit(), &fakeLister{}, testKey(t)
	src := store.ProjectSource{Kind: store.SourceStatic, TokenAuth: store.TokenBasic}
	s.jobs = []store.SyncJob{
		job("tools", "moved", "https://svc-user@x/new.git", "main", "old", src),
		job("tools", "broken", "https://x/broken.git", "main", "", src),
		job("tools", "gone", "https://x/gone.git", "develop", "", src),
		job("tools", "fine", "https://x/fine.git", "main", "abc", src),
	}
	g.origins[dirOf("tools", "moved")] = "https://x/old.git"
	g.heads[dirOf("tools", "moved")+"@main"] = "new"
	g.fetchErr[dirOf("tools", "broken")] = errors.New("git fetch: exit status 128: fatal: unable to access")
	g.origins[dirOf("tools", "gone")] = "https://x/gone.git"
	g.origins[dirOf("tools", "fine")] = "https://x/fine.git"
	g.heads[dirOf("tools", "fine")+"@main"] = "abc"

	var logged bytes.Buffer
	p := New(Deps{Store: s, Git: g, Lister: l, Key: k, Log: slog.New(slog.NewTextHandler(&logged, nil))})
	if err := p.CycleOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	calls := strings.Join(g.calls, ",")
	if !strings.Contains(calls, "remove "+dirOf("tools", "moved")+",clone "+dirOf("tools", "moved")) {
		t.Fatalf("mismatch did not re-clone: %s", calls)
	}
	// A listed clone URL may carry the forge's user: never in the log.
	if strings.Contains(logged.String(), "svc-user") {
		t.Fatalf("clone URL's user logged: %s", logged.String())
	}
	if s.states["moved"] != store.RepoReady || s.heads["moved"] != "new" {
		t.Fatalf("moved: %s %s", s.states["moved"], s.heads["moved"])
	}
	if s.states["broken"] != store.RepoFailed || !strings.Contains(s.errs["broken"], "unable to access") {
		t.Fatalf("broken: %s %q", s.states["broken"], s.errs["broken"])
	}
	if s.states["gone"] != store.RepoFailed || !strings.Contains(s.errs["gone"], "not found on the remote") {
		t.Fatalf("gone: %s %q", s.states["gone"], s.errs["gone"])
	}
	// The cycle went on past the failures.
	if s.states["fine"] != store.RepoReady {
		t.Fatalf("fine after failures: %s", s.states["fine"])
	}
}

// A sync that panics is its repository's failure, on its row; the cycle
// goes on and the process stays up.
func TestCycle_PanicFailsTheRepo(t *testing.T) {
	s, g, l, k := newFakeStore(), newFakeGit(), &fakeLister{}, testKey(t)
	src := store.ProjectSource{Kind: store.SourceStatic}
	s.jobs = []store.SyncJob{job("tools", "bad", "https://x/bad.git", "main", "", src), job("tools", "fine", "https://x/fine.git", "main", "", src)}
	g.heads[dirOf("tools", "fine")+"@main"] = "abc"
	g.onClone = func(dir string) {
		if dir == dirOf("tools", "bad") {
			panic("boom")
		}
	}
	if err := poller(s, g, l, k).CycleOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s.states["bad"] != store.RepoFailed || !strings.Contains(s.errs["bad"], "panicked: boom") {
		t.Errorf("bad: %s %q, want failed with the panic", s.states["bad"], s.errs["bad"])
	}
	if s.states["fine"] != store.RepoReady {
		t.Errorf("fine after a panic: %s", s.states["fine"])
	}
}

func TestCycle_ListsBitbucketSources(t *testing.T) {
	s, g, k := newFakeStore(), newFakeGit(), testKey(t)
	sealed, _ := k.Seal("pat")
	s.sources = []store.SourceRow{
		{ProjectSource: store.ProjectSource{ProjectKey: "SHOP", Kind: store.SourceBitbucket, Host: "https://forge.example.invalid", TokenAuth: store.TokenBearer, TokenEnc: sealed}},
		{ProjectSource: store.ProjectSource{ProjectKey: "tools", Kind: store.SourceStatic, TokenAuth: store.TokenBasic}},
	}
	l := &fakeLister{repos: []store.ListedRepo{{Slug: "ui", CloneURL: "https://forge.example.invalid/scm/shop/ui.git"}}}
	if err := poller(s, g, l, k).CycleOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(l.seen) != 1 || l.seen[0].Token != "pat" || l.seen[0].Auth != store.TokenBearer || l.seen[0].Origin != "https://forge.example.invalid" {
		t.Fatalf("lister saw %+v, want one bearer call for SHOP only", l.seen)
	}
	if len(s.listed["SHOP"]) != 1 || s.listErr["SHOP"] != "" {
		t.Fatalf("listing not applied: %+v err=%q", s.listed, s.listErr["SHOP"])
	}
	if _, ok := s.listed["tools"]; ok {
		t.Fatal("static source was listed")
	}

	l.err = errors.New("list repositories: GET /rest/api/1.0/projects/SHOP/repos: 401")
	if err := poller(s, g, l, k).CycleOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(s.listErr["SHOP"], "401") {
		t.Fatalf("listing failure not recorded: %q", s.listErr["SHOP"])
	}
}

func TestCycle_TokenWithoutKeyFailsTheRepo(t *testing.T) {
	s, g, l := newFakeStore(), newFakeGit(), &fakeLister{}
	src := store.ProjectSource{Kind: store.SourceStatic, TokenAuth: store.TokenBasic, TokenEnc: []byte("sealed-elsewhere")}
	s.jobs = []store.SyncJob{job("tools", "cli", "https://x/cli.git", "main", "", src)}
	if err := poller(s, g, l, secret.Key{}).CycleOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s.states["cli"] != store.RepoFailed || !strings.Contains(s.errs["cli"], "BACKEND_SOURCE_TOKEN_KEY") {
		t.Fatalf("cli: %s %q", s.states["cli"], s.errs["cli"])
	}
	if len(g.calls) != 0 {
		t.Fatalf("git was called without a usable token: %v", g.calls)
	}
}

func TestRemove_SkipsTheRowInTheRunningCycle(t *testing.T) {
	s, g, l, k := newFakeStore(), newFakeGit(), &fakeLister{}, testKey(t)
	src := store.ProjectSource{Kind: store.SourceStatic, TokenAuth: store.TokenBasic}
	s.jobs = []store.SyncJob{job("tools", "a", "https://x/a.git", "main", "", src), job("tools", "b", "https://x/b.git", "main", "", src)}
	g.heads[dirOf("tools", "a")+"@main"] = "aaa"
	g.heads[dirOf("tools", "b")+"@main"] = "bbb"
	p := poller(s, g, l, k)
	// b is removed while the cycle works on a (inside the disk lock, as a
	// real Remove would be once it got the lock): the cycle, which listed
	// b before, must skip it rather than clone it back.
	g.onClone = func(dir string) {
		if dir == dirOf("tools", "a") {
			p.removed[projectSeg(idOf("tools"))+"/"+repoSeg(idOf("tools/b"))] = true
		}
	}
	if err := p.CycleOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s.states["a"] != store.RepoReady {
		t.Fatalf("a: %s", s.states["a"])
	}
	if _, touched := s.states["b"]; touched || strings.Contains(strings.Join(g.calls, ","), dirOf("tools", "b")) {
		t.Fatalf("b was synced after its removal: states=%v calls=%v", s.states, g.calls)
	}
	// Remove during a sync waits for the disk lock.
	done := make(chan struct{})
	p.disk.Lock()
	go func() {
		_ = p.Remove(idOf("tools"), idOf("tools/a"))
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("Remove did not wait for the disk lock")
	case <-time.After(50 * time.Millisecond):
	}
	p.disk.Unlock()
	<-done
	if !strings.Contains(strings.Join(g.calls, ","), "remove "+dirOf("tools", "a")) {
		t.Fatalf("remove not forwarded: %v", g.calls)
	}
}

func TestStartNudgeStop(t *testing.T) {
	s, g, l, k := newFakeStore(), newFakeGit(), &fakeLister{}, testKey(t)
	src := store.ProjectSource{Kind: store.SourceStatic, TokenAuth: store.TokenBasic}
	s.jobs = []store.SyncJob{job("tools", "cli", "https://x/cli.git", "main", "", src)}
	g.heads[dirOf("tools", "cli")+"@main"] = "abc"
	var logs bytes.Buffer
	p := New(Deps{Store: s, Git: g, Lister: l, Key: k, FirstDelay: time.Hour, Log: slog.New(slog.NewTextHandler(&logs, nil))})
	// Runs after the Stop below: the loop no longer writes logs.
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("cli: state %q, log:\n%s", s.state("cli"), logs.String())
		}
	})
	p.Start(context.Background())
	t.Cleanup(p.Stop)
	p.Nudge()
	waittest.For(t, "the nudge's cycle leaving cli ready", func() bool { return s.state("cli") == store.RepoReady })
	p.Stop()
	p.Stop() // idempotent
}
