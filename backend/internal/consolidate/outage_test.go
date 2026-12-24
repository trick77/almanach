package consolidate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/trick77/almanach/internal/baseline"
	"github.com/trick77/almanach/internal/inference"
	"github.com/trick77/almanach/internal/store"
	"github.com/trick77/ship/kit/logging"
)

var errDown = errors.New("db down")

// outageStore is a runStore whose failAt-th call of one method does not
// answer; every other call does.
type outageStore struct {
	*runStore
	method string
	failAt int
	seen   int
}

func (s *outageStore) down(method string) error {
	if method != s.method {
		return nil
	}
	if s.seen++; s.seen == s.failAt {
		return errDown
	}
	return nil
}

func (s *outageStore) NextRun(ctx context.Context) (store.BaselineRun, bool, error) {
	if err := s.down("NextRun"); err != nil {
		return store.BaselineRun{}, false, err
	}
	return s.runStore.NextRun(ctx)
}

func (s *outageStore) SourceRepos(ctx context.Context, key string) ([]store.SourceRepo, error) {
	if err := s.down("SourceRepos"); err != nil {
		return nil, err
	}
	return s.runStore.SourceRepos(ctx, key)
}

func (s *outageStore) DocumentedRun(ctx context.Context, key, slug string) (store.BaselineRun, bool, error) {
	if err := s.down("DocumentedRun"); err != nil {
		return store.BaselineRun{}, false, err
	}
	return s.runStore.DocumentedRun(ctx, key, slug)
}

func (s *outageStore) CurrentPage(ctx context.Context, scope, project, repo string) (store.Page, bool, error) {
	if err := s.down("CurrentPage"); err != nil {
		return store.Page{}, false, err
	}
	return s.runStore.CurrentPage(ctx, scope, project, repo)
}

func (s *outageStore) Shared(ctx context.Context, key, slug string) ([]store.SharedRepo, error) {
	if err := s.down("Shared"); err != nil {
		return nil, err
	}
	return s.runStore.Shared(ctx, key, slug)
}

func (s *outageStore) Messaging(ctx context.Context) (store.Messages, error) {
	if err := s.down("Messaging"); err != nil {
		return store.Messages{}, err
	}
	return s.runStore.Messaging(ctx)
}

func (s *outageStore) Interfaces(ctx context.Context) (store.Interfaces, error) {
	if err := s.down("Interfaces"); err != nil {
		return store.Interfaces{}, err
	}
	return s.runStore.Interfaces(ctx)
}

func (s *outageStore) NextStatementID(ctx context.Context, scope, project, repo string) (int, error) {
	if err := s.down("NextStatementID"); err != nil {
		return 0, err
	}
	return s.runStore.NextStatementID(ctx, scope, project, repo)
}

func (s *outageStore) SourceRepoCount(ctx context.Context, key string) (int, error) {
	if err := s.down("SourceRepoCount"); err != nil {
		return 0, err
	}
	return s.runStore.SourceRepoCount(ctx, key)
}

func (s *outageStore) IsSourceRepo(ctx context.Context, key, slug string) (bool, error) {
	if err := s.down("IsSourceRepo"); err != nil {
		return false, err
	}
	return s.runStore.IsSourceRepo(ctx, key, slug)
}

func (s *outageStore) DepartureDue(ctx context.Context, key string) (bool, error) {
	if err := s.down("DepartureDue"); err != nil {
		return false, err
	}
	return s.runStore.DepartureDue(ctx, key)
}

func (s *outageStore) DepartedRepos(ctx context.Context, key string) ([]string, error) {
	if err := s.down("DepartedRepos"); err != nil {
		return nil, err
	}
	return s.runStore.DepartedRepos(ctx, key)
}

// with puts an outage of the failAt-th call of method into the world, its
// log as the service writes it.
func (x world) with(method string, failAt int) (*outageStore, *bytes.Buffer) {
	st := &outageStore{runStore: x.st, method: method, failAt: failAt}
	x.w.store, x.w.base.Store = st, st
	var logs bytes.Buffer
	x.w.log = slog.New(logging.NewECSHandler(&logs, slog.LevelInfo, "almanach", "test", nil))
	return st, &logs
}

// outageLine is the one log line of the outage, decoded.
func outageLine(t *testing.T, logs *bytes.Buffer) map[string]any {
	t.Helper()
	var found []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		if msg, _ := m["error.message"].(string); strings.Contains(msg, errDown.Error()) {
			found = append(found, m)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%d lines name the outage, want 1:\n%s", len(found), logs)
	}
	return found[0]
}

