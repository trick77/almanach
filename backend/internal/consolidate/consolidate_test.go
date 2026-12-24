package consolidate

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/trick77/almanach/internal/config"
	"github.com/trick77/almanach/internal/diagram"
	"github.com/trick77/almanach/internal/gitrepo"
	"github.com/trick77/almanach/internal/inference"
	"github.com/trick77/almanach/internal/prompts"
	"github.com/trick77/almanach/internal/store"
	"github.com/trick77/ship/kit/waittest"
	"github.com/trick77/toolkit/llmwire"
)

var (
	limits   = config.Limits{DiagramMaxNodes: 4, DiagramMaxEdges: 3, MaxDiagrams: 1}
	mergedAt = time.Date(2026, 10, 20, 10, 0, 0, 0, time.UTC)
	older    = time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
)

// fakeStore is the worker's store in memory: pages by scope|project|repo,
// a queue popped oldest-first, every write recorded.
type fakeStore struct {
	queue    []store.QueuedNote
	queueErr error
	// popped is the note NextQueued took last, the first of QueuedBatch's
	// answer; batchErr fails QueuedBatch.
	popped   store.QueuedNote
	batchErr error
	// repoProblems is the repository's problem areas a fold of bugfix
	// notes reads; repoProblemsErr fails the read.
	repoProblems    []store.RepoProblem
	repoProblemsErr error
	problemsUntil   time.Time
	markErr         error
	deferErr        error
	// deferReplaced answers a defer as for a note delivered again.
	deferReplaced bool
	attempts      map[string]int
	pages         map[string]store.Page
	marked        []string
	// deliveries are the delivery ids the marks and defers named, in order.
	deliveries  []string
	revisions   []store.NewRevision
	calls       []store.LLMCall
	nextQueuedN int
	revisionErr error
	// projectRevisionErr fails the project page's writes alone;
	// projectPanic panics on the project page's id read.
	projectRevisionErr error
	projectPanic       bool
	pageErr            error
	callErr            error
	insertCallID       int64
	// history is every statement id a page ever used beyond the current
	// page and the revisions written in the test: what NextStatementID
	// reads off the revisions table.
	history map[string][]string
	// repoCount is each project's source repositories (none: 0); countErr
	// fails the read.
	repoCount map[string]int
	countErr  error
	// failed is the notes the call failed on, by key, with the reason;
	// failErr fails the mark. requeued is every repository whose failed
	// notes were put back; requeueErr fails that.
	failed     map[string]string
	failErr    error
	requeued   []string
	requeueErr error
	agedCalls  int
	// callAt is when every recorded call was made, for Spent; spentErr
	// fails that read.
	callAt   time.Time
	spentErr error
	// pause is the queue's pause; pauseErr fails its read.
	pause    *store.Pause
	pauseErr error
}

func (f *fakeStore) SourceRepoCount(_ context.Context, key string) (int, error) {
	return f.repoCount[key], f.countErr
}

func (f *fakeStore) NextStatementID(_ context.Context, scope, project, repo string) (int, error) {
	if scope == store.ScopeProject && f.projectPanic {
		panic("boom")
	}
	n := 1
	bump := func(id string) {
		var v int
		if _, err := fmt.Sscanf(id, "s%d", &v); err == nil && v >= n {
			n = v + 1
		}
	}
	for _, id := range f.history[pageKey(scope, project, repo)] {
		bump(id)
	}
	for _, s := range f.pages[pageKey(scope, project, repo)].Statements {
		bump(s.ID)
	}
	for _, r := range f.revisions {
		if r.Scope == scope && r.ProjectKey == project && r.RepoSlug == repo {
			for _, s := range r.Statements {
				bump(s.ID)
			}
		}
	}
	return n, nil
}

func newFakeStore() *fakeStore {
	return &fakeStore{pages: map[string]store.Page{}, insertCallID: 77}
}

func pageKey(scope, project, repo string) string { return scope + "|" + project + "|" + repo }

func (f *fakeStore) NextQueued(_ context.Context, dueBefore time.Time) (store.QueuedNote, bool, error) {
	f.nextQueuedN++
	if f.queueErr != nil {
		return store.QueuedNote{}, false, f.queueErr
	}
	// A note a batch folded and marked is off the queue, as in the store.
	for len(f.queue) > 0 && f.done(f.queue[0]) {
		f.queue = f.queue[1:]
	}
	if len(f.queue) == 0 || f.queue[0].ReceivedAt.After(dueBefore) {
		return store.QueuedNote{}, false, nil
	}
	q := f.queue[0]
	f.queue = f.queue[1:]
	f.popped = q
	return q, true, nil
}

// done reports whether a note was marked or failed.
func (f *fakeStore) done(q store.QueuedNote) bool {
	k := pageKey(q.ProjectKey, q.RepoSlug, strconv.Itoa(q.PRID))
	_, failed := f.failed[k]
	return failed || slices.Contains(f.marked, k)
}

// QueuedBatch is the note NextQueued last took and every queued note of
// its repository, in merge order, those marked or failed left out; the
// fake's queue keeps them, as the store does until a mark.
func (f *fakeStore) QueuedBatch(_ context.Context, project, repo string) ([]store.QueuedNote, error) {
	if f.batchErr != nil {
		return nil, f.batchErr
	}
	var out []store.QueuedNote
	for _, q := range append([]store.QueuedNote{f.popped}, f.queue...) {
		if q.ProjectKey == project && q.RepoSlug == repo && !f.done(q) {
			out = append(out, q)
		}
	}
	slices.SortStableFunc(out, func(a, b store.QueuedNote) int { return a.MergedAt.Compare(b.MergedAt) })
	return out, nil
}

func (f *fakeStore) RepoProblems(_ context.Context, _, _ string, until time.Time) ([]store.RepoProblem, error) {
	f.problemsUntil = until
	return f.repoProblems, f.repoProblemsErr
}

func (f *fakeStore) MarkConsolidated(_ context.Context, project, repo string, prID int, delivery string) error {
	f.deliveries = append(f.deliveries, delivery)
	if f.markErr != nil {
		return f.markErr
	}
	f.marked = append(f.marked, pageKey(project, repo, strconv.Itoa(prID)))
	return nil
}

// MarkFoldFailed records the failed note with its reason; RequeueFailed
// clears the repository's failed notes under the bound and counts them.
func (f *fakeStore) MarkFoldFailed(_ context.Context, project, repo string, prID int, delivery, reason string, count bool) (int, error) {
	f.deliveries = append(f.deliveries, delivery)
	if f.failErr != nil {
		return 0, f.failErr
	}
	if f.failed == nil {
		f.failed = map[string]string{}
	}
	k := pageKey(project, repo, strconv.Itoa(prID))
	f.failed[k] = reason
	if f.attempts == nil {
		f.attempts = map[string]int{}
	}
	if count {
		f.attempts[k]++
	}
	return f.attempts[k], nil
}

func (f *fakeStore) RequeueFailed(_ context.Context, project, repo string, maxAttempts int) (int, error) {
	if f.requeueErr != nil {
		return 0, f.requeueErr
	}
	n := 0
	for k := range f.failed {
		if strings.HasPrefix(k, pageKey(project, repo, "")) && f.attempts[k] < maxAttempts {
			delete(f.failed, k)
			n++
		}
	}
	f.requeued = append(f.requeued, project+"/"+repo)
	return n, nil
}

// RequeueFailedBefore counts its calls; the fake keeps no failure time,
// so it requeues nothing.
func (f *fakeStore) RequeueFailedBefore(context.Context, time.Time, int) (int, error) {
	f.agedCalls++
	return 0, f.requeueErr
}

func (f *fakeStore) DeferFold(_ context.Context, project, repo string, prID int, delivery string) (int, error) {
	f.deliveries = append(f.deliveries, delivery)
	if f.deferErr != nil {
		return 0, f.deferErr
	}
	if f.deferReplaced {
		return 0, nil
	}
	if f.attempts == nil {
		f.attempts = map[string]int{}
	}
	k := pageKey(project, repo, strconv.Itoa(prID))
	f.attempts[k]++
	return f.attempts[k], nil
}

func (f *fakeStore) CurrentPage(_ context.Context, scope, project, repo string) (store.Page, bool, error) {
	if f.pageErr != nil {
		return store.Page{}, false, f.pageErr
	}
	p, ok := f.pages[pageKey(scope, project, repo)]
	p.Statements = slices.Clone(p.Statements)
	return p, ok, nil
}

func (f *fakeStore) InsertRevision(_ context.Context, rev store.NewRevision) (int, error) {
	if f.revisionErr != nil {
		return 0, f.revisionErr
	}
	if rev.Scope == store.ScopeProject && f.projectRevisionErr != nil {
		return 0, f.projectRevisionErr
	}
	f.revisions = append(f.revisions, rev)
	return len(f.revisions), nil
}

func (f *fakeStore) InsertLLMCall(_ context.Context, c store.LLMCall) (int64, error) {
	f.calls = append(f.calls, c)
	return f.insertCallID, f.callErr
}

// WorkerPause answers pause; pauseErr fails it.
func (f *fakeStore) WorkerPause(context.Context) (*store.Pause, error) {
	return f.pause, f.pauseErr
}

// Spent is the calls recorded since a time, every one counted, the priced
// ones summed, a cut one (too long) unpriced, as the store answers;
// spentErr fails it.
func (f *fakeStore) Spent(_ context.Context, since time.Time) (store.Spend, error) {
	if f.spentErr != nil {
		return store.Spend{}, f.spentErr
	}
	var out store.Spend
	for _, c := range f.calls {
		if f.callAt.Before(since) {
			continue
		}
		out.Calls++
		if c.CostNanoUSD == nil {
			if c.Streamed || c.Outcome == "too_long" {
				out.Unpriced++
			}
			continue
		}
		v := *c.CostNanoUSD
		out.Dearest = max(out.Dearest, v)
		if out.NanoUSD != nil {
			v += *out.NanoUSD
		}
		out.NanoUSD = &v
	}
	return out, nil
}

// fakeMerger answers every call with one canned result and records the
// prompts it was given.
type fakeMerger struct {
	result  inference.MergeResult
	prompts []string
	// onCall, when set, runs after each call: what happens meanwhile.
	onCall func()
}

func (m *fakeMerger) Merge(_ context.Context, req inference.MergeRequest) inference.MergeResult {
	m.prompts = append(m.prompts, req.Prompt)
	if m.onCall != nil {
		m.onCall()
	}
	return m.result
}

// A fixture is written as a description: a summary ("" or blank keeps the
// stored one, as a patch's null does), the statements with a new one as
// one without an id among the rest, drops. The fakes answer in the model's
// shape (inference.Patch), the new ones split off into Added, where the
// schema offers no id.
func split(list []inference.Statement) (edits, added []inference.Statement) {
	for _, s := range list {
		if s.ID == nil {
			added = append(added, s)
		} else {
			edits = append(edits, s)
		}
	}
	if edits == nil && list != nil {
		edits = []inference.Statement{}
	}
	return edits, added
}

func answered(d *inference.Description) *inference.Patch {
	if d == nil {
		return nil
	}
	p := inference.Patch{Statements: d.Statements, Added: d.Added, Drop: d.Drop}
	if d.Added == nil {
		p.Statements, p.Added = split(d.Statements)
	}
	if strings.TrimSpace(d.Summary) != "" {
		s := d.Summary
		p.Summary = &s
	}
	return &p
}

func okResult(repo, project *inference.Description) inference.MergeResult {
	nano := int64(2_000_000)
	return inference.MergeResult{Merge: inference.Merge{Repository: answered(repo), Project: answered(project)}, Call: inference.Call{Outcome: inference.OutcomeOK,
		Cost: inference.CallCost{Model: "gpt-x", CallID: "call-9", InputTokens: 100, CachedTokens: 20, OutputTokens: 10, NanoUSD: &nano, Answered: true}}}
}

func queued(prKey string) store.QueuedNote {
	return store.QueuedNote{Note: store.Note{
		ProjectKey: "PLAT", RepoSlug: "files", PRID: 42, Team: "platform", PRKey: prKey, PRTitle: "t", TicketKey: "PLAT-7",
		ChangeKind: "feature", MergedAt: mergedAt, Body: json.RawMessage(`{"components":[]}`),
	}, ReceivedAt: mergedAt, DeliveryID: "d-" + prKey}
}

func str(s string) *string { return &s }

func newWorker(st *fakeStore, m Merger) *Worker {
	return New(st, m, limits, slog.New(slog.DiscardHandler))
}

// existingRepoPage is a repository page with one statement sourced from an
// older PR, as the fold reads it.
func existingRepoPage() store.Page {
	return store.Page{
		Scope: store.ScopeRepository, ProjectKey: "PLAT", RepoSlug: "files", RevisionID: 5, Revision: 2,
		Summary: "Der Service speichert Dateien.",
		Statements: []store.Statement{{
			ID: "s1", Kind: "component", Name: "Uploader", Text: "Nimmt Dateien an.", Files: []string{"internal/files/upload.go"},
			Sources: []store.Source{{PRKey: "PLAT/files#1", MergedAt: older}},
		}},
		SourcePR: "PLAT/files#1", UpdatedAt: older,
	}
}

// panicSource panics on the source check of one repository: outside Fold.
type panicSource struct {
	*runStore
	slug string
}

