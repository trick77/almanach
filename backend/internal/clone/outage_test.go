package clone

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/trick77/almanach/internal/endpoints"
	"github.com/trick77/almanach/internal/gitrepo"
	"github.com/trick77/almanach/internal/imports"
	"github.com/trick77/almanach/internal/manifest"
	"github.com/trick77/almanach/internal/messaging"
	"github.com/trick77/almanach/internal/store"
	"github.com/trick77/ship/kit/logging"
)

var errDown = errors.New("database is locked")

// unsavedManifests answers what is due and refuses every save.
type unsavedManifests struct{ *fakeManifests }

func (unsavedManifests) SaveImports(context.Context, int64, string, imports.Read) error {
	return errDown
}
func (unsavedManifests) SaveEndpoints(context.Context, int64, string, endpoints.Read) error {
	return errDown
}
func (unsavedManifests) SaveTopics(context.Context, int64, string, messaging.Read) error {
	return errDown
}
func (unsavedManifests) SaveManifests(context.Context, int64, string, manifest.Read) error {
	return errDown
}

// failures is the message of every logged line with an error, each checked
// for the repository it is about, sorted.
func failures(t *testing.T, logs *bytes.Buffer) []string {
	t.Helper()
	seen := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		var m struct {
			Message string         `json:"message"`
			Error   string         `json:"error.message"`
			Labels  map[string]any `json:"labels"`
		}
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		if m.Error == "" {
			continue
		}
		if m.Labels["project"] != "tools" || m.Labels["repo"] != "loom" {
			t.Errorf("a failure without its repository: %s", line)
		}
		seen[m.Message] = true
	}
	return slices.Sorted(maps.Keys(seen))
}

// What a sync reads of the clone beside it never fails the sync: a store
// that saves none of it, or a head the clone cannot read, is one line for
// each read, and the next cycle tries again.
func TestCycle_ReadsThatFailAreLogged(t *testing.T) {
	gitBin, err := gitrepo.Resolve()
	if err != nil {
		t.Skip(err)
	}
	root := t.TempDir()
	work := filepath.Join(t.TempDir(), "work")
	run(t, filepath.Dir(work), "init", "-q", "-b", "main", work)
	if err := os.WriteFile(filepath.Join(work, "go.mod"), []byte("module example.invalid/loom\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run(t, work, "add", ".")
	run(t, work, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "-m", "c")
	dir := filepath.Join(root, projectSeg(idOf("tools")), repoSeg(idOf("tools/loom")))
	run(t, root, "clone", "-q", "--bare", work, dir)
	client, err := gitrepo.New(gitBin, root, "")
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		head string
		want []string
	}{
		"save refused":    {run(t, work, "rev-parse", "HEAD"), []string{"endpoints_save_failed", "imports_save_failed", "manifests_save_failed", "topics_save_failed"}},
		"head unreadable": {strings.Repeat("d", 40), []string{"endpoints_read_failed", "imports_read_failed", "manifests_read_failed", "topics_read_failed"}},
	} {
		t.Run(name, func(t *testing.T) {
			s, g := newFakeStore(), newFakeGit()
			s.jobs = []store.SyncJob{job("tools", "loom", "https://x/loom.git", "main", "", store.ProjectSource{Kind: store.SourceStatic})}
			g.origins[dir] = "https://x/loom.git"
			g.heads[dir+"@main"] = c.head
			m := &fakeManifests{commit: map[int64]string{}, saved: map[int64]manifest.Read{}}
			var logs bytes.Buffer
			p := New(Deps{Store: s, Git: pathGit{g, root}, Lister: &fakeLister{},
				Log:       slog.New(logging.NewECSHandler(&logs, slog.LevelInfo, "almanach", "test", nil)),
				Manifests: Manifests{Store: unsavedManifests{m}, Reads: client}})
			for cycle := range 2 {
				logs.Reset()
				if err := p.CycleOnce(context.Background()); err != nil {
					t.Fatal(err)
				}
				if s.states["loom"] != store.RepoReady || m.saves != 0 {
					t.Fatalf("cycle %d: state %s, saves %d; want the repository ready, nothing saved", cycle, s.states["loom"], m.saves)
				}
				if got := failures(t, &logs); !slices.Equal(got, c.want) {
					t.Errorf("cycle %d: failures %q, want %q:\n%s", cycle, got, c.want, &logs)
				}
			}
		})
	}
}

// deafStore refuses the poller's own marks.
type deafStore struct{ *fakeStore }

func (deafStore) MarkRepoFailed(context.Context, string, string, string) error { return errDown }

// A failure whose record fails too is still in the log, and the cycle goes
// on to the next repository.
func TestCycle_UnrecordedFailureLogged(t *testing.T) {
	s, g := newFakeStore(), newFakeGit()
	src := store.ProjectSource{Kind: store.SourceStatic}
	s.jobs = []store.SyncJob{job("tools", "loom", "https://x/loom.git", "main", "", src), job("tools", "fine", "https://x/fine.git", "main", "abc", src)}
	g.fetchErr[dirOf("tools", "loom")] = errors.New("unreachable")
	g.origins[dirOf("tools", "loom")] = "https://x/loom.git"
	g.origins[dirOf("tools", "fine")] = "https://x/fine.git"
	g.heads[dirOf("tools", "fine")+"@main"] = "abc"
	var logs bytes.Buffer
	p := New(Deps{Store: deafStore{s}, Git: g, Lister: &fakeLister{},
		Log: slog.New(logging.NewECSHandler(&logs, slog.LevelInfo, "almanach", "test", nil))})
	if err := p.CycleOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s.states["fine"] != store.RepoReady {
		t.Errorf("fine = %s, want the cycle to go on", s.states["fine"])
	}
	if got := failures(t, &logs); !slices.Contains(got, "recording the failure failed too") {
		t.Errorf("failures %q lack the unrecorded one:\n%s", got, &logs)
	}
}