// A read the store does not answer pauses the drain wherever in the run it
// comes: the run stays open with no failure counted, the log names the read
// and the run, and the next drain takes the run to its end. Each read is
// made to fail at every place a run asks it.
func TestRun_StoreOutagePausesTheDrain(t *testing.T) {
	login := inference.PatchResult{Call: called, Patch: inference.Patch{Summary: ref("Ein Service."),
		Statements: []inference.Statement{stmt(nil, "rule", "Login", "Zweistufig.", "auth/login.go")}}}
	for method, want := range map[string][]string{
		"NextRun":         {"run queue read failed"},
		"SourceRepos":     {"source repos read failed, drain paused"},
		"Shared":          {"shared repositories read failed, drain paused"},
		"Messaging":       {"topics read failed, drain paused"},
		"Interfaces":      {"interfaces read failed, drain paused"},
		"CurrentPage":     {"repository page read failed, drain paused", "project page read failed, drain paused"},
		"NextStatementID": {"statement id read failed, drain paused"},
		"SourceRepoCount": {"project source read failed, drain paused"},
		"DepartedRepos":   {"deactivated repositories read failed, drain paused"},
	} {
		t.Run(method, func(t *testing.T) {
			got := map[string]bool{}
			for failAt := 1; ; failAt++ {
				x := newWorld(t, 16)
				x.queue(store.RunFull, "")
				cat := inference.CatalogueResult{Call: called, Catalogue: inference.Catalogue{Subjects: []inference.Subject{
					{Name: "Anmeldung", Purpose: "Login.", Paths: []string{"auth/"}}}}}
				// Enough for a call paid again after the outage.
				x.models.catalogue = slices.Repeat([]inference.CatalogueResult{cat}, 4)
				x.models.patches = slices.Repeat([]inference.PatchResult{login}, 8)
				x.models.project = inference.DescriptionResult{Call: called, Description: &inference.Description{Summary: "Werkzeuge, neu.",
					Statements: []inference.Statement{stmt(nil, "entity", "Werkzeug", "Hilft.")}, Map: drawnMap("svc")}}
				x.models.repoMap = inference.RepoMapResult{Call: called, Map: drawnRepoMap()}
				st, logs := x.with(method, failAt)
				x.w.drain(context.Background())
				if st.seen < failAt {
					if r := x.run(); r.State != store.RunDone {
						t.Fatalf("without an outage: run = %+v, want done", r)
					}
					break
				}
				r := x.run()
				// The queue is read once more after the run's end.
				if over := method == "NextRun" && r.State == store.RunDone; !over && !r.Open() || r.Error != "" || r.Attempts != 0 {
					t.Fatalf("call %d down: run = %+v, want it open, nothing counted", failAt, r)
				}
				line := outageLine(t, logs)
				got[line["message"].(string)] = true
				if line["log.level"] != "warn" || line["log.logger"] != areaBaseline {
					t.Errorf("call %d down: line %v, want a warning of the area %s", failAt, line, areaBaseline)
				}
				x.w.drain(context.Background())
				if r := x.run(); r.State != store.RunDone || r.Skipped != 0 {
					t.Errorf("call %d down, then up: run = %+v, want done, nothing skipped", failAt, r)
				}
			}
			if msgs := slices.Sorted(maps.Keys(got)); !slices.Equal(msgs, slices.Sorted(slices.Values(want))) {
				t.Errorf("messages %q, want %q", msgs, want)
			}
		})
	}
}

// The same for a reconcile, which asks for the documented run and whether
// the project's page still stands.
func TestReconcile_StoreOutagePausesTheDrain(t *testing.T) {
	for method, want := range map[string]string{
		"DocumentedRun": "documented run read failed, drain paused",
		"DepartureDue":  "departure read failed, drain paused",
	} {
		t.Run(method, func(t *testing.T) {
			x := newWorld(t, 16)
			raw, _ := json.Marshal(runPlan{Plan: baseline.Plan{Format: baseline.PlanFormat, Again: []string{"A"},
				Subjects: []baseline.Subject{{Name: "A", Purpose: "p", Files: []baseline.File{{Path: "auth/login.go", Size: 300}}}}}})
			x.st.documented = &store.BaselineRun{Commit: older40, Plan: raw, State: store.RunDone}
			x.st.pages[pageKey(store.ScopeRepository, "tools", "svc")] = store.Page{Scope: store.ScopeRepository, RevisionID: 4, Revision: 4,
				Summary: "Ein Service.", Statements: []store.Statement{}}
			x.queue(store.RunReconcile, older40)
			x.models.patches = slices.Repeat([]inference.PatchResult{{Call: called}}, 8)
			x.models.project = inference.DescriptionResult{Call: called}
			_, logs := x.with(method, 1)
			x.w.drain(context.Background())
			if r := x.run(); !r.Open() || r.Error != "" {
				t.Fatalf("run = %+v, want it open", r)
			}
			if line := outageLine(t, logs); line["message"] != want || line["log.logger"] != areaBaseline {
				t.Errorf("line = %v, want %q", line, want)
			}
			x.w.drain(context.Background())
			if r := x.run(); r.State != store.RunDone || r.Mode != store.RunReconcile {
				t.Errorf("then up: run = %+v, want the reconcile done", r)
			}
		})
	}
}