func (p panicSource) IsSourceRepo(ctx context.Context, key, slug string) (bool, error) {
	if slug == p.slug {
		panic("boom")
	}
	return p.runStore.IsSourceRepo(ctx, key, slug)
}

// A drain stamps the heartbeat, an empty queue too: /metrics tells a
// stuck loop from an idle one by it.
func TestDrainBeats(t *testing.T) {
	w := newWorker(newFakeStore(), &fakeMerger{})
	if !w.Heartbeat().IsZero() {
		t.Fatalf("Heartbeat before a drain = %v", w.Heartbeat())
	}
	at := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	w.now = func() time.Time { return at }
	w.drain(context.Background())
	if got := w.Heartbeat(); !got.Equal(at) {
		t.Errorf("Heartbeat = %v, want %v", got, at)
	}
}

// A panic outside a fold's own recover (the source check) takes the note
// it was on off the queue as failed and ends the drain, the process up;
// the next drain goes on behind it.
func TestDrainPanicOutsideFoldFailsTheNote(t *testing.T) {
	st := newFakeStore()
	bad := queued("PLAT/bad#1")
	bad.RepoSlug = "bad"
	st.queue = []store.QueuedNote{bad}
	w := newWorker(st, &fakeMerger{}).WithBaseline(Baseline{Store: panicSource{&runStore{fakeStore: st}, "bad"}})
	w.drain(context.Background())
	if len(st.marked) != 0 || st.failed[pageKey("PLAT", "bad", "42")] != "panic: boom" || st.deliveries[0] != bad.DeliveryID {
		t.Errorf("marked = %v failed = %v deliveries = %v, want the panicking note failed by its delivery", st.marked, st.failed, st.deliveries)
	}
}

type panicMerger struct{}

func (panicMerger) Merge(context.Context, inference.MergeRequest) inference.MergeResult {
	panic("boom")
}

// A fold that panics is a failure of its note: failed with the cause, the
// drain goes on, the process stays up.
func TestFoldPanicFailsTheNote(t *testing.T) {
	st := newFakeStore()
	if next := newWorker(st, panicMerger{}).Fold(context.Background(), queued("PLAT/files#42")); !next {
		t.Errorf("Fold after a panic = false, want the drain to go on")
	}
	if len(st.marked) != 0 || len(st.revisions) != 0 || st.failed[pageKey("PLAT", "files", "42")] != "panic: boom" {
		t.Errorf("marked = %v, failed = %v, revisions = %d; want the note failed, no revision", st.marked, st.failed, len(st.revisions))
	}

	// A panic after the repository's revision was written: the note is
	// done, failed it would fold the repository's patch twice.
	st = newFakeStore()
	st.projectPanic = true
	m := &fakeMerger{result: okResult(
		&inference.Description{Summary: "Der Service speichert Dateien.", Statements: []inference.Statement{{Kind: "rule", Name: "Neu", Text: "Neu."}}},
		&inference.Description{Summary: "Das Projekt.", Statements: []inference.Statement{}})}
	if next := newWorker(st, m).Fold(context.Background(), queued("PLAT/files#42")); !next {
		t.Errorf("Fold after a late panic = false, want the drain to go on")
	}
	if len(st.marked) != 1 || len(st.revisions) != 1 || len(st.failed) != 0 {
		t.Errorf("late panic: marked = %v, failed = %v, revisions = %d; want consolidated, the repository's revision once", st.marked, st.failed, len(st.revisions))
	}
}

// The project's patch refused costs only itself once the repository's
// revision is written; with nothing written it fails the note, which
// would otherwise be consolidated with its project knowledge lost.
func TestFoldProjectRefused(t *testing.T) {
	emptyProject := &inference.Description{Statements: []inference.Statement{{Kind: "rule", Name: "Quer", Text: "Über Repositories."}}}
	st := newFakeStore()
	newWorker(st, &fakeMerger{result: okResult(
		&inference.Description{Summary: "Der Service speichert Dateien.", Statements: []inference.Statement{}}, emptyProject)}).
		Fold(context.Background(), queued("PLAT/files#42"))
	if len(st.marked) != 1 || len(st.revisions) != 1 || len(st.failed) != 0 {
		t.Errorf("after the repository's revision: marked %v revisions %d failed %v; want consolidated", st.marked, len(st.revisions), st.failed)
	}
	st = newFakeStore()
	newWorker(st, &fakeMerger{result: okResult(nil, emptyProject)}).Fold(context.Background(), queued("PLAT/files#42"))
	if len(st.marked) != 0 || len(st.revisions) != 0 || !strings.HasPrefix(st.failed["PLAT|files|42"], "project patch refused: ") {
		t.Errorf("nothing written: marked %v revisions %d failed %v; want the note failed", st.marked, len(st.revisions), st.failed)
	}
}

// A statement whose umlauts are only written in, where it had ae, oe, ue,
// is stored so but keeps its sources, its last check and its diagram: the
// fold taught nothing about it.
func TestFoldRespellingIsNoChange(t *testing.T) {
	st := newFakeStore()
	page := existingRepoPage()
	flow := &diagram.Diagram{Kind: diagram.KindFlow, Direction: "LR", Nodes: []diagram.Node{{ID: "a", Label: "A", Shape: "step"}}}
	page.Statements[0].Name, page.Statements[0].Text, page.Statements[0].Checked, page.Statements[0].Diagram = "Gebuehren", "Fuer jede Datei.", "c0ffee", flow
	st.pages[pageKey(store.ScopeRepository, "PLAT", "files")] = page
	newWorker(st, &fakeMerger{result: okResult(&inference.Description{Summary: "Der Service.",
		Statements: []inference.Statement{{ID: str("s1"), Kind: "component", Name: "Gebühren", Text: "Für jede Datei.", Files: []string{"internal/files/upload.go"}}},
		Added:      []inference.Statement{}}, nil)}).Fold(context.Background(), queued("PLAT/files#42"))
	if len(st.revisions) != 1 {
		t.Fatalf("revisions = %+v", st.revisions)
	}
	s := st.revisions[0].Statements[0]
	if s.Name != "Gebühren" || len(s.Sources) != 1 || s.Checked != "c0ffee" || s.Diagram == nil {
		t.Errorf("respelled statement = %+v, want the umlauts stored, one source, the check and the diagram kept", s)
	}
}

// A statement only laid out anew, its sentence turned into a list with a
// bold term, is stored so but keeps its sources: layout is not something
// the fold learned. What the model wrote outside the stored layout (a *
// bullet, a ## heading, in the text or the summary) is stored in it.
func TestFoldLayoutIsNoChange(t *testing.T) {
	st := newFakeStore()
	page := existingRepoPage()
	page.Statements[0].Text = "Nimmt Dateien an: Bilder, Texte und Archive."
	st.pages[pageKey(store.ScopeRepository, "PLAT", "files")] = page
	newWorker(st, &fakeMerger{result: okResult(&inference.Description{Summary: "## Zweck\nDer Service.",
		Statements: []inference.Statement{{ID: str("s1"), Kind: "component", Name: "Uploader",
			Text: "Nimmt **Dateien** an:\n* Bilder\n* Texte\n  und Archive", Files: []string{"internal/files/upload.go"}}},
		Added: []inference.Statement{}}, nil)}).Fold(context.Background(), queued("PLAT/files#42"))
	if len(st.revisions) != 1 {
		t.Fatalf("revisions = %+v", st.revisions)
	}
	r := st.revisions[0]
	if want := "#### Zweck\n\nDer Service."; r.Summary != want {
		t.Errorf("summary = %q, want %q", r.Summary, want)
	}
	s := r.Statements[0]
	if want := "Nimmt **Dateien** an:\n\n- Bilder\n- Texte und Archive"; s.Text != want {
		t.Errorf("text = %q, want %q", s.Text, want)
	}
	if len(s.Sources) != 1 {
		t.Errorf("sources = %+v, want the old one alone: a new layout teaches nothing", s.Sources)
	}
}

// manyFiles is n distinct paths.
func manyFiles(n int) []string {
	files := make([]string, n)
	for i := range files {
		files[i] = fmt.Sprintf("f%d.go", i)
	}
	return files
}

// Every prompt that asks for statements states the one path rule code
// holds a file to, and no limit on a name, the file count or the page: a
// description is documentation (user, 2026-11-01).
func TestPromptsStateNoCeiling(t *testing.T) {
	for name, p := range map[string]string{"merge": prompts.Merge, "describe": prompts.Describe, "project": prompts.Project} {
		if want := fmt.Sprintf(`"<path, no spaces, at most %d characters>", ...]`, pathMaxChars); !strings.Contains(p, want) {
			t.Errorf("%s prompt lacks %q", name, want)
		}
		for _, gone := range []string{"## Limits", "ceiling", "<short name, at most", "at most 5", "the five"} {
			if strings.Contains(p, gone) {
				t.Errorf("%s prompt still says %q", name, gone)
			}
		}
	}
}

func TestFoldNoChange(t *testing.T) {
	st := newFakeStore()
	m := &fakeMerger{result: okResult(nil, nil)}
	newWorker(st, m).Fold(context.Background(), queued("PLAT/files#42"))
	if len(st.revisions) != 0 {
		t.Errorf("revisions = %+v, want none", st.revisions)
	}
	if len(st.marked) != 1 || st.marked[0] != "PLAT|files|42" {
		t.Errorf("marked = %v", st.marked)
	}
	if len(st.calls) != 1 || st.calls[0].Outcome != "ok" || st.calls[0].SourcePR != "PLAT/files#42" || st.calls[0].Model != "gpt-x" ||
		st.calls[0].CostNanoUSD == nil || *st.calls[0].CostNanoUSD != 2_000_000 || st.calls[0].CallID != "call-9" {
		t.Errorf("calls = %+v", st.calls)
	}
	if len(m.prompts) != 1 {
		t.Fatalf("prompts = %d", len(m.prompts))
	}
}

func TestFoldNewStatement(t *testing.T) {
	st := newFakeStore()
	m := &fakeMerger{result: okResult(&inference.Description{
		Summary:    "  Der Service speichert Dateien auf der Straße. ",
		Statements: []inference.Statement{{ID: nil, Kind: "rule", Name: "Größe", Text: "Höchstens 10 MB, außer PDFs.", Files: []string{" a.go ", ""}}},
	}, nil)}
	newWorker(st, m).Fold(context.Background(), queued("PLAT/files#42"))
	if len(st.revisions) != 1 {
		t.Fatalf("revisions = %+v, want one", st.revisions)
	}
	rev := st.revisions[0]
	if rev.Scope != store.ScopeRepository || rev.ProjectKey != "PLAT" || rev.RepoSlug != "files" || rev.SourcePR != "PLAT/files#42" {
		t.Errorf("revision identity = %+v", rev)
	}
	if rev.Summary != "Der Service speichert Dateien auf der Strasse." {
		t.Errorf("Summary = %q", rev.Summary)
	}
	if rev.LLMCallID == nil || *rev.LLMCallID != 77 {
		t.Errorf("LLMCallID = %v, want 77", rev.LLMCallID)
	}
	if rev.Chars == 0 {
		t.Error("Chars = 0")
	}
	if len(rev.Statements) != 1 {
		t.Fatalf("Statements = %+v", rev.Statements)
	}
	s := rev.Statements[0]
	if s.ID != "s1" || s.Kind != "rule" || s.Name != "Grösse" || s.Text != "Höchstens 10 MB, ausser PDFs." {
		t.Errorf("statement = %+v", s)
	}
	if len(s.Files) != 1 || s.Files[0] != "a.go" {
		t.Errorf("Files = %q", s.Files)
	}
	if len(s.Sources) != 1 || s.Sources[0].PRKey != "PLAT/files#42" || s.Sources[0].TicketKey != "PLAT-7" || !s.Sources[0].MergedAt.Equal(mergedAt) {
		t.Errorf("Sources = %+v", s.Sources)
	}
}

// The three kinds for agents land on the pages like any other: decision,
// extension and pitfall on the repository's, decision and pitfall on the
// project's, a new pitfall only from a bugfix note.
func TestFoldAgentKinds(t *testing.T) {
	repo := &inference.Description{Summary: "Der Service speichert Dateien.", Statements: []inference.Statement{
		{Kind: "decision", Name: "Ein Worker", Text: "Seriell, weil zwei Schreiber eine Seite verlieren.", Files: []string{"w.go"}},
		{Kind: "extension", Name: "Neue Route", Text: "api.go, dann openapi.yaml.", Files: []string{"api.go", "openapi.yaml"}},
		{Kind: "pitfall", Name: "Retry ohne Backoff", Text: "Brach den Upload ab.", Files: []string{"upload.go"}},
	}}
	project := &inference.Description{Summary: "Das Projekt.", Statements: []inference.Statement{
		{Kind: "decision", Name: "Eine Datenbank", Text: "Weil.", Files: []string{"files/db.go"}},
		{Kind: "pitfall", Name: "Doppelte Zustellung", Text: "Brach.", Files: []string{"files/hook.go"}},
	}}
	kinds := func(note string) []string {
		st := newFakeStore()
		q := queued("PLAT/files#42")
		q.ChangeKind = note
		newWorker(st, &fakeMerger{result: okResult(repo, project)}).Fold(context.Background(), q)
		if len(st.revisions) != 2 {
			t.Fatalf("%s: revisions = %+v, want both pages", note, st.revisions)
		}
		var got []string
		for _, rev := range st.revisions {
			for _, s := range rev.Statements {
				got = append(got, rev.Scope+":"+s.Kind)
			}
		}
		return got
	}
	if got, want := kinds("bugfix"), []string{"repository:decision", "repository:extension", "repository:pitfall", "project:decision", "project:pitfall"}; !slices.Equal(got, want) {
		t.Errorf("bugfix note: kinds = %v, want %v", got, want)
	}
	// Any other note is no pitfall's evidence: a new one is left out, the
	// rest of the answer stands.
	if got, want := kinds("feature"), []string{"repository:decision", "repository:extension", "project:decision"}; !slices.Equal(got, want) {
		t.Errorf("feature note: kinds = %v, want %v", got, want)
	}
}

