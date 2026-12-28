package sync

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/elk-work/ark/internal/app"
	"github.com/elk-work/ark/internal/cloud"
	"github.com/elk-work/ark/internal/records"
	"github.com/elk-work/ark/internal/server"
	"github.com/elk-work/ark/internal/servertest"
	"github.com/elk-work/ark/internal/store"
	"github.com/elk-work/ark/pkg/api"
)

// overlap is one checkout with two processes in it and a colleague's checkout
// beside it, all on the real sync service. The service sits behind a proxy
// that can answer a pull and keep the answer back, which is all an overlap
// is: the service's reply to one sync arriving after a later sync is done.
type overlap struct {
	url      string
	slow     *app.Context // the process whose pull is kept back
	quick    *app.Context // another process in the same checkout
	other    *app.Context // another checkout
	hold     chan struct{}
	answered chan struct{}
	release  chan struct{}
}

func newOverlap(t *testing.T) *overlap {
	t.Helper()
	o := &overlap{hold: make(chan struct{}, 1), answered: make(chan struct{}), release: make(chan struct{})}
	s := servertest.NewServer(t)
	h := s.Handler()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/sync/pull" {
			select {
			case <-o.hold:
				answer := httptest.NewRecorder()
				h.ServeHTTP(answer, r)
				o.answered <- struct{}{}
				<-o.release
				w.WriteHeader(answer.Code)
				w.Write(answer.Body.Bytes())
				return
			default:
			}
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	s.Blobs.(*server.LocalBlobStore).BaseURL = ts.URL
	t.Setenv("ARK_TOKEN", servertest.Token)

	o.url = ts.URL
	o.slow = newClient(t, o.url, "")
	quick, err := app.Open(context.Background(), o.slow.Root, app.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(quick.Close)
	o.quick = quick
	mustRun(t, o.slow)
	o.other = newClient(t, o.url, o.slow.Config.RepositoryID)
	mustRun(t, o.other)
	return o
}

// during runs a sync in the slow process and does meanwhile between the
// service answering its pull and the answer arriving.
func (o *overlap) during(t *testing.T, meanwhile func()) {
	t.Helper()
	o.hold <- struct{}{}
	done := make(chan error, 1)
	go func() {
		_, err := Run(context.Background(), o.slow)
		done <- err
	}()
	<-o.answered
	func() {
		defer close(o.release)
		meanwhile()
	}()
	if err := <-done; err != nil {
		t.Fatalf("the overtaken sync: %v", err)
	}
}

func setStatus(t *testing.T, a *app.Context, taskID, status string) {
	t.Helper()
	if _, err := a.Store.UpdateTask(context.Background(), taskID, store.TaskEdit{Status: &status}); err != nil {
		t.Fatal(err)
	}
}

func taskStatus(t *testing.T, a *app.Context, taskID string) string {
	t.Helper()
	return scalar[string](t, a, `SELECT status FROM tasks WHERE id = ?`, taskID)
}

// pushRaw sends mutations no command makes: a deletion, or a record that
// names one the service does not hold.
func pushRaw(t *testing.T, o *overlap, recordType, recordID, operation string, payload any) {
	t.Helper()
	client, err := cloud.New(o.url)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Push(context.Background(), api.PushRequest{
		RepositoryID: o.other.Config.RepositoryID, ClientID: "raw-client",
		Mutations: []api.Mutation{{ID: records.NewID(), RecordType: recordType, RecordID: recordID,
			Operation: operation, Payload: body, BaseServerRevision: 1 << 40,
			CreatedAt: records.Now(), CreatedBy: o.other.Store.Actor.ID}},
	})
	if err != nil || len(resp.Applied) != 1 {
		t.Fatalf("raw %s: %v %+v", operation, err, resp)
	}
}

// sharedTask is a task every checkout holds, in progress on the service but
// not yet here: the change the slow sync is about to be told of.
func sharedTask(t *testing.T, o *overlap) string {
	t.Helper()
	task, err := o.other.Store.CreateTask(context.Background(), "Shared", "")
	if err != nil {
		t.Fatal(err)
	}
	mustRun(t, o.other)
	mustRun(t, o.quick)
	setStatus(t, o.other, task.ID, "in_progress")
	mustRun(t, o.other)
	return task.ID
}

// TestAnOvertakenPullDoesNotUndoTheNewerOne: a pull is a snapshot of the
// service taken when it answered. Applied after a later one, it put back what
// the later one had replaced, and the cursor stayed past both, so no pull
// would ever correct it.
func TestAnOvertakenPullDoesNotUndoTheNewerOne(t *testing.T) {
	ctx := context.Background()

	t.Run("updated record", func(t *testing.T) {
		o := newOverlap(t)
		id := sharedTask(t, o)
		o.during(t, func() {
			setStatus(t, o.other, id, "done")
			mustRun(t, o.other)
			mustRun(t, o.quick)
		})
		if got := taskStatus(t, o.slow, id); got != "done" {
			t.Errorf("right after the overlap, status = %q, want done", got)
		}
		mustRun(t, o.quick)
		if got := taskStatus(t, o.slow, id); got != "done" {
			t.Errorf("after another sync, status = %q, want done", got)
		}
	})

	t.Run("thread closed since", func(t *testing.T) {
		o := newOverlap(t)
		th, err := o.other.Store.CreateThread(ctx, "", "Handover")
		if err != nil {
			t.Fatal(err)
		}
		mustRun(t, o.other)
		o.during(t, func() {
			if _, err := o.other.Store.CloseThread(ctx, th.ID); err != nil {
				t.Fatal(err)
			}
			mustRun(t, o.other)
			mustRun(t, o.quick)
		})
		mustRun(t, o.quick)
		if got, err := o.slow.Store.ResolveThread(ctx, th.ID); err != nil || got.Status != "closed" {
			t.Errorf("thread = %+v (%v), want it closed", got, err)
		}
	})

	// The older answer can carry a record the newest one did not, because the
	// newest was asked for from further on. Nothing is lost with it: the
	// cursor only got further on by applying a pull that had that record.
	t.Run("overtaken by two pulls", func(t *testing.T) {
		o := newOverlap(t)
		first := sharedTask(t, o)
		var second string
		o.during(t, func() {
			mustRun(t, o.quick)
			task, err := o.other.Store.CreateTask(ctx, "Only in the newest", "")
			if err != nil {
				t.Fatal(err)
			}
			second = task.ID
			mustRun(t, o.other)
			if res := mustRun(t, o.quick); res.PulledRecords != 1 {
				t.Fatalf("precondition: the newest pull carried %d records, want 1", res.PulledRecords)
			}
		})
		if got := taskStatus(t, o.slow, first); got != "in_progress" {
			t.Errorf("the record only the older pulls carried: status = %q, want in_progress", got)
		}
		if got := taskStatus(t, o.slow, second); got != "open" {
			t.Errorf("the record only the newest pull carried: status = %q, want open", got)
		}
	})

	// The row carries the revision an edit is based on, so a row put back to
	// an old one makes the next edit look like a conflict with the change it
	// was made after, and the service keeps its own value (§10.4).
	t.Run("edit made afterwards", func(t *testing.T) {
		o := newOverlap(t)
		id := sharedTask(t, o)
		o.during(t, func() {
			setStatus(t, o.other, id, "done")
			mustRun(t, o.other)
			mustRun(t, o.quick)
		})
		setStatus(t, o.quick, id, "blocked")
		mustRun(t, o.quick)
		mustRun(t, o.other)
		if got := taskStatus(t, o.other, id); got != "blocked" {
			t.Errorf("everybody else sees status %q, want the edit to blocked", got)
		}
	})

	t.Run("edit waiting to be pushed", func(t *testing.T) {
		o := newOverlap(t)
		id := sharedTask(t, o)
		o.during(t, func() {
			setStatus(t, o.other, id, "done")
			mustRun(t, o.other)
			mustRun(t, o.quick)
			setStatus(t, o.quick, id, "blocked")
		})
		if got := taskStatus(t, o.quick, id); got != "blocked" {
			t.Errorf("right after the overlap, status = %q, want the unpushed blocked", got)
		}
		mustRun(t, o.quick)
		if got := taskStatus(t, o.quick, id); got != "blocked" {
			t.Errorf("after the push, status = %q, want blocked", got)
		}
	})

	t.Run("record deleted since", func(t *testing.T) {
		o := newOverlap(t)
		id := sharedTask(t, o)
		o.during(t, func() {
			pushRaw(t, o, "task", id, "delete", struct{}{})
			mustRun(t, o.quick)
		})
		if n := scalar[int](t, o.slow, `SELECT COUNT(*) FROM tasks WHERE id = ? AND deleted_at IS NULL`, id); n != 0 {
			t.Error("the overlap brought a deleted task back")
		}
	})

	// The newer pull says only that the record is gone, and this checkout
	// never had it, so there is no row to compare the older copy with.
	t.Run("record created and deleted since", func(t *testing.T) {
		o := newOverlap(t)
		task, err := o.other.Store.CreateTask(ctx, "Short-lived", "")
		if err != nil {
			t.Fatal(err)
		}
		mustRun(t, o.other)
		o.during(t, func() {
			pushRaw(t, o, "task", task.ID, "delete", struct{}{})
			mustRun(t, o.quick)
		})
		mustRun(t, o.quick)
		if n := scalar[int](t, o.slow, `SELECT COUNT(*) FROM tasks WHERE id = ? AND deleted_at IS NULL`, task.ID); n != 0 {
			t.Error("a task the service has deleted is live here")
		}
	})

	t.Run("held record", func(t *testing.T) {
		o := newOverlap(t)
		parent := records.NewID()
		run := store.Run{ID: records.NewID(), RepositoryID: o.other.Config.RepositoryID, TaskID: parent,
			AgentName: "agent", Status: "running", CreatedAt: records.Now(),
			CreatedBy: o.other.Store.Actor.ID, CreatedByType: "human"}
		pushRaw(t, o, "agent_run", run.ID, "create", run)
		o.during(t, func() {
			pushRaw(t, o, "agent_run", run.ID, "update", map[string]string{"status": "succeeded"})
			mustRun(t, o.quick)
		})
		if n, err := o.slow.Store.DeferredRecordCount(ctx); err != nil || n != 1 {
			t.Fatalf("held records = %d (%v), want the run", n, err)
		}
		task := store.Task{ID: parent, RepositoryID: run.RepositoryID, Number: 7, Title: "Late parent",
			Status: "open", CreatedAt: records.Now(), UpdatedAt: records.Now(),
			CreatedBy: run.CreatedBy, CreatedByType: "human"}
		pushRaw(t, o, "task", parent, "create", task)
		mustRun(t, o.quick)
		if got := scalar[string](t, o.slow, `SELECT status FROM agent_runs WHERE id = ?`, run.ID); got != "succeeded" {
			t.Errorf("the held run landed as %q, want succeeded", got)
		}
	})

	// An older copy of the record is not the service agreeing with this
	// checkout, so it cannot settle a refusal that came after it.
	t.Run("refused change", func(t *testing.T) {
		o := newOverlap(t)
		id := sharedTask(t, o)
		o.during(t, func() {
			setStatus(t, o.other, id, "done")
			mustRun(t, o.other)
			mustRun(t, o.quick)
			setStatus(t, o.quick, id, "blocked")
			if _, err := o.quick.DB.Exec(`UPDATE mutations SET payload_json = '[]' WHERE status = 'pending'`); err != nil {
				t.Fatal(err)
			}
			if res := mustRun(t, o.quick); res.Rejected != 1 {
				t.Fatalf("precondition: want one refusal, got %+v", res)
			}
		})
		if n, err := o.slow.Store.UnresolvedRejections(ctx); err != nil || n != 1 {
			t.Errorf("unresolved rejections = %d (%v), want 1", n, err)
		}
	})
}

// TestARepairTakesInAHistoryNumberedBelowItsOwn: after a reset the service's
// revisions start again, so what a repair pulls is numbered below the copies
// already here and is newer all the same. Nothing that turns away an old pull
// may turn this one away, which is why the test is the cursor a repair
// rewinds and not the revision on each record.
func TestARepairTakesInAHistoryNumberedBelowItsOwn(t *testing.T) {
	ctx := context.Background()
	_, url := startServer(t)
	a := newClient(t, url, "")
	task, err := a.Store.CreateTask(ctx, "Written before the loss", "")
	if err != nil {
		t.Fatal(err)
	}
	id := task.ID
	mustRun(t, a)
	// Revisions spent on work that is somebody else's to replay, so that the
	// history rebuilt from this checkout is a shorter one.
	other := newClient(t, url, a.Config.RepositoryID)
	mustRun(t, other)
	for range 10 {
		if _, err := other.Store.CreateTask(ctx, "Another client's", ""); err != nil {
			t.Fatal(err)
		}
	}
	mustRun(t, other)
	setStatus(t, a, id, "in_progress")
	mustRun(t, a)

	_, fresh := startServer(t)
	a = repointRemote(t, a, fresh)
	if res := mustRun(t, a); res.HistoryReset == nil {
		t.Fatal("precondition: no reset detected")
	}
	a, colleague := cloneCheckout(t, a)

	// The colleague repairs first and goes on working.
	if res := mustRepair(t, colleague, true); !res.Cleared {
		t.Fatalf("the first repair did not complete: %+v", res.Sync)
	}
	title := "Renamed since the repair"
	if _, err := colleague.Store.UpdateTask(ctx, id, store.TaskEdit{Title: &title}); err != nil {
		t.Fatal(err)
	}
	mustRun(t, colleague)
	here := scalar[int64](t, a, `SELECT server_revision FROM tasks WHERE id = ?`, id)
	there := scalar[int64](t, colleague, `SELECT server_revision FROM tasks WHERE id = ?`, id)
	if there >= here {
		t.Fatalf("precondition: the service's copy is at %d, want it below this checkout's %d", there, here)
	}

	if res := mustRepair(t, a, true); !res.Cleared {
		t.Fatalf("the second repair did not complete: %+v", res.Sync)
	}
	if got := scalar[string](t, a, `SELECT title FROM tasks WHERE id = ?`, id); got != title {
		t.Errorf("title = %q, want %q from the repaired history", got, title)
	}
}