// A brief whose pages or edges the store does not answer pauses the drain,
// no call made, the request kept for the next one.
func TestBrief_StoreOutagePausesTheDrain(t *testing.T) {
	for failAt, want := range map[int]string{
		1: "repository page read failed, drain paused",
		2: "project page read failed, drain paused",
	} {
		x, b := briefWorld(t)
		b.answers = []inference.BriefResult{briefAnswer("Der Service rechnet ab.")}
		_, logs := x.with("CurrentPage", failAt)
		x.w.drain(context.Background())
		if len(b.prompts) != 0 || !b.rows[0].requested || b.rows[0].failed != "" {
			t.Fatalf("%s: %d calls, row %+v; want none, the request kept", want, len(b.prompts), b.rows[0])
		}
		if line := outageLine(t, logs); line["message"] != want || line["log.logger"] != areaBrief {
			t.Errorf("line = %v, want %q of the area %s", line, want, areaBrief)
		}
		x.w.drain(context.Background())
		if len(b.prompts) != 1 || len(b.pushed) != 1 {
			t.Errorf("%s, then up: %d calls, pushed %v; want the brief written", want, len(b.prompts), b.pushed)
		}
	}
}

// A brief past the size a file should have is kept whole, and said so with
// both sizes.
func TestBrief_LargeKeptWhole(t *testing.T) {
	x, b := briefWorld(t)
	text := strings.Repeat("Der Service rechnet ab. ", briefWarnBytes/20)
	b.answers = []inference.BriefResult{briefAnswer(text)}
	_, logs := x.with("", 0)
	x.w.drain(context.Background())
	if len(b.pushed) != 1 || !strings.Contains(b.pushed[0], strings.TrimSpace(text)) {
		t.Fatalf("pushed %d files, want the whole text in one", len(b.pushed))
	}
	if !strings.Contains(logs.String(), `"message":"brief larger than it should be, kept whole"`) || !strings.Contains(logs.String(), `"limit_bytes":`) {
		t.Errorf("the size is not logged:\n%s", logs)
	}
}

// A note the store cannot place is no failure of the note, it waits on the
// queue; one that finds no statement id fails with the reason, its page
// unchanged, for the repository's next run to put back.
func TestFold_StoreOutage(t *testing.T) {
	for method, c := range map[string]struct{ message, reason string }{
		"IsSourceRepo":    {"source check failed, drain paused", ""},
		"NextStatementID": {"statement id read failed, page unchanged", "repository statement id read failed: db down"},
	} {
		t.Run(method, func(t *testing.T) {
			x := newWorld(t, 16)
			x.st.sources["PLAT/files"] = true
			x.w.llm = &fakeMerger{result: okResult(&inference.Description{Summary: "Der Service.", Statements: []inference.Statement{
				stmt(nil, "rule", "Ablage", "Legt ab.")}}, nil)}
			x.st.queue = []store.QueuedNote{queued("PLAT/files#42")}
			_, logs := x.with(method, 1)
			x.w.drain(context.Background())
			if got := x.st.failed[pageKey("PLAT", "files", "42")]; len(x.st.revisions) != 0 || len(x.st.marked) != 0 || got != c.reason {
				t.Fatalf("revisions %d, marked %v, failed for %q; want the page unchanged, %q", len(x.st.revisions), x.st.marked, got, c.reason)
			}
			if !strings.Contains(logs.String(), `"message":"`+c.message+`"`) {
				t.Errorf("log lacks %q:\n%s", c.message, logs)
			}
		})
	}
}

// What a run asks of the notes at its edges is logged and costs the run
// nothing: failed notes the store does not put back wait for the next.
func TestRequeue_StoreOutageLogged(t *testing.T) {
	x := newWorld(t, 16)
	_, logs := x.with("", 0)
	x.st.requeueErr = errDown
	x.w.requeueAged(context.Background())
	if line := outageLine(t, logs); line["message"] != "aged failed notes not queued again" {
		t.Errorf("line = %v", line)
	}
	logs.Reset()
	x.w.requeueFailed(context.Background(), "tools", "svc")
	if line := outageLine(t, logs); line["message"] != "failed notes not queued again" || len(x.st.requeued) != 0 {
		t.Errorf("line = %v, requeued %v", line, x.st.requeued)
	}
}

// agedStore puts back n aged notes.
type agedStore struct {
	*outageStore
	n int
}

func (s agedStore) RequeueFailedBefore(context.Context, time.Time, int) (int, error) { return s.n, nil }

// The aged notes put back are counted, with the age they were put back at.
func TestRequeueAged_Counted(t *testing.T) {
	x := newWorld(t, 16)
	st, logs := x.with("", 0)
	x.w.store = agedStore{st, 3}
	x.w.requeueAged(context.Background())
	var line struct {
		Message string         `json:"message"`
		Labels  map[string]any `json:"labels"`
	}
	if err := json.Unmarshal(logs.Bytes(), &line); err != nil {
		t.Fatalf("%v: %s", err, logs)
	}
	if line.Message != "aged failed notes queued again" || line.Labels["notes"] != float64(3) || line.Labels["after_ms"] != float64(failedRetry.Milliseconds()) {
		t.Errorf("line = %s", logs)
	}
}