// New statements come in `added` and the code numbers them, whatever id an
// answer slipped in; an edit must name an id, and one the page lacks is
// invented. The answer is a patch: such an edit is left out, logged, the
// statement it may have meant as stored, and the rest of the patch taken
// (baseline.ApplyMerge).
func TestFoldEditsAndAdded(t *testing.T) {
	st := newFakeStore()
	st.pages[pageKey(store.ScopeRepository, "PLAT", "files")] = existingRepoPage()
	m := &fakeMerger{result: okResult(&inference.Description{Summary: "Der Service.",
		Statements: []inference.Statement{{ID: str("s1"), Kind: "component", Name: "Uploader", Text: "Nimmt Dateien an.", Files: []string{"internal/files/upload.go"}}},
		Added:      []inference.Statement{{ID: str("s36"), Kind: "rule", Name: "Grenze", Text: "10 MB.", Files: []string{"a.go"}}},
	}, nil)}
	newWorker(st, m).Fold(context.Background(), queued("PLAT/files#42"))
	if len(st.revisions) != 1 {
		t.Fatalf("revisions = %+v", st.revisions)
	}
	if got := st.revisions[0].Statements; len(got) != 2 || got[0].ID != "s1" || got[1].ID != "s2" || got[1].Name != "Grenze" {
		t.Errorf("statements = %+v, want s1 kept and the new one numbered s2", got)
	}

	// An invented edit beside a valid one, or an id edited twice: the bad
	// items are left out and logged, the first edit of s1 taken, the page
	// written.
	st = newFakeStore()
	st.pages[pageKey(store.ScopeRepository, "PLAT", "files")] = existingRepoPage()
	w := newWorker(st, &fakeMerger{result: okResult(&inference.Description{Summary: "Der Service.",
		Statements: []inference.Statement{
			{ID: str("s9"), Kind: "rule", Name: "Erfunden", Text: "Gibt es nicht."},
			{ID: str("s1"), Kind: "component", Name: "Uploader", Text: "Nimmt Dateien an, bis 10 MB.", Files: []string{"internal/files/upload.go"}},
			{ID: str("s1"), Kind: "component", Name: "Uploader", Text: "Zweite Fassung.", Files: []string{"internal/files/upload.go"}},
		},
		Added: []inference.Statement{},
	}, nil)})
	var logs strings.Builder
	w.log = slog.New(slog.NewTextHandler(&logs, nil))
	w.Fold(context.Background(), queued("PLAT/files#42"))
	if len(st.revisions) != 1 || len(st.revisions[0].Statements) != 1 || st.revisions[0].Statements[0].Text != "Nimmt Dateien an, bis 10 MB." {
		t.Errorf("bad edits: revisions %+v, want the first edit of s1 alone", st.revisions)
	}
	if !strings.Contains(logs.String(), `msg="edit left out" step=repository items="s9 (unknown id), s1 (id used twice)`) {
		t.Errorf("bad edits not logged:\n%s", logs.String())
	}

	// An edit without an id, or of an invented one, is left out: the
	// statement it may have meant stays as stored, the summary is taken.
	for name, d := range map[string]*inference.Description{
		"edit without an id": {Summary: "s", Statements: []inference.Statement{{Kind: "rule", Name: "n", Text: "t"}}, Added: []inference.Statement{}},
		"invented id":        {Summary: "s", Statements: []inference.Statement{{ID: str("s9"), Kind: "rule", Name: "n", Text: "t"}}, Added: []inference.Statement{}},
	} {
		st := newFakeStore()
		st.pages[pageKey(store.ScopeRepository, "PLAT", "files")] = existingRepoPage()
		newWorker(st, &fakeMerger{result: okResult(d, nil)}).Fold(context.Background(), queued("PLAT/files#42"))
		if len(st.revisions) != 1 || st.revisions[0].Summary != "s" || len(st.revisions[0].Statements) != 1 ||
			st.revisions[0].Statements[0].Text != "Nimmt Dateien an." || len(st.revisions[0].Statements[0].Sources) != 1 {
			t.Errorf("%s: revisions = %+v, want the summary taken and s1 as stored", name, st.revisions)
		}
	}

	// On a page without statements nothing can be edited: an edit, its id
	// invented or missing, is a new statement, numbered by the code.
	st = newFakeStore()
	newWorker(st, &fakeMerger{result: okResult(&inference.Description{Summary: "Der Service.",
		Statements: []inference.Statement{{ID: str("s9"), Kind: "rule", Name: "Grenze", Text: "10 MB.", Files: []string{"a.go"}}, {Kind: "rule", Name: "Takt", Text: "Jede Minute.", Files: []string{"b.go"}}},
		Added:      []inference.Statement{{Kind: "component", Name: "Uploader", Text: "Nimmt an.", Files: []string{"c.go"}}},
	}, nil)}).Fold(context.Background(), queued("PLAT/files#42"))
	if len(st.revisions) != 1 {
		t.Fatalf("empty page: revisions = %+v", st.revisions)
	}
	var got []string
	for _, s := range st.revisions[0].Statements {
		got = append(got, s.ID+":"+s.Name)
	}
	if want := []string{"s1:Grenze", "s2:Takt", "s3:Uploader"}; !slices.Equal(got, want) {
		t.Errorf("empty page: statements = %v, want %v", got, want)
	}
	// An edit repeating a new statement, or an earlier edit (an id used
	// twice), is that statement once.
	st = newFakeStore()
	newWorker(st, &fakeMerger{result: okResult(&inference.Description{Summary: "Der Service.",
		Statements: []inference.Statement{{ID: str("s1"), Kind: "rule", Name: "Grenze", Text: "10 MB.", Files: []string{"a.go"}}},
		Added:      []inference.Statement{{Kind: "rule", Name: "Grenze", Text: "Zehn MB.", Files: []string{"a.go"}}},
	}, nil)}).Fold(context.Background(), queued("PLAT/files#42"))
	if len(st.revisions) != 1 || len(st.revisions[0].Statements) != 1 || st.revisions[0].Statements[0].Text != "Zehn MB." {
		t.Errorf("empty page, one statement twice: %+v", st.revisions)
	}
	st = newFakeStore()
	twice := inference.Statement{ID: str("s1"), Kind: "rule", Name: "Grenze", Text: "10 MB.", Files: []string{"a.go"}}
	newWorker(st, &fakeMerger{result: okResult(&inference.Description{Summary: "Der Service.",
		Statements: []inference.Statement{twice, twice}, Added: []inference.Statement{}}, nil)}).Fold(context.Background(), queued("PLAT/files#42"))
	if len(st.revisions) != 1 || len(st.revisions[0].Statements) != 1 || st.revisions[0].Statements[0].ID != "s1" {
		t.Errorf("empty page, id used twice: %+v, want the statement once", st.revisions)
	}
}

// A drop is judged against the clone's tree at its head: a statement the
// code alone backs goes only when its files left the tree, one a pull
// request taught on the model's word (a newer pull request corrects an
// older one's fact). A statement the patch does not name stays. Without a
// tree (the clone busy or treeless, the sources off) every drop is the
// model's word.
func TestFoldDropsJudgedByTheTree(t *testing.T) {
	page := existingRepoPage()
	page.Statements = append(page.Statements,
		store.Statement{ID: "s2", Kind: "rule", Name: "Code", Text: "Aus dem Code.", Files: []string{"internal/files/limit.go"},
			Sources: []store.Source{{Kind: store.FromBaseline, Commit: "c0ffee"}}},
		store.Statement{ID: "s3", Kind: "rule", Name: "Weg", Text: "Datei weg.", Files: []string{"internal/files/old.go"},
			Sources: []store.Source{{Kind: store.FromBaseline, Commit: "c0ffee"}}},
		store.Statement{ID: "s4", Kind: "rule", Name: "Bleibt", Text: "Nicht genannt.", Files: []string{"internal/files/keep.go"},
			Sources: []store.Source{{Kind: store.FromBaseline, Commit: "c0ffee"}}})
	tree := []gitrepo.Entry{{Path: "internal/files/upload.go", Mode: "100644", Size: 1}, {Path: "internal/files/limit.go", Mode: "100644", Size: 1},
		{Path: "internal/files/keep.go", Mode: "100644", Size: 1}}
	drop := &inference.Description{Summary: "Der Service.", Statements: []inference.Statement{}, Added: []inference.Statement{}, Drop: []string{"s1", "s2", "s3"}}
	q := queued("PLAT/files#42")
	q.MergeCommit = "m42"
	ids := func(rev store.NewRevision) []string {
		var out []string
		for _, s := range rev.Statements {
			out = append(out, s.ID)
		}
		return out
	}

	// With the tree: s1 (PR-taught) and s3 (its file gone) go, s2 stays.
	st := newFakeStore()
	st.pages[pageKey(store.ScopeRepository, "PLAT", "files")] = page
	rs := &runStore{fakeStore: st, repos: []store.SourceRepo{{ProjectKey: "PLAT", Slug: "files", HeadCommit: "h1"}}}
	code := &fakeCode{tree: tree, held: map[string]bool{"m42": true}}
	w := newWorker(st, &fakeMerger{result: okResult(drop, nil)}).WithBaseline(Baseline{Store: rs, Code: code})
	var logs strings.Builder
	w.log = slog.New(slog.NewTextHandler(&logs, nil))
	w.Fold(context.Background(), q)
	if len(st.revisions) != 1 || !slices.Equal(ids(st.revisions[0]), []string{"s2", "s4"}) {
		t.Fatalf("with the tree: revisions = %+v, want s2 and s4 kept", st.revisions)
	}
	if !strings.Contains(logs.String(), `msg="drop left out" step=repository items="s2 (rests on code, its files still exist)`) ||
		!strings.Contains(logs.String(), `taught_by_pull_requests=[s1]`) {
		t.Errorf("drops not logged:\n%s", logs.String())
	}
	// The tree read is the head's, never the merge commit's: a file added
	// after the merge, which a later run wrote s2 on, is in it.
	if !slices.Equal(code.treesAt, []string{"h1"}) {
		t.Errorf("tree read at %v, want the head h1", code.treesAt)
	}

	// The head not fetched to the merge commit yet, or the note without
	// one: the head's tree all the same, a code-backed statement whose
	// files it still has waits for the run of the new head.
	for name, mergeCommit := range map[string]string{"clone behind": "m43", "no merge commit": ""} {
		st = newFakeStore()
		st.pages[pageKey(store.ScopeRepository, "PLAT", "files")] = page
		rs = &runStore{fakeStore: st, repos: []store.SourceRepo{{ProjectKey: "PLAT", Slug: "files", HeadCommit: "h1"}}}
		code = &fakeCode{tree: tree, held: map[string]bool{"m43": false}}
		behind := q
		behind.MergeCommit = mergeCommit
		newWorker(st, &fakeMerger{result: okResult(drop, nil)}).WithBaseline(Baseline{Store: rs, Code: code}).Fold(context.Background(), behind)
		if len(st.revisions) != 1 || !slices.Equal(ids(st.revisions[0]), []string{"s2", "s4"}) || !slices.Equal(code.treesAt, []string{"h1"}) {
			t.Errorf("%s: revisions = %+v trees %v, want s2 and s4 kept by the head's tree", name, st.revisions, code.treesAt)
		}
	}

	// No tree at the head either: the same.
	st = newFakeStore()
	st.pages[pageKey(store.ScopeRepository, "PLAT", "files")] = page
	rs = &runStore{fakeStore: st, repos: []store.SourceRepo{{ProjectKey: "PLAT", Slug: "files", HeadCommit: "h1"}}}
	code = &fakeCode{tree: tree, held: map[string]bool{"m42": true}, readErr: errors.New("git ls-tree: fatal: not a tree object")}
	newWorker(st, &fakeMerger{result: okResult(drop, nil)}).WithBaseline(Baseline{Store: rs, Code: code}).Fold(context.Background(), q)
	if len(st.revisions) != 1 || !slices.Equal(ids(st.revisions[0]), []string{"s4"}) {
		t.Errorf("no tree: revisions = %+v, want s4 alone", st.revisions)
	}

	// The clone without a head, or its repos unread: the same.
	for name, rs := range map[string]*runStore{
		"no head":     {fakeStore: newFakeStore()},
		"repos error": {fakeStore: newFakeStore(), reposErr: errors.New("busy")},
	} {
		rs.pages[pageKey(store.ScopeRepository, "PLAT", "files")] = page
		code = &fakeCode{tree: tree, held: map[string]bool{"m42": true}}
		newWorker(rs.fakeStore, &fakeMerger{result: okResult(drop, nil)}).WithBaseline(Baseline{Store: rs, Code: code}).Fold(context.Background(), q)
		if len(rs.revisions) != 1 || !slices.Equal(ids(rs.revisions[0]), []string{"s4"}) || len(code.treesAt) != 0 {
			t.Errorf("%s: revisions = %+v trees %v, want s4 alone", name, rs.revisions, code.treesAt)
		}
	}

	// A patch that drops nothing reads no tree.
	st = newFakeStore()
	st.pages[pageKey(store.ScopeRepository, "PLAT", "files")] = page
	rs = &runStore{fakeStore: st, repos: []store.SourceRepo{{ProjectKey: "PLAT", Slug: "files", HeadCommit: "h1"}}}
	code = &fakeCode{tree: tree, held: map[string]bool{"m42": true}}
	newWorker(st, &fakeMerger{result: okResult(&inference.Description{Summary: "Der Service, neu.", Statements: []inference.Statement{}}, nil)}).
		WithBaseline(Baseline{Store: rs, Code: code}).Fold(context.Background(), q)
	if len(code.treesAt) != 0 || code.asked != 0 {
		t.Errorf("no drop: trees %v contains asked %d, want no git read", code.treesAt, code.asked)
	}

	// A busy clone: the same, and the call is made all the same.
	st = newFakeStore()
	st.pages[pageKey(store.ScopeRepository, "PLAT", "files")] = page
	rs = &runStore{fakeStore: st, repos: []store.SourceRepo{{ProjectKey: "PLAT", Slug: "files", HeadCommit: "h1"}}}
	code = &fakeCode{tree: tree, held: map[string]bool{"m42": true}, readErr: ErrCloneBusy}
	m := &fakeMerger{result: okResult(drop, nil)}
	newWorker(st, m).WithBaseline(Baseline{Store: rs, Code: code}).Fold(context.Background(), q)
	if len(m.prompts) != 1 || len(st.revisions) != 1 || !slices.Equal(ids(st.revisions[0]), []string{"s4"}) {
		t.Errorf("clone busy: calls %d revisions = %+v, want s4 alone", len(m.prompts), st.revisions)
	}

	// The sources off: no tree either.
	st = newFakeStore()
	st.pages[pageKey(store.ScopeRepository, "PLAT", "files")] = page
	newWorker(st, &fakeMerger{result: okResult(drop, nil)}).Fold(context.Background(), q)
	if len(st.revisions) != 1 || !slices.Equal(ids(st.revisions[0]), []string{"s4"}) {
		t.Errorf("sources off: revisions = %+v, want s4 alone", st.revisions)
	}

	// An edit of a PR-taught statement may change its files freely; a
	// project drop is the model's word, no tree.
	st = newFakeStore()
	st.pages[pageKey(store.ScopeRepository, "PLAT", "files")] = page
	st.pages[pageKey(store.ScopeProject, "PLAT", "")] = store.Page{Scope: store.ScopeProject, ProjectKey: "PLAT", RevisionID: 7, Revision: 1, Summary: "Das Projekt.",
		Statements: []store.Statement{{ID: "s1", Kind: "rule", Name: "Quer", Text: "Über Repositories.", Files: []string{"a.go"},
			Sources: []store.Source{{Kind: store.FromBaseline, Commit: "c0ffee"}}}}}
	rs = &runStore{fakeStore: st, repos: []store.SourceRepo{{ProjectKey: "PLAT", Slug: "files", HeadCommit: "h1"}}}
	code = &fakeCode{tree: tree, held: map[string]bool{"m42": true}}
	newWorker(st, &fakeMerger{result: okResult(
		&inference.Description{Statements: []inference.Statement{{ID: str("s1"), Kind: "component", Name: "Uploader", Text: "Zieht um.", Files: []string{"internal/files/new.go"}}}, Added: []inference.Statement{}},
		&inference.Description{Statements: []inference.Statement{}, Added: []inference.Statement{}, Drop: []string{"s1"}},
	)}).WithBaseline(Baseline{Store: rs, Code: code}).Fold(context.Background(), q)
	if len(st.revisions) != 2 || !slices.Equal(st.revisions[0].Statements[0].Files, []string{"internal/files/new.go"}) || len(st.revisions[1].Statements) != 0 {
		t.Errorf("edit and project drop: revisions = %+v", st.revisions)
	}
}

// An extension is a repository's change recipe: on the project page it is
// left out like an unknown kind, the rest of the project's patch taken and
// the repository's applied.
func TestFoldProjectExtensionRefused(t *testing.T) {
	st := newFakeStore()
	repo := &inference.Description{Summary: "Der Service.", Statements: []inference.Statement{
		{Kind: "extension", Name: "Neue Route", Text: "api.go.", Files: []string{"api.go"}},
	}}
	project := &inference.Description{Summary: "Das Projekt.", Statements: []inference.Statement{
		{Kind: "extension", Name: "Neuer Service", Text: "Überall.", Files: []string{"x.go"}},
	}}
	for _, kind := range []string{"extension", "tutorial"} {
		project.Statements[0].Kind = kind
		st.revisions = nil
		newWorker(st, &fakeMerger{result: okResult(repo, project)}).Fold(context.Background(), queued("PLAT/files#42"))
		if len(st.revisions) != 2 || st.revisions[0].Scope != store.ScopeRepository || len(st.revisions[0].Statements) != 1 {
			t.Fatalf("%s: revisions = %+v, want the repository's with its extension and the project's", kind, st.revisions)
		}
		if rev := st.revisions[1]; rev.Scope != store.ScopeProject || rev.Summary != "Das Projekt." || len(rev.Statements) != 0 {
			t.Errorf("%s: project revision = %+v, want the summary alone", kind, rev)
		}
	}
	if _, _, reason := attach(store.ScopeProject, nil, project.Statements, only(store.Source{}), 1, limitsOf(limits)); reason == "" {
		t.Error("attach took an unknown kind on the project page")
	}
	project.Statements[0].Kind = "extension"
	if _, _, reason := attach(store.ScopeProject, nil, project.Statements, only(store.Source{}), 1, limitsOf(limits)); !strings.Contains(reason, "extension not on a project page") {
		t.Errorf("reason = %q", reason)
	}
	if _, _, reason := attach(store.ScopeRepository, nil, project.Statements, only(store.Source{}), 1, limitsOf(limits)); reason != "" {
		t.Errorf("repository extension refused: %q", reason)
	}
}

// validFor holds a returned statement to its page's kinds and a name and
// text. attach refuses a new or changed one that fails it, never one
// returned as stored: a statement written before a rule stays (a step's
// patch passes every unnamed statement through as stored).
func TestValidFor_StoredStatementsNeverHeld(t *testing.T) {
	valid := validFor(store.ScopeProject)
	for want, s := range map[string]inference.Statement{
		"": {Kind: "rule", Name: "Gut", Text: "Gilt."},
		"statement kind extension not on a project page": {Kind: "extension", Name: "n", Text: "t"},
		"statement kind tutorial not on a project page":  {Kind: "tutorial", Name: "n", Text: "t"},
		"empty statement": {Kind: "rule", Name: " ", Text: "t"},
	} {
		if got := valid(s); got != want {
			t.Errorf("validFor(%+v) = %q, want %q", s, got, want)
		}
	}
	legacy := []store.Statement{{ID: "s1", Kind: "extension", Name: "Alt", Text: "Von früher.", Checked: "old"}}
	out, _, reason := attach(store.ScopeProject, legacy, []inference.Statement{{ID: str("s1"), Kind: "extension", Name: "Alt", Text: "Von früher."}},
		only(store.Source{PRKey: "x"}), 2, limitsOf(limits))
	if reason != "" || len(out) != 1 || out[0].Checked != "old" {
		t.Fatalf("stored legacy kind: out %+v, reason %q; want it kept as is", out, reason)
	}
	if _, _, reason := attach(store.ScopeProject, legacy, []inference.Statement{{ID: str("s1"), Kind: "extension", Name: "Alt", Text: "Geändert."}},
		only(store.Source{PRKey: "x"}), 2, limitsOf(limits)); reason == "" {
		t.Error("a merge took a changed statement of a kind its page cannot hold")
	}
}

// An area is no text: none returned keeps the stored one, a new one
// credits nothing, and the page comes back laid out by its areas. An answer
// that only lays the page out anew is the page as it stands.
func TestAttach_AreaIsNoText(t *testing.T) {
	src := []store.Source{{PRKey: "PRJ/svc#1"}}
	current := []store.Statement{
		{ID: "s1", Kind: "rule", Name: "Build", Text: "Gradle.", Sources: src, Area: "Entwicklung und Deployment"},
		{ID: "s2", Kind: "rule", Name: "Liste", Text: "Paginiert.", Sources: src, Area: "Abfrage"},
		{ID: "s3", Kind: "rule", Name: "Datei", Text: "XLSX.", Sources: src},
	}
	out, _, reason := attach(store.ScopeRepository, current, []inference.Statement{
		{ID: str("s1"), Kind: "rule", Name: "Build", Text: "Gradle.", Area: ""},
		{ID: str("s2"), Kind: "rule", Name: "Liste", Text: "Paginiert.", Area: "Abfrage"},
		{ID: str("s3"), Kind: "rule", Name: "Datei", Text: "XLSX.", Area: "Export"},
		{Kind: "rule", Name: "Filter", Text: "Nach Status.", Area: "abfrage"},
	}, only(store.Source{PRKey: "PRJ/svc#2"}), 4, limitsOf(limits))
	if reason != "" {
		t.Fatal(reason)
	}
	var got []string
	for _, s := range out {
		got = append(got, s.ID+":"+s.Area)
		if s.ID != "s4" && !reflect.DeepEqual(s.Sources, src) {
			t.Errorf("%s: sources %+v, want the stored ones: an area is no text", s.ID, s.Sources)
		}
	}
	// "abfrage" is an area of its own name: only the tail areas (OpsArea,
	// LastArea) are matched by case.
	want := []string{"s2:Abfrage", "s3:Export", "s4:abfrage", "s1:Entwicklung und Deployment"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("layout = %v, want %v", got, want)
	}
	reordered := []store.Statement{current[2], current[0], current[1]}
	reordered[0].Area = "Export"
	if !sameStatements(current, reordered) {
		t.Error("a page only laid out anew is not the page as it stands")
	}
}

func TestFoldKeptIDUnchangedKeepsSources(t *testing.T) {
	st := newFakeStore()
	st.pages[pageKey(store.ScopeRepository, "PLAT", "files")] = existingRepoPage()
	m := &fakeMerger{result: okResult(&inference.Description{
		Summary:    "Der Service speichert Dateien, neu formuliert.",
		Statements: []inference.Statement{{ID: str("s1"), Kind: "component", Name: "Uploader", Text: "Nimmt Dateien an.", Files: []string{"internal/files/upload.go"}}},
	}, nil)}
	newWorker(st, m).Fold(context.Background(), queued("PLAT/files#42"))
	if len(st.revisions) != 1 {
		t.Fatalf("revisions = %+v, want one (the summary changed)", st.revisions)
	}
	s := st.revisions[0].Statements[0]
	if s.ID != "s1" || len(s.Sources) != 1 || s.Sources[0].PRKey != "PLAT/files#1" {
		t.Errorf("statement = %+v, want the old source only", s)
	}
}

func TestFoldKeptIDChangedAppendsPROnce(t *testing.T) {
	st := newFakeStore()
	st.pages[pageKey(store.ScopeRepository, "PLAT", "files")] = existingRepoPage()
	m := &fakeMerger{result: okResult(&inference.Description{
		Summary:    "Der Service speichert Dateien.",
		Statements: []inference.Statement{{ID: str("s1"), Kind: "component", Name: "Uploader", Text: "Nimmt Dateien bis 10 MB an.", Files: []string{"internal/files/upload.go"}}},
	}, nil)}
	newWorker(st, m).Fold(context.Background(), queued("PLAT/files#42"))
	if len(st.revisions) != 1 {
		t.Fatalf("revisions = %+v, want one", st.revisions)
	}
	s := st.revisions[0].Statements[0]
	if s.ID != "s1" || len(s.Sources) != 2 || s.Sources[0].PRKey != "PLAT/files#1" || s.Sources[1].PRKey != "PLAT/files#42" {
		t.Errorf("Sources = %+v, want old then this PR", s.Sources)
	}

	// The same PR folded again (a re-sent note) does not add itself twice.
	page := existingRepoPage()
	page.Statements[0].Sources = append(page.Statements[0].Sources, store.Source{PRKey: "PLAT/files#42", MergedAt: mergedAt})
	st2 := newFakeStore()
	st2.pages[pageKey(store.ScopeRepository, "PLAT", "files")] = page
	newWorker(st2, m).Fold(context.Background(), queued("PLAT/files#42"))
	if len(st2.revisions) != 1 {
		t.Fatalf("revisions = %+v, want one", st2.revisions)
	}
	if got := st2.revisions[0].Statements[0].Sources; len(got) != 2 {
		t.Errorf("Sources = %+v, want the PR once", got)
	}
}

// An item of the patch that breaks a rule costs only itself: an edit of an
// unknown id, of a kind the page cannot hold, an empty one, is left out
// and the page written with the rest; an empty summary keeps the stored
// one. The note is folded and marked.
func TestFoldItemsLeftOut(t *testing.T) {
	cases := []struct {
		name string
		desc *inference.Description
		text string
	}{
		{"unknown id", &inference.Description{Summary: "s", Statements: []inference.Statement{{ID: str("s9"), Kind: "rule", Name: "n", Text: "t"}}}, "Nimmt Dateien an."},
		{"unknown kind", &inference.Description{Summary: "s", Statements: []inference.Statement{{Kind: "opinion", Name: "n", Text: "t"}}}, "Nimmt Dateien an."},
		{"id used twice", &inference.Description{Summary: "s", Statements: []inference.Statement{
			{ID: str("s1"), Kind: "rule", Name: "n", Text: "t"}, {ID: str("s1"), Kind: "rule", Name: "m", Text: "u"}}}, "t"},
		{"empty statement", &inference.Description{Summary: "s", Statements: []inference.Statement{{Kind: "rule", Name: " ", Text: "t"}}}, "Nimmt Dateien an."},
		{"empty summary", &inference.Description{Summary: "  ", Statements: []inference.Statement{{Kind: "rule", Name: "n", Text: "t"}}}, "Nimmt Dateien an."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := newFakeStore()
			st.pages[pageKey(store.ScopeRepository, "PLAT", "files")] = existingRepoPage()
			m := &fakeMerger{result: okResult(tc.desc, nil)}
			newWorker(st, m).Fold(context.Background(), queued("PLAT/files#42"))
			if len(st.revisions) != 1 || st.revisions[0].Statements[0].Text != tc.text {
				t.Fatalf("revisions = %+v, want one with s1 %q", st.revisions, tc.text)
			}
			if tc.name == "empty summary" && (st.revisions[0].Summary != "Der Service speichert Dateien." || len(st.revisions[0].Statements) != 2) {
				t.Errorf("revision = %+v, want the stored summary and the new statement", st.revisions[0])
			}
			if len(st.marked) != 1 || len(st.failed) != 0 {
				t.Errorf("marked = %v failed = %v, want the note marked", st.marked, st.failed)
			}
		})
	}

	// A first page the patch leaves without a summary cannot be written:
	// the note fails, for after the repository's run, which writes one. The
	// project's patch is not applied then: the retry folds the note once.
	st := newFakeStore()
	newWorker(st, &fakeMerger{result: okResult(
		&inference.Description{Summary: " ", Statements: []inference.Statement{{Kind: "rule", Name: "n", Text: "t"}}},
		&inference.Description{Summary: "Das Projekt.", Statements: []inference.Statement{}})}).
		Fold(context.Background(), queued("PLAT/files#42"))
	if len(st.revisions) != 0 || len(st.marked) != 0 || st.failed["PLAT|files|42"] != "repository patch refused: empty summary" {
		t.Errorf("first page without a summary: revisions %+v marked %v failed %v", st.revisions, st.marked, st.failed)
	}
	// The project's patch refused after the repository's was written costs
	// only itself: the note is folded, not failed, or the retry would carry
	// it into the repository page twice.
	st = newFakeStore()
	newWorker(st, &fakeMerger{result: okResult(
		&inference.Description{Summary: "Der Service.", Statements: []inference.Statement{{Kind: "rule", Name: "n", Text: "t"}}},
		&inference.Description{Summary: " ", Statements: []inference.Statement{{Kind: "rule", Name: "p", Text: "q"}}})}).
		Fold(context.Background(), queued("PLAT/files#42"))
	if len(st.revisions) != 1 || st.revisions[0].Scope != store.ScopeRepository || len(st.marked) != 1 || len(st.failed) != 0 {
		t.Errorf("project refused after the repository: revisions %+v marked %v failed %v", st.revisions, st.marked, st.failed)
	}
}

// No statement is left out for its size (user, 2026-11-01): a long name
// and many files are taken, an edit and a new one alike; a path no tree
// can hold (over the cap, with whitespace) leaves the file list, logged,
// the statement kept. Nor is a page refused for its size.
func TestFoldTakesEveryStatementWhole(t *testing.T) {
	long := strings.Repeat("n", 300)
	files := manyFiles(12)
	st := newFakeStore()
	st.pages[pageKey(store.ScopeRepository, "PLAT", "files")] = existingRepoPage()
	added := []inference.Statement{
		{Kind: "rule", Name: long, Text: strings.Repeat("t", 70000), Files: files},
		{Kind: "rule", Name: "Pfade", Text: "t", Files: []string{"ok.go", strings.Repeat("p", pathMaxChars+1), "internal/a file.go"}},
	}
	for i := range 50 {
		added = append(added, inference.Statement{Kind: "rule", Name: fmt.Sprintf("R%d", i), Text: "t", Files: []string{"a.go"}})
	}
	w := newWorker(st, &fakeMerger{result: okResult(&inference.Description{Summary: "Der Service.",
		Statements: []inference.Statement{{ID: str("s1"), Kind: "component", Name: long, Text: "Nimmt Dateien an.", Files: files}},
		Added:      added}, nil)})
	var logs strings.Builder
	w.log = slog.New(slog.NewTextHandler(&logs, nil))
	w.Fold(context.Background(), queued("PLAT/files#42"))
	if len(st.revisions) != 1 {
		t.Fatalf("revisions = %+v, want one", st.revisions)
	}
	got := st.revisions[0].Statements
	if len(got) != 53 || got[0].Name != long || len(got[0].Files) != 12 || got[1].Name != long || len(got[1].Text) != 70000 {
		t.Fatalf("%d statements, want all 53 whole", len(got))
	}
	if !slices.Equal(got[2].Files, []string{"ok.go"}) {
		t.Errorf("Pfade files = %v, want ok.go alone", got[2].Files)
	}
	if !strings.Contains(logs.String(), `msg="path too long or with whitespace taken off, statement kept" step=repository max_chars=200 items="\"Pfade\"`) {
		t.Errorf("bad paths not logged:\n%s", logs.String())
	}
}

func TestFoldIdenticalNoRevision(t *testing.T) {
	st := newFakeStore()
	st.pages[pageKey(store.ScopeRepository, "PLAT", "files")] = existingRepoPage()
	m := &fakeMerger{result: okResult(&inference.Description{
		Summary:    "Der Service speichert Dateien.",
		Statements: []inference.Statement{{ID: str("s1"), Kind: "component", Name: "Uploader", Text: "Nimmt Dateien an.", Files: []string{"internal/files/upload.go"}}},
	}, nil)}
	newWorker(st, m).Fold(context.Background(), queued("PLAT/files#42"))
	if len(st.revisions) != 0 {
		t.Errorf("revisions = %+v, want none for an identical description", st.revisions)
	}
	if len(st.marked) != 1 {
		t.Errorf("marked = %v", st.marked)
	}
}

func TestFoldProjectScope(t *testing.T) {
	st := newFakeStore()
	m := &fakeMerger{result: okResult(nil, &inference.Description{
		Summary:    "Zwei Repositories teilen eine Datenbank.",
		Statements: []inference.Statement{{Kind: "entity", Name: "Datei", Text: "Gehört einem Projekt.", Files: nil}},
	})}
	newWorker(st, m).Fold(context.Background(), queued("PLAT/files#42"))
	if len(st.revisions) != 1 {
		t.Fatalf("revisions = %+v", st.revisions)
	}
	rev := st.revisions[0]
	if rev.Scope != store.ScopeProject || rev.RepoSlug != "" || rev.ProjectKey != "PLAT" {
		t.Errorf("project revision = %+v, want scope project with no repo", rev)
	}
	if rev.Statements[0].Files == nil || len(rev.Statements[0].Files) != 0 {
		t.Errorf("Files = %#v, want an empty slice", rev.Statements[0].Files)
	}
}

// withDescription is a failed result that still carries a rewrite, so a
// gate that fell through to apply() would show as a revision.
func failed(outcome inference.Outcome, err error) inference.MergeResult {
	return inference.MergeResult{Call: inference.Call{Outcome: outcome, Err: err},
		Merge: inference.Merge{Repository: answered(&inference.Description{Summary: "s", Statements: nil})}}
}

// A failure specific to the call (the model's answer off the schema, cut by
// the output limit, a 4xx, a 2xx of the wrong shape) fails the note: off
// the queue with its reason and the attempt counted, not marked, no hold;
// the repository's next run queues it again, up to the bound.
func TestFoldCallSpecificFailureFailsTheNote(t *testing.T) {
	for name, res := range map[string]inference.MergeResult{
		"unparseable":    failed(inference.OutcomeUnparseable, errors.New("boom")),
		"too long":       failed(inference.OutcomeTooLong, errors.New("cut")),
		"bad request":    failed(inference.OutcomeError, fmt.Errorf("wrapped: %w", llmwire.ErrBadRequest)),
		"response shape": failed(inference.OutcomeError, fmt.Errorf("wrapped: %w", llmwire.ErrResponseShape)),
	} {
		st := newFakeStore()
		w := newWorker(st, &fakeMerger{result: res})
		// A hold from an earlier gateway failure ends with any answer.
		w.backoff, w.retryAt = backoffMin, time.Time{}
		if next := w.Fold(context.Background(), queued("PLAT/files#42")); !next {
			t.Errorf("%s: paused the drain", name)
		}
		reason := st.failed["PLAT|files|42"]
		if len(st.revisions) != 0 || len(st.marked) != 0 || st.attempts["PLAT|files|42"] != 1 || w.holding() || w.backoff != 0 ||
			!strings.HasPrefix(reason, res.Outcome.String()+": ") {
			t.Errorf("%s: revisions %d marked %v attempts %v holding %v failed %q; want failed with its reason, unmarked, no hold",
				name, len(st.revisions), st.marked, st.attempts, w.holding(), reason)
		}
		if len(st.calls) != 1 || st.calls[0].Outcome != res.Outcome.String() {
			t.Errorf("%s: calls = %+v, want one row with the outcome", name, st.calls)
		}
	}

	// A failure mark the store refuses pauses the drain, like a mark.
	st := newFakeStore()
	st.failErr = errors.New("read-only")
	if next := newWorker(st, &fakeMerger{result: failed(inference.OutcomeUnparseable, errors.New("boom"))}).Fold(context.Background(), queued("PLAT/files#42")); next {
		t.Error("failure mark refused: the drain went on")
	}

	// A run of the repository puts the failed note back; at the bound it
	// is given up and stays failed. Every drain asks for the aged ones.
	st = newFakeStore()
	w := newWorker(st, &fakeMerger{result: failed(inference.OutcomeUnparseable, errors.New("boom"))})
	w.Fold(context.Background(), queued("PLAT/files#42"))
	w.requeueFailed(context.Background(), "PLAT", "files")
	if len(st.failed) != 0 || !slices.Equal(st.requeued, []string{"PLAT/files"}) {
		t.Errorf("after a run: failed %v requeued %v, want the note back on the queue", st.failed, st.requeued)
	}
	w.drain(context.Background())
	if st.agedCalls != 1 {
		t.Errorf("aged requeue asked %d times in a drain, want once", st.agedCalls)
	}
	// A reason is cut to its bound.
	cut := newFakeStore()
	long := failed(inference.OutcomeError, fmt.Errorf("%w: %s", llmwire.ErrBadRequest, strings.Repeat("x", 1000)))
	newWorker(cut, &fakeMerger{result: long}).Fold(context.Background(), queued("PLAT/files#42"))
	if r := cut.failed["PLAT|files|42"]; utf8.RuneCountInString(r) != reasonMaxRunes || !strings.HasSuffix(r, "…") {
		t.Errorf("long reason stored as %d runes, want %d with an ellipsis", utf8.RuneCountInString(r), reasonMaxRunes)
	}
	// Redacted before the cut: a token the cut would leave too short for
	// its shape is still taken out.
	cut = newFakeStore()
	token := "abcdef0123456789abcdef0123456789abcdef01"
	pad := strings.Repeat("x", reasonMaxRunes-len("error: : Authorization: Bearer ")-len(llmwire.ErrBadRequest.Error())-10)
	secret := failed(inference.OutcomeError, fmt.Errorf("%w: %sAuthorization: Bearer %s", llmwire.ErrBadRequest, pad, token))
	newWorker(cut, &fakeMerger{result: secret}).Fold(context.Background(), queued("PLAT/files#42"))
	if r := cut.failed["PLAT|files|42"]; strings.Contains(r, token[:8]) || !strings.HasPrefix(r, "error: ") {
		t.Errorf("reason with a token cut short stored as %q", r)
	}
	for i := 1; i < maxFoldAttempts; i++ {
		w.Fold(context.Background(), queued("PLAT/files#42"))
	}
	w.requeueFailed(context.Background(), "PLAT", "files")
	if len(st.failed) != 1 || st.attempts["PLAT|files|42"] != maxFoldAttempts {
		t.Errorf("at the bound: failed %v attempts %v, want the note given up", st.failed, st.attempts)
	}
}

// A gateway-class failure (timeout, 5xx, transport, refused key, rate
// limit) keeps the note, counts the attempt and holds the whole worker
// with a doubling backoff; a wake during the hold folds nothing; a rate
// limit's Retry-After wins when longer; a call that gets through clears
// the hold; past maxFoldAttempts the note is given up.
func TestFoldGatewayFailureHoldsTheWorker(t *testing.T) {
	for name, res := range map[string]inference.MergeResult{
		"timed out":  failed(inference.OutcomeTimedOut, llmwire.ErrCallCap),
		"upstream":   failed(inference.OutcomeError, fmt.Errorf("wrapped: %w", llmwire.ErrUpstream)),
		"auth":       failed(inference.OutcomeError, fmt.Errorf("wrapped: %w", llmwire.ErrAuth)),
		"transport":  failed(inference.OutcomeError, errors.New("dial tcp: connection refused")),
		"proxy page": failed(inference.OutcomeError, fmt.Errorf("wrapped: %w", llmwire.ErrMalformedResponse)),
		"rate limited": failed(inference.OutcomeError, &llmwire.RateLimitError{
			APIError: &llmwire.APIError{StatusCode: 429}, RetryAfter: time.Hour}),
	} {
		st := newFakeStore()
		st.queue = []store.QueuedNote{queued("PLAT/files#42"), queued("PLAT/files#43")}
		m := &fakeMerger{result: res}
		w := newWorker(st, m)
		clock := mergedAt
		w.now = func() time.Time { return clock }
		w.drain(context.Background())
		if len(m.prompts) != 1 || len(st.marked) != 0 || st.attempts["PLAT|files|42"] != 1 || len(st.revisions) != 0 {
			t.Errorf("%s: after one drain: calls %d marked %v attempts %v revisions %d; want one call, nothing marked, one attempt",
				name, len(m.prompts), st.marked, st.attempts, len(st.revisions))
		}
		want := backoffMin
		if name == "rate limited" {
			want = time.Hour
		}
		if !w.holding() || !w.retryAt.Equal(clock.Add(want)) {
			t.Errorf("%s: hold until %v, want %v from now", name, w.retryAt, want)
		}
		// The queue page sees the hold, its end and its cause, and no
		// work in flight.
		cause := map[string]string{"timed out": HoldTimeout, "auth": HoldKeyRefused, "rate limited": HoldRateLimit}[name]
		if cause == "" {
			cause = HoldUnavailable
		}
		if s := w.Status(); s.HoldUntil == nil || !s.HoldUntil.Equal(w.retryAt) || s.HoldCause != cause || s.Busy != nil {
			t.Errorf("%s: Status = %+v, want held until %v for %s, idle", name, s, w.retryAt, cause)
		}
		// A wake inside the hold folds nothing.
		w.drain(context.Background())
		if len(m.prompts) != 1 {
			t.Errorf("%s: a drain inside the hold made %d calls", name, len(m.prompts)-1)
		}
		// Past the hold the same note is tried again and the hold doubles.
		clock = w.retryAt
		w.drain(context.Background())
		if len(m.prompts) != 2 || st.attempts["PLAT|files|42"] != 2 {
			t.Errorf("%s: after the hold: calls %d attempts %v; want a second try of the same note", name, len(m.prompts), st.attempts)
		}
		if name != "rate limited" && !w.retryAt.Equal(clock.Add(2*backoffMin)) {
			t.Errorf("%s: second hold until %v, want doubled to %s", name, w.retryAt, 2*backoffMin)
		}
	}

	// The backoff caps, and a call that gets through clears the hold.
	st := newFakeStore()
	m := &fakeMerger{result: failed(inference.OutcomeError, errors.New("down"))}
	w := newWorker(st, m)
	clock := mergedAt
	w.now = func() time.Time { return clock }
	for i := 0; i < 8; i++ {
		w.Fold(context.Background(), queued("PLAT/files#42"))
		clock = w.retryAt
	}
	if w.backoff != backoffMax {
		t.Errorf("backoff after 8 failures = %s, want the cap %s", w.backoff, backoffMax)
	}
	m.result = okResult(nil, nil)
	w.Fold(context.Background(), queued("PLAT/files#43"))
	if w.holding() || w.backoff != 0 {
		t.Errorf("a call that got through left a hold: until %v backoff %s", w.retryAt, w.backoff)
	}
	if s := w.Status(); s.HoldUntil != nil || s.HoldCause != "" {
		t.Errorf("Status after a call got through = %+v, want no hold", s)
	}

	// Past maxFoldAttempts the note is given up: failed with its reason,
	// never consolidated, the rest of the queue untouched by it.
	st = newFakeStore()
	m = &fakeMerger{result: failed(inference.OutcomeError, errors.New("down"))}
	w = newWorker(st, m)
	w.now = func() time.Time { return mergedAt }
	for i := 1; i <= maxFoldAttempts; i++ {
		w.clearHold()
		if next := w.Fold(context.Background(), queued("PLAT/files#42")); next {
			t.Errorf("attempt %d: next = %v, want the drain ended by the hold", i, next)
		}
	}
	// The last attempt is counted once: the defer counted it, the failure
	// mark does not again.
	if len(st.marked) != 0 || st.attempts["PLAT|files|42"] != maxFoldAttempts || len(st.revisions) != 0 || st.failed["PLAT|files|42"] != "error: down" {
		t.Errorf("after %d attempts: marked %v attempts %v revisions %d failed %v; want given up as failed", maxFoldAttempts, st.marked, st.attempts, len(st.revisions), st.failed)
	}
	// Every defer and the mark named the delivery the fold read, so a note
	// delivered again meanwhile is never counted against or taken off.
	for _, d := range st.deliveries {
		if d != "d-PLAT/files#42" {
			t.Fatalf("deliveries = %v, want each the queued note's", st.deliveries)
		}
	}
	if len(st.deliveries) != maxFoldAttempts+1 {
		t.Errorf("deliveries = %d, want %d (%d defers and the mark)", len(st.deliveries), maxFoldAttempts+1, maxFoldAttempts)
	}

	// A defer the store refuses pauses the drain like a failed mark.
	st = newFakeStore()
	st.deferErr = errors.New("read-only")
	w = newWorker(st, &fakeMerger{result: failed(inference.OutcomeError, errors.New("down"))})
	if next := w.Fold(context.Background(), queued("PLAT/files#42")); next || len(st.marked) != 0 {
		t.Errorf("defer failed: next %v marked %v; want paused and unmarked", next, st.marked)
	}
	// A defer that finds no note to count (the repository removed
	// meanwhile) refused nothing: the gateway's hold stands, no write hold.
	st = newFakeStore()
	st.deferErr = sql.ErrNoRows
	w = newWorker(st, &fakeMerger{result: failed(inference.OutcomeError, errors.New("down"))})
	w.now = func() time.Time { return mergedAt }
	if next := w.Fold(context.Background(), queued("PLAT/files#42")); next || len(st.marked) != 0 || w.Status().HoldCause != HoldUnavailable || w.writeBackoff != 0 {
		t.Errorf("defer found no row: next %v marked %v cause %q write backoff %s; want the gateway's hold alone", next, st.marked, w.Status().HoldCause, w.writeBackoff)
	}
}

// A database busy past its timeout is temporary, like the gateway: the
// paid fold's note stays queued with its attempt counted and the worker
// holds. Any other store failure fails the note, never consolidated with
// nothing written. A busy project write after the repository's patch was
// written consolidates the note: its retry would fold that patch twice.
func TestFoldBusyDatabaseDefers(t *testing.T) {
	ctx := context.Background()
	st := newFakeStore()
	st.revisionErr = fmt.Errorf("insert revision: %w", store.ErrBusy)
	m := &fakeMerger{result: okResult(&inference.Description{Summary: "Der Service speichert Dateien.", Statements: []inference.Statement{}}, nil)}
	w := newWorker(st, m)
	w.now = func() time.Time { return mergedAt }
	if next := w.Fold(ctx, queued("PLAT/files#42")); next || len(st.marked) != 0 || st.attempts["PLAT|files|42"] != 1 || !w.holding() {
		t.Fatalf("busy revision write: next %v marked %v attempts %v holding %v; want deferred, held", next, st.marked, st.attempts, w.holding())
	}

	// The hold over, the store answering: the same note folds.
	w.clearHold()
	st.revisionErr = nil
	if next := w.Fold(ctx, queued("PLAT/files#42")); !next || len(st.marked) != 1 || len(st.revisions) != 1 {
		t.Fatalf("after the hold: next %v marked %v revisions %d", next, st.marked, len(st.revisions))
	}

	// A write the file refuses: the note stays queued, neither failed nor
	// marked (its rewrite is not thrown away), the worker under the write
	// hold, no attempt counted until its retry.
	st.revisionErr = fmt.Errorf("insert revision: %w", store.ErrFull)
	if next := w.Fold(ctx, queued("PLAT/files#43")); next || len(st.marked) != 1 || len(st.failed) != 0 || st.attempts["PLAT|files|42"] != 1 ||
		!w.holding() || w.Status().HoldCause != HoldWrite {
		t.Fatalf("disk full: next %v marked %v failed %v attempts %v holding %v cause %q; want kept under a write hold",
			next, st.marked, st.failed, st.attempts, w.holding(), w.Status().HoldCause)
	}
	// A write that fails for its content would fail at every retry: the
	// note's own failure, with its reason, the queue goes on, no hold.
	w.clearHold()
	st.revisionErr = errors.New("CHECK constraint failed")
	if next := w.Fold(ctx, queued("PLAT/files#43")); !next || len(st.marked) != 1 || w.holding() ||
		st.failed["PLAT|files|42"] != "repository revision write failed: CHECK constraint failed" {
		t.Fatalf("content refused: next %v marked %v holding %v failed %v; want failed, no hold", next, st.marked, w.holding(), st.failed)
	}
	// The write hold never shortens a hold already on: a rate limit's ask
	// outlasts it, cause and all.
	w.clearHold()
	w.hold(ctx, HoldRateLimit, time.Hour)
	w.holdWrite(ctx, errors.New("disk full"))
	if s := w.Status(); !w.retryAt.Equal(mergedAt.Add(time.Hour)) || s.HoldCause != HoldRateLimit {
		t.Errorf("write hold inside a rate limit: until %v cause %q, want the hour kept", w.retryAt, s.HoldCause)
	}
	// A write cut by the shutdown is no refusal: no hold.
	w.clearHold()
	cut, cancel := context.WithCancel(ctx)
	cancel()
	w.holdWrite(cut, cut.Err())
	if w.holding() {
		t.Error("a cancelled write held the worker")
	}
	// The disk without room: an idle worker neither holds nor logs; one
	// with a note finds it before any call, held like a refused write.
	st = newFakeStore()
	m = &fakeMerger{result: okResult(nil, nil)}
	w = newWorker(st, m).WithDiskCheck(func() error { return errors.New("12 bytes free") })
	w.now = func() time.Time { return mergedAt }
	w.drain(ctx)
	if w.holding() || w.writeBackoff != 0 {
		t.Errorf("disk low, nothing queued: holding %v backoff %s, want no hold", w.holding(), w.writeBackoff)
	}
	st.queue = []store.QueuedNote{queued("PLAT/files#44")}
	w.drain(ctx)
	if len(m.prompts) != 0 || !w.holding() || w.Status().HoldCause != HoldWrite || len(st.marked) != 0 || len(st.failed) != 0 {
		t.Errorf("disk low: calls %d holding %v cause %q marked %v failed %v; want no call, a write hold",
			len(m.prompts), w.holding(), w.Status().HoldCause, st.marked, st.failed)
	}

	// A page read failing otherwise than busy fails the note too, unpaid.
	st = newFakeStore()
	st.pageErr = errors.New("malformed row")
	m = &fakeMerger{result: okResult(nil, nil)}
	w = newWorker(st, m)
	if next := w.Fold(ctx, queued("PLAT/files#42")); !next || len(st.marked) != 0 || len(m.prompts) != 0 ||
		st.failed["PLAT|files|42"] != "repository page read failed: malformed row" {
		t.Fatalf("page read failed: next %v marked %v calls %d failed %v", next, st.marked, len(m.prompts), st.failed)
	}

	// The project's write busy after the repository's revision: the note
	// consolidated, the repository's patch written once, the worker held.
	st = newFakeStore()
	st.pages[pageKey(store.ScopeProject, "PLAT", "")] = store.Page{Scope: store.ScopeProject, ProjectKey: "PLAT", RevisionID: 7, Revision: 1, Summary: "Das Projekt."}
	st.projectRevisionErr = store.ErrBusy
	m = &fakeMerger{result: okResult(
		&inference.Description{Summary: "Der Service speichert Dateien.", Statements: []inference.Statement{{Kind: "rule", Name: "Neu", Text: "Neu."}}},
		&inference.Description{Summary: "Das Projekt, neu.", Statements: []inference.Statement{}})}
	w = newWorker(st, m)
	w.now = func() time.Time { return mergedAt }
	if next := w.Fold(ctx, queued("PLAT/files#42")); !next || len(st.marked) != 1 || len(st.revisions) != 1 || st.attempts["PLAT|files|42"] != 0 || !w.holding() {
		t.Fatalf("project busy: next %v marked %v revisions %d attempts %v holding %v; want consolidated, held",
			next, st.marked, len(st.revisions), st.attempts, w.holding())
	}
	// With no repository patch nothing is written twice: deferred.
	st = newFakeStore()
	st.projectRevisionErr = store.ErrBusy
	m = &fakeMerger{result: okResult(nil, &inference.Description{Summary: "Das Projekt, neu.", Statements: []inference.Statement{}})}
	w = newWorker(st, m)
	w.now = func() time.Time { return mergedAt }
	if next := w.Fold(ctx, queued("PLAT/files#42")); next || len(st.marked) != 0 || st.attempts["PLAT|files|42"] != 1 {
		t.Fatalf("project busy, no repository patch: next %v marked %v attempts %v; want deferred", next, st.marked, st.attempts)
	}
	// The project's write refused by the file: after the repository's
	// revision the note is done all the same, the hold left to the mark
	// (here written); with none written it stays queued under the write
	// hold, neither failed nor counted.
	st = newFakeStore()
	st.pages[pageKey(store.ScopeProject, "PLAT", "")] = store.Page{Scope: store.ScopeProject, ProjectKey: "PLAT", RevisionID: 7, Revision: 1, Summary: "Das Projekt."}
	st.projectRevisionErr = store.ErrFull
	m = &fakeMerger{result: okResult(
		&inference.Description{Summary: "Der Service speichert Dateien.", Statements: []inference.Statement{{Kind: "rule", Name: "Neu", Text: "Neu."}}},
		&inference.Description{Summary: "Das Projekt, neu.", Statements: []inference.Statement{}})}
	w = newWorker(st, m)
	w.now = func() time.Time { return mergedAt }
	if next := w.Fold(ctx, queued("PLAT/files#42")); !next || len(st.marked) != 1 || len(st.revisions) != 1 || w.holding() || w.writeBackoff != 0 {
		t.Fatalf("project refused: next %v marked %v revisions %d holding %v backoff %s; want consolidated, no hold",
			next, st.marked, len(st.revisions), w.holding(), w.writeBackoff)
	}
	st = newFakeStore()
	st.projectRevisionErr = store.ErrFull
	m = &fakeMerger{result: okResult(nil, &inference.Description{Summary: "Das Projekt, neu.", Statements: []inference.Statement{}})}
	w = newWorker(st, m)
	w.now = func() time.Time { return mergedAt }
	if next := w.Fold(ctx, queued("PLAT/files#42")); next || len(st.marked) != 0 || len(st.failed) != 0 || st.attempts["PLAT|files|42"] != 0 ||
		w.Status().HoldCause != HoldWrite {
		t.Fatalf("project refused, no repository patch: next %v marked %v failed %v attempts %v cause %q; want kept under a write hold",
			next, st.marked, st.failed, st.attempts, w.Status().HoldCause)
	}

	// A busy page read before the call defers too, and pays for nothing.
	st = newFakeStore()
	st.pageErr = store.ErrBusy
	m = &fakeMerger{result: okResult(nil, nil)}
	w = newWorker(st, m)
	w.now = func() time.Time { return mergedAt }
	if next := w.Fold(ctx, queued("PLAT/files#42")); next || len(st.marked) != 0 || st.attempts["PLAT|files|42"] != 1 || len(m.prompts) != 0 || !w.holding() {
		t.Fatalf("busy page read: next %v marked %v attempts %v calls %d", next, st.marked, st.attempts, len(m.prompts))
	}
}

func TestRender(t *testing.T) {
	q := queued("PLAT/files#42")
	q.TicketKey, q.ChangeKind = "", ""
	q.Body = json.RawMessage(`{"components":[{"name":"x"}]}`)
	empty := store.Page{}
	out := render(prompts.Merge, q, existingRepoPage(), empty, limits)
	for _, ph := range []string{"{repo}", "{project}", "{note_count}", "{notes}", "{problems}", "{repo_max_statements}",
		"{project_max_statements}", "{repo_max_chars}", "{project_max_chars}", "{repo_description}", "{project_description}",
		"{diagram_rules}", "{diagram_max_nodes}", "{diagram_max_edges}", "{max_diagrams}"} {
		if strings.Contains(out, ph) {
			t.Errorf("placeholder %s left in the prompt", ph)
		}
	}
	for _, want := range []string{"`files`", "`PLAT`", "### PR PLAT/files#42 (ticket none, kind unknown, merged 2026-10-20)", "1 note of repository `files` in project `PLAT`", noProblems,
		"Der Service speichert Dateien.", "### [s1] component: Uploader\n\nNimmt Dateien an.",
		noneYet, `{"components":[{"name":"x"}]}`, "At most 4 nodes", "and 3 edges", "At most 1 statement diagrams on a page", "null keeps the diagram",
		// A PR-taught statement is marked, the prompt naming the mark: a
		// drop of one unmarked is judged by the tree.
		"Files: internal/files/upload.go\n\nLearned from pull requests.\n", `not marked "Learned from pull requests."`} {
		if !strings.Contains(out, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
	if n := strings.Count(out, "_None yet"); n != 1 {
		t.Errorf("_None yet appears %d times, want once (the project page only)", n)
	}
}

func TestDescribe(t *testing.T) {
	// An empty page says every statement is new, or the model numbers its
	// own and invents ids; a page only read says no more than that it is
	// empty. The baseline renderings say the same.
	if got := describe(store.Page{RevisionID: 0, Summary: "ignored"}); got != noneYet {
		t.Errorf("describe(no revision) = %q", got)
	}
	if got := describeRead(store.Page{}); got != "_None yet._" {
		t.Errorf("describeRead(no revision) = %q", got)
	}
	bare := store.Page{RevisionID: 1, Summary: "Werkzeuge."}
	for name, got := range map[string]string{"describe": describe(bare), "describeSourced": describeSourced(bare, nil), "describeTaught": describeTaught(bare)} {
		if got != "Werkzeuge.\n"+noStatementsYet {
			t.Errorf("%s(no statements) = %q", name, got)
		}
	}
	if got := describeSourced(store.Page{}, nil); got != noneYet {
		t.Errorf("describeSourced(no revision) = %q", got)
	}
	if got := describeRead(bare); got != "Werkzeuge.\n" {
		t.Errorf("describeRead(no statements) = %q", got)
	}
	p := existingRepoPage()
	p.Statements = append(p.Statements, store.Statement{ID: "s2", Kind: "rule", Name: "R", Text: "T"})
	got := describe(p)
	want := "Der Service speichert Dateien.\n\n### [s1] component: Uploader\n\nNimmt Dateien an.\n\nFiles: internal/files/upload.go\n\n### [s2] rule: R\n\nT\n"
	if got != want {
		t.Errorf("describe =\n%q\nwant\n%q", got, want)
	}
	// A multi-paragraph text stays under its heading, every paragraph
	// attributable to the id.
	p.Statements[1].Text = "Absatz eins.\n\nAbsatz zwei."
	if got := describe(p); !strings.Contains(got, "### [s2] rule: R\n\nAbsatz eins.\n\nAbsatz zwei.\n") {
		t.Errorf("describe with paragraphs = %q", got)
	}
	// A sub-heading and a list stay inside the statement: #### under the
	// frame's ###, never a statement of its own.
	p.Statements[1].Text = "#### Ablauf\n\n- eins\n- zwei"
	if got := describe(p); !strings.Contains(got, "### [s2] rule: R\n\n#### Ablauf\n\n- eins\n- zwei\n") {
		t.Errorf("describe with layout = %q", got)
	}
	// TRANSITIONAL(lost-layout): Remove when no current revision's text is
	// markup.LayoutLost.
	//
	// A text stored on one line (loom's, 2026-11-01) is asked for again: the
	// summary as none, the statement as an edit; a page only read shows it
	// as it is.
	flat := "Zweck und Abgrenzung `loom` ist ein Chat. #### Struktur Das Repository hat Teile."
	p.Summary, p.Statements[1].Text = flat, flat
	got = describe(p)
	if !strings.HasPrefix(got, lostSummary+flat+"\n") || !strings.Contains(got, "### [s2] rule: R\n\n"+flat+"\n"+lostText) {
		t.Errorf("describe with lost layout = %q", got)
	}
	if got := describeRead(p); strings.Contains(got, lostSummary) || strings.Contains(got, lostText) {
		t.Errorf("describeRead marks a lost layout: %q", got)
	}
	// A statement the step must leave alone is never asked for: its edit
	// would be struck, the call paid for nothing.
	if got := describePage(p, pageView{newer: map[string]string{"s2": byNewerPR}}); strings.Contains(got, lostText) {
		t.Errorf("a statement left alone is asked for again: %q", got)
	}
}

// A statement and a page are as long as their subject needs: a repository
// text and a project summary of 100000 runes each are taken, and the
// chars stored are the prose runes.
// A file list stored so stays when an edit returns it unchanged, a path
// with a space included: only a new or changed list loses a bad path.
func TestFoldKeepsAStoredFileList(t *testing.T) {
	st := newFakeStore()
	page := existingRepoPage()
	page.Statements[0].Files = []string{"docs/Design Notes.md"}
	st.pages[pageKey(store.ScopeRepository, "PLAT", "files")] = page
	newWorker(st, &fakeMerger{result: okResult(&inference.Description{Summary: "Der Service.", Statements: []inference.Statement{
		{ID: str("s1"), Kind: "component", Name: "Uploader", Text: "Nimmt Dateien an, neu.", Files: []string{"docs/Design Notes.md"}}},
		Added: []inference.Statement{}}, nil)}).Fold(context.Background(), queued("PLAT/files#42"))
	if len(st.revisions) != 1 || !slices.Equal(st.revisions[0].Statements[0].Files, []string{"docs/Design Notes.md"}) {
		t.Fatalf("revisions = %+v, want the stored file kept", st.revisions)
	}
	// An edit whose every new path is bad keeps the stored list, never none.
	st = newFakeStore()
	st.pages[pageKey(store.ScopeRepository, "PLAT", "files")] = existingRepoPage()
	newWorker(st, &fakeMerger{result: okResult(&inference.Description{Summary: "Der Service.", Statements: []inference.Statement{
		{ID: str("s1"), Kind: "component", Name: "Uploader", Text: "Nimmt Dateien an.", Files: []string{"a/b.go (handler)"}}},
		Added: []inference.Statement{}}, nil)}).Fold(context.Background(), queued("PLAT/files#43"))
	if len(st.revisions) != 1 || !slices.Equal(st.revisions[0].Statements[0].Files, []string{"internal/files/upload.go"}) {
		t.Fatalf("revisions = %+v, want the stored files kept", st.revisions)
	}
}

func TestFoldLongDescriptionsTaken(t *testing.T) {
	st := newFakeStore()
	st.pages[pageKey(store.ScopeRepository, "PLAT", "files")] = existingRepoPage()
	text := strings.Repeat("ä", 100000) + "\n\n" + strings.Repeat("b", 20)
	repo := &inference.Description{Summary: "s", Statements: []inference.Statement{{Kind: "rule", Name: "n", Text: text}}}
	project := &inference.Description{Summary: strings.Repeat("p", 100000), Statements: nil}
	newWorker(st, &fakeMerger{result: okResult(repo, project)}).Fold(context.Background(), queued("PLAT/files#42"))
	if len(st.revisions) != 2 {
		t.Fatalf("revisions = %+v, want both taken", st.revisions)
	}
	// The summary, the new statement's name and text, and the stored
	// statement the patch did not name (Uploader, Nimmt Dateien an.).
	if want := 1 + 1 + 100000 + 2 + 20 + 8 + 17; st.revisions[0].Chars != want {
		t.Errorf("chars = %d, want the prose runes %d", st.revisions[0].Chars, want)
	}
}

// An id a past revision used and a later fold dropped is never reissued:
// the page holds s1, the history once held s3, the new statement is s4.
func TestNewStatementIDNeverReusesADroppedOne(t *testing.T) {
	st := newFakeStore()
	st.pages[pageKey(store.ScopeRepository, "PLAT", "files")] = existingRepoPage()
	st.history = map[string][]string{pageKey(store.ScopeRepository, "PLAT", "files"): {"s1", "s2", "s3"}}
	desc := &inference.Description{Summary: "s", Statements: []inference.Statement{
		{ID: str("s1"), Kind: "component", Name: "Uploader", Text: "Nimmt Dateien an."},
		{Kind: "rule", Name: "Neu", Text: "t"},
	}}
	newWorker(st, &fakeMerger{result: okResult(desc, nil)}).Fold(context.Background(), queued("PLAT/files#42"))
	if len(st.revisions) != 1 || len(st.revisions[0].Statements) != 2 || st.revisions[0].Statements[1].ID != "s4" {
		t.Fatalf("revisions = %+v, want the new statement as s4", st.revisions)
	}
}

// A paid call's ledger row the store refused is kept, never dropped: the
// next item writes it before any call, held while the store refuses, so
// the day's budget counts every call paid.
func TestDrainWritesAKeptCallRowFirst(t *testing.T) {
	st := newFakeStore()
	st.queue = []store.QueuedNote{queued("PLAT/files#1")}
	st.callErr = store.ErrFull
	m := &fakeMerger{result: okResult(nil, nil)}
	w := newWorker(st, m)
	clock := mergedAt
	w.now = func() time.Time { return clock }
	w.drain(context.Background())
	if len(m.prompts) != 1 || len(w.unledgered) != 1 || len(st.marked) != 1 {
		t.Fatalf("after the refused row: calls %d kept %d marked %v, want the fold done, its row kept", len(m.prompts), len(w.unledgered), st.marked)
	}
	// Still refused: the next item holds before its call.
	next := queued("PLAT/files#2")
	next.PRID = 43
	st.queue = []store.QueuedNote{next}
	w.drain(context.Background())
	if len(m.prompts) != 1 || !w.holding() || w.Status().HoldCause != HoldWrite || len(w.unledgered) != 1 {
		t.Fatalf("row refused again: calls %d holding %v cause %q kept %d, want no call, a write hold", len(m.prompts), w.holding(),
			w.Status().HoldCause, len(w.unledgered))
	}
	// The store back: the kept row first, then the next fold's.
	clock, st.callErr = w.retryAt, nil
	w.drain(context.Background())
	if len(m.prompts) != 2 || len(w.unledgered) != 0 || w.writeBackoff != 0 {
		t.Fatalf("store back: calls %d kept %d backoff %s, want the second fold, nothing kept", len(m.prompts), len(w.unledgered), w.writeBackoff)
	}
	n := len(st.calls)
	if n < 2 || st.calls[n-2].SourcePR != "PLAT/files#1" || st.calls[n-1].SourcePR != "PLAT/files#2" {
		t.Fatalf("rows written = %+v, want #1's kept row, then #2's", st.calls)
	}
	// The kept row carries when it was paid, not when it was written.
	if !st.calls[n-2].PaidAt.Equal(mergedAt) {
		t.Errorf("kept row paid at %v, want %v", st.calls[n-2].PaidAt, mergedAt)
	}
}

// A mark the store refuses for a reason that is not its lock (a full disk)
// pauses the drain and holds the worker, longer each time; the folded
// note's mark is retried, its paid fold never made again; a write that
// gets through clears the hold's backoff, and the gateway's own clearing
// of the hold does not.
func TestDrainPausesWhenTheMarkFails(t *testing.T) {
	st := newFakeStore()
	st.queue = []store.QueuedNote{queued("PLAT/files#1"), queued("PLAT/files#2")}
	st.markErr = store.ErrFull
	// The call row refused too: kept, no hold of its own, so one fold
	// raises the backoff once, not twice (TestDrainWritesAKeptCallRowFirst).
	st.callErr = store.ErrFull
	m := &fakeMerger{result: okResult(nil, nil)}
	w := newWorker(st, m)
	clock := mergedAt
	w.now = func() time.Time { return clock }
	w.drain(context.Background())
	if len(m.prompts) != 1 || st.nextQueuedN != 1 {
		t.Errorf("drain folded %d notes after %d reads, want one of each", len(m.prompts), st.nextQueuedN)
	}
	if s := w.Status(); !w.holding() || s.HoldCause != HoldWrite || !w.retryAt.Equal(clock.Add(backoffMin)) {
		t.Fatalf("after a refused mark: holding %v cause %q until %v, want a write hold of %s", w.holding(), s.HoldCause, w.retryAt, backoffMin)
	}
	// Inside the hold nothing is folded; past it the folded note's mark is
	// tried again before anything else, never its call: refused again,
	// the hold doubles and nothing is paid.
	w.drain(context.Background())
	if len(m.prompts) != 1 {
		t.Errorf("a drain inside the hold made %d calls", len(m.prompts)-1)
	}
	clock = w.retryAt
	st.queue = nil
	w.drain(context.Background())
	if len(m.prompts) != 1 || !w.retryAt.Equal(clock.Add(2*backoffMin)) || w.Status().HoldCause != HoldWrite || len(w.unmarked) != 1 {
		t.Errorf("second refused mark: calls %d hold until %v cause %q unmarked %d, want no call, doubled to %s",
			len(m.prompts), w.retryAt, w.Status().HoldCause, len(w.unmarked), 2*backoffMin)
	}
	// The store writing again: marked without a call, the backoff
	// forgotten.
	clock = w.retryAt
	st.markErr, st.callErr = nil, nil
	w.drain(context.Background())
	if len(m.prompts) != 1 || len(st.marked) != 1 || w.holding() || w.writeBackoff != 0 || len(w.unmarked) != 0 {
		t.Errorf("store back: calls %d marked %v holding %v backoff %s, want marked, no call, no hold", len(m.prompts), st.marked, w.holding(), w.writeBackoff)
	}
	if st.attempts == nil {
		st.attempts = map[string]int{}
	}
	// The same PR delivered again: queued anew, not the marked one.
	st.marked = st.marked[:0]
	// A note whose writes are refused at every attempt is given up at
	// maxFoldAttempts, its last count taking the place of a call: failed,
	// never consolidated, counted once.
	st.attempts["PLAT|files|42"] = maxFoldAttempts - 1
	w.writeBackoff, w.heldNote = backoffMin, "d-PLAT/files#1"
	st.queue = []store.QueuedNote{queued("PLAT/files#1")}
	calls := len(m.prompts)
	w.drain(context.Background())
	if len(m.prompts) != calls || len(st.marked) != 0 || st.failed["PLAT|files|42"] == "" || st.attempts["PLAT|files|42"] != maxFoldAttempts ||
		w.writeBackoff != 0 {
		t.Errorf("given up: calls %d marked %v failed %v attempts %v backoff %s, want failed with no call, counted once",
			len(m.prompts)-calls, st.marked, st.failed, st.attempts, w.writeBackoff)
	}
}

// The retry of a note held by a refused write counts its attempt before
// the call; a failure of that call counts none more, so one retry costs
// the note one of its maxFoldAttempts, whichever way it fails.
func TestRefusedWriteRetryCountsOnce(t *testing.T) {
	for name, res := range map[string]inference.MergeResult{
		"gateway":       failed(inference.OutcomeError, errors.New("down")),
		"call-specific": failed(inference.OutcomeUnparseable, errors.New("boom")),
	} {
		st := newFakeStore()
		st.queue = []store.QueuedNote{queued("PLAT/files#42")}
		w := newWorker(st, &fakeMerger{result: res})
		w.now = func() time.Time { return mergedAt }
		w.writeBackoff, w.heldNote = backoffMin, "d-PLAT/files#42"
		w.drain(context.Background())
		if st.attempts["PLAT|files|42"] != 1 || len(st.marked) != 0 {
			t.Errorf("%s: attempts %v marked %v, want one attempt, unmarked", name, st.attempts, st.marked)
		}
		if name == "call-specific" && st.failed["PLAT|files|42"] == "" {
			t.Errorf("%s: failed %v, want the note failed", name, st.failed)
		}
	}
	// Near the bound the gateway's failure after the count keeps the note,
	// counted once; at it the count gives the note up before any call
	// (TestDrainPausesWhenTheMarkFails).
	st := newFakeStore()
	st.queue = []store.QueuedNote{queued("PLAT/files#42")}
	st.attempts = map[string]int{"PLAT|files|42": maxFoldAttempts - 2}
	w := newWorker(st, &fakeMerger{result: failed(inference.OutcomeError, errors.New("down"))})
	w.now = func() time.Time { return mergedAt }
	w.writeBackoff, w.heldNote = backoffMin, "d-PLAT/files#42"
	w.drain(context.Background())
	if st.attempts["PLAT|files|42"] != maxFoldAttempts-1 || len(st.failed) != 0 {
		t.Errorf("under the bound: attempts %v failed %v, want one more, kept", st.attempts, st.failed)
	}

	// A note that met no refusal of its own, behind a write hold a run's
	// write or the disk check set, pays its call uncounted.
	st = newFakeStore()
	st.queue = []store.QueuedNote{queued("PLAT/files#42")}
	m := &fakeMerger{result: okResult(nil, nil)}
	w = newWorker(st, m)
	w.now = func() time.Time { return mergedAt }
	w.writeBackoff = backoffMin
	w.drain(context.Background())
	if st.attempts["PLAT|files|42"] != 0 || len(m.prompts) != 1 || len(st.marked) != 1 {
		t.Errorf("other note: attempts %v calls %d marked %v, want folded uncounted", st.attempts, len(m.prompts), st.marked)
	}

	// The held note delivered again meanwhile: its count finds the new
	// note, the old one is not paid for.
	st = newFakeStore()
	st.deferReplaced = true
	st.queue = []store.QueuedNote{queued("PLAT/files#42")}
	m = &fakeMerger{result: okResult(nil, nil)}
	w = newWorker(st, m)
	w.now = func() time.Time { return mergedAt }
	w.writeBackoff, w.heldNote = backoffMin, "d-PLAT/files#42"
	if counted, fold, next := w.noteWritable(context.Background(), queued("PLAT/files#42")); counted != 0 || fold || !next {
		t.Errorf("replaced: counted %d fold %v next %v, want no fold, the drain going on", counted, fold, next)
	}
}

// Stop lets the fold in flight finish; past the grace it cancels it.
func TestStopWaitsForTheFoldThenCancels(t *testing.T) {
	st := newFakeStore()
	st.queue = []store.QueuedNote{queued("PLAT/files#1")}
	m := newBlockingMerger()
	w := newWorker(st, m)
	w.Start(context.Background())
	<-m.started
	done := make(chan struct{})
	go func() { w.Stop(waittest.HangGuard); close(done) }()
	select {
	case <-done:
		t.Fatal("Stop returned while the fold was still running")
	case <-time.After(50 * time.Millisecond):
	}
	close(m.block)
	waittest.Done(t, "Stop returning after the fold", done)
	if len(st.marked) != 1 {
		t.Errorf("marked = %v, want the fold in flight finished", st.marked)
	}

	st = newFakeStore()
	st.queue = []store.QueuedNote{queued("PLAT/files#1")}
	m = newBlockingMerger()
	w = newWorker(st, m)
	w.Start(context.Background())
	<-m.started
	w.Stop(20 * time.Millisecond)
	if m.ctx == nil || m.ctx.Err() == nil {
		t.Error("the fold was not cancelled past the grace")
	}
}

// blockingMerger holds its first call until block closes or the ctx ends.
type blockingMerger struct {
	block   chan struct{}
	started chan struct{}
	ctx     context.Context
	once    sync.Once
}

func newBlockingMerger() *blockingMerger {
	return &blockingMerger{block: make(chan struct{}), started: make(chan struct{})}
}

func (m *blockingMerger) Merge(ctx context.Context, _ inference.MergeRequest) inference.MergeResult {
	m.ctx = ctx
	m.once.Do(func() { close(m.started) })
	select {
	case <-m.block:
	case <-ctx.Done():
	}
	return okResult(nil, nil)
}

func TestDrainOldestFirst(t *testing.T) {
	st := newFakeStore()
	for _, pr := range []string{"PLAT/files#1", "PLAT/files#2", "PLAT/files#3"} {
		q := queued(pr)
		q.PRID = len(st.queue) + 1
		st.queue = append(st.queue, q)
	}
	m := &fakeMerger{result: okResult(nil, nil)}
	w := newWorker(st, m)
	w.drain(context.Background())
	if len(m.prompts) != 3 {
		t.Fatalf("folded %d notes, want 3", len(m.prompts))
	}
	for i, want := range []string{"PR PLAT/files#1 (", "PR PLAT/files#2 (", "PR PLAT/files#3 ("} {
		if !strings.Contains(m.prompts[i], want) {
			t.Errorf("fold %d prompt lacks %q", i, want)
		}
	}
	if len(st.marked) != 3 || st.marked[0] != "PLAT|files|1" || st.marked[2] != "PLAT|files|3" {
		t.Errorf("marked = %v", st.marked)
	}
	if st.nextQueuedN != 4 {
		t.Errorf("NextQueued called %d times, want 4 (three notes, then none)", st.nextQueuedN)
	}
	if len(st.queue) != 0 {
		t.Errorf("queue left = %+v", st.queue)
	}
}

// A paused queue takes nothing, a store that cannot say counts as paused;
// lifted, the notes fold.
func TestDrainPaused(t *testing.T) {
	st := newFakeStore()
	st.queue = []store.QueuedNote{queued("PLAT/files#1")}
	st.pause = &store.Pause{At: time.Now()}
	m := &fakeMerger{result: okResult(nil, nil)}
	w := newWorker(st, m)
	w.drain(context.Background())
	if len(m.prompts) != 0 || st.nextQueuedN != 0 {
		t.Fatalf("paused: folded %d after %d reads, want nothing taken", len(m.prompts), st.nextQueuedN)
	}
	st.pause, st.pauseErr = nil, errors.New("database is locked")
	w.drain(context.Background())
	if len(m.prompts) != 0 {
		t.Fatalf("pause unreadable: folded %d, want none", len(m.prompts))
	}
	st.pauseErr = nil
	w.drain(context.Background())
	if len(m.prompts) != 1 {
		t.Errorf("resumed: folded %d, want the note", len(m.prompts))
	}
}

func TestDrainStopsOnQueueError(t *testing.T) {
	st := newFakeStore()
	st.queue = []store.QueuedNote{queued("PLAT/files#1")}
	st.queueErr = errors.New("db down")
	m := &fakeMerger{result: okResult(nil, nil)}
	newWorker(st, m).drain(context.Background())
	if len(m.prompts) != 0 || st.nextQueuedN != 1 {
		t.Errorf("drain folded %d notes after %d reads, want none", len(m.prompts), st.nextQueuedN)
	}
}

func TestDrainStopsOnContext(t *testing.T) {
	st := newFakeStore()
	st.queue = []store.QueuedNote{queued("PLAT/files#1")}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	newWorker(st, &fakeMerger{result: okResult(nil, nil)}).drain(ctx)
	if st.nextQueuedN != 0 {
		t.Errorf("drain read the queue %d times on a cancelled context", st.nextQueuedN)
	}
}

func TestWakeNeverBlocks(t *testing.T) {
	w := newWorker(newFakeStore(), &fakeMerger{result: okResult(nil, nil)})
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.Wake()
		w.Wake()
		w.Wake()
	}()
	waittest.Done(t, "three Wakes returning", done)
	if len(w.wake) != 1 {
		t.Errorf("pending wakes = %d, want one", len(w.wake))
	}
}
