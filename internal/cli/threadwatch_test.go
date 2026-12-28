package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode"

	"github.com/elk-work/ark/internal/db"
	"github.com/elk-work/ark/internal/records"
	"github.com/elk-work/ark/internal/server"
	"github.com/elk-work/ark/internal/servertest"
	"github.com/elk-work/ark/internal/store"
)

// watchedService is the real sync service with a switch in front of it and a
// count of the registrations it has been asked for.
type watchedService struct {
	url           string
	down          atomic.Bool
	pullFails     atomic.Bool // the next pull, once
	registrations atomic.Int64
}

func startWatchedService(t *testing.T) *watchedService {
	t.Helper()
	s := servertest.NewServer(t)
	h := s.Handler()
	svc := &watchedService{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if svc.down.Load() {
			http.Error(w, "having a moment", http.StatusServiceUnavailable)
			return
		}
		if r.URL.Path == "/v1/repositories" {
			svc.registrations.Add(1)
		}
		if r.URL.Path == "/v1/sync/pull" && svc.pullFails.CompareAndSwap(true, false) {
			http.Error(w, "having a moment", http.StatusServiceUnavailable)
			return
		}
		h.ServeHTTP(w, r)
	}))
	s.Blobs.(*server.LocalBlobStore).BaseURL = ts.URL
	t.Cleanup(ts.Close)
	t.Setenv("ARK_TOKEN", servertest.Token)
	svc.url = ts.URL
	return svc
}

// joinedClone is a second checkout of dir's repository, synced. It has the
// same Git identity, because two sessions of one person do.
func joinedClone(t *testing.T, dir, url string) string {
	t.Helper()
	b := filepath.Join(t.TempDir(), "clone")
	if out, err := exec.Command("git", "clone", dir, b).CombinedOutput(); err != nil {
		t.Fatalf("clone: %v\n%s", err, out)
	}
	gitOut(t, b, "config", "user.name", "Test Human")
	gitOut(t, b, "config", "user.email", "t@example.com")
	ark(t, b, "init", "--repository", repoIDOf(t, dir))
	ark(t, b, "remote", "set", url)
	ark(t, b, "sync")
	return b
}

// watchedThread is two synced checkouts holding one thread with one message.
func watchedThread(t *testing.T) (svc *watchedService, a, b, thread string) {
	t.Helper()
	svc = startWatchedService(t)
	a = gitRepo(t)
	ark(t, a, "init")
	ark(t, a, "remote", "set", svc.url)
	var th store.Thread
	arkJSON(t, a, &th, "thread", "create", "-t", "Handover")
	post(t, a, th.ID, "opening message")
	ark(t, a, "sync")
	return svc, a, joinedClone(t, a, svc.url), th.ID
}

func post(t *testing.T, dir, thread, body string) string {
	t.Helper()
	var m store.Message
	arkJSON(t, dir, &m, "thread", "message", thread, "-r", "agent", "-b", body)
	return m.ID
}

// whileWaiting replaces the watch's clock. Time passes only when the watch
// sleeps, and each sleep runs the next step in its place, so what happens
// "meanwhile" happens at a known point and no test waits for anything. A
// watch that outlives its steps by far is stuck, and is stopped.
func whileWaiting(t *testing.T, steps ...func()) (slept *[]time.Duration) {
	t.Helper()
	saved := watchClock
	t.Cleanup(func() { watchClock = saved })
	slept = &[]time.Duration{}
	now := time.Unix(0, 0)
	watchClock.now = func() time.Time { return now }
	watchClock.sleep = func(_ context.Context, d time.Duration) error {
		*slept = append(*slept, d)
		now = now.Add(d)
		if n := len(*slept); n <= len(steps) {
			steps[n-1]()
		} else if n > len(steps)+20 {
			return errors.New("the watch never ended")
		}
		return nil
	}
	return slept
}

func watch(t *testing.T, dir string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	root := New("test")
	var out, errs bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errs)
	root.SetArgs(append([]string{"-C", dir, "--json", "thread", "watch"}, args...))
	err = root.Execute()
	return out.String(), errs.String(), err
}

// wantMessages asserts that a watch ended on exactly these bodies, in order.
func wantMessages(t *testing.T, stdout string, err error, want ...string) threadDetail {
	t.Helper()
	if err != nil {
		t.Fatalf("watch: %v (exit %d)", err, records.ExitCode(err))
	}
	var d threadDetail
	if err := json.Unmarshal([]byte(stdout), &d); err != nil {
		t.Fatalf("bad JSON: %v\n%s", err, stdout)
	}
	var got []string
	for _, m := range d.Messages {
		got = append(got, m.Body)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("watch reported %q, want %q", got, want)
	}
	return d
}

func wantExit(t *testing.T, stdout string, err error, code int) {
	t.Helper()
	if got := records.ExitCode(err); err == nil || got != code {
		t.Fatalf("exit %d (%v), want %d", got, err, code)
	}
	if stdout != "" {
		t.Errorf("a watch that found nothing wrote to stdout:\n%s", stdout)
	}
}

// TestThreadWatchEndsOnAMessageFromAnotherClone is the command's purpose: a
// message pushed from one checkout ends a watch in another. Both checkouts
// act as the same person, so it also pins that nothing is skipped as "mine".
func TestThreadWatchEndsOnAMessageFromAnotherClone(t *testing.T) {
	_, a, b, thread := watchedThread(t)
	slept := whileWaiting(t,
		func() { ark(t, b, "sync") }, // nothing to say yet
		func() { post(t, b, thread, "done"); ark(t, b, "sync") })

	out, stderr, err := watch(t, a, thread)
	d := wantMessages(t, out, err, "done")
	if d.ID != thread || d.Status != "open" {
		t.Errorf("thread = %s %s, want %s open", d.ID, d.Status, thread)
	}
	if want := []time.Duration{watchInterval, watchInterval}; !slices.Equal(*slept, want) {
		t.Errorf("slept %v, want %v", *slept, want)
	}
	if stderr != "" {
		t.Errorf("an uneventful watch wrote to stderr: %s", stderr)
	}

	// The document is `thread view`'s, short of the messages already seen.
	var got, view map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	arkJSON(t, a, &view, "thread", "view", thread)
	all := view["messages"].([]any)
	view["messages"] = all[len(all)-1:]
	if !reflect.DeepEqual(got, view) {
		t.Errorf("watch --json is not a thread view:\n got %v\nwant %v", got, view)
	}

	human := func() string {
		whileWaiting(t, func() { post(t, b, thread, "one more thing"); ark(t, b, "sync") })
		return ark(t, a, "thread", "watch", thread)
	}()
	if !strings.Contains(human, "one more thing") || strings.Contains(human, "opening message") {
		t.Errorf("human output: %s", human)
	}
}

// TestThreadWatchReportsAMessageOlderThanTheLastOneRead: ids are minted by
// each machine's clock. A message written before the one being answered, and
// synced after it, sorts below it and is news all the same.
func TestThreadWatchReportsAMessageOlderThanTheLastOneRead(t *testing.T) {
	for _, since := range []bool{false, true} {
		_, a, b, thread := watchedThread(t)
		late := post(t, b, thread, "written first, synced last")
		question := post(t, a, thread, "question")
		if late >= question {
			t.Fatalf("ids do not set the case up: %s >= %s", late, question)
		}
		ark(t, a, "sync")

		args := []string{thread}
		if since {
			args = append(args, "--since", question)
		}
		whileWaiting(t, func() { ark(t, b, "sync") })
		out, _, err := watch(t, a, args...)
		wantMessages(t, out, err, "written first, synced last")
	}
}

// TestThreadWatchSinceLeavesNoGap: the reply is already in this checkout when
// the watch starts, so only --since can tell that nobody has read it.
func TestThreadWatchSinceLeavesNoGap(t *testing.T) {
	_, a, b, thread := watchedThread(t)
	question := post(t, a, thread, "question")
	ark(t, a, "sync")
	post(t, b, thread, "first answer")
	post(t, b, thread, "second answer")
	ark(t, b, "sync")
	ark(t, a, "sync")

	slept := whileWaiting(t)
	out, _, err := watch(t, a, thread, "--since", question)
	d := wantMessages(t, out, err, "first answer", "second answer")
	if len(*slept) != 0 {
		t.Errorf("waited %v before reporting what was already here", *slept)
	}

	// The last one reported is where the next watch takes over.
	out, _, err = watch(t, a, thread, "--since", d.Messages[1].ID, "--timeout", "1m")
	wantExit(t, out, err, 9)
	out, _, err = watch(t, a, thread, "--timeout", "1m")
	wantExit(t, out, err, 9)
}

// TestThreadWatchSendsTheQuestion: a message posted and not yet synced goes
// out with the watch's first poll, or the wait is for an answer to something
// nobody was asked.
func TestThreadWatchSendsTheQuestion(t *testing.T) {
	_, a, b, thread := watchedThread(t)
	question := post(t, a, thread, "question")
	whileWaiting(t, func() {
		ark(t, b, "sync")
		if view := ark(t, b, "thread", "view", thread); !strings.Contains(view, "question") {
			t.Errorf("the question never left the asking checkout:\n%s", view)
		}
		post(t, b, thread, "answer")
		ark(t, b, "sync")
	})
	out, _, err := watch(t, a, thread, "--since", question)
	wantMessages(t, out, err, "answer")
}

// TestThreadWatchLeavesTheCheckoutFree: while it waits, other commands in the
// same checkout work, including a message on the watched thread, which is
// reported like anybody else's. No database file is left open between polls.
func TestThreadWatchLeavesTheCheckoutFree(t *testing.T) {
	_, a, _, thread := watchedThread(t)
	whileWaiting(t, func() {
		if _, err := os.Stat(filepath.Join(a, ".ark", "ark.db-wal")); !os.IsNotExist(err) {
			t.Errorf("the watch is holding the database open while it waits (stat: %v)", err)
		}
		ark(t, a, "task", "create", "-t", "work goes on")
		ark(t, a, "sync")
		post(t, a, thread, "from the next terminal")
	})
	out, _, err := watch(t, a, thread)
	wantMessages(t, out, err, "from the next terminal")
}

// TestThreadWatchPollsWithoutWriting: registration rewrites the service's
// stored database, so a wait must not make one per tick.
func TestThreadWatchPollsWithoutWriting(t *testing.T) {
	svc, a, _, thread := watchedThread(t)
	before := svc.registrations.Load()
	slept := whileWaiting(t)
	out, _, err := watch(t, a, thread, "--timeout", "5m")
	wantExit(t, out, err, 9)
	if len(*slept) != 10 {
		t.Errorf("slept %d times in 5m, want 10", len(*slept))
	}
	if n := svc.registrations.Load() - before; n != 0 {
		t.Errorf("an idle watch registered the repository %d times", n)
	}
}

// TestThreadWatchOutlastsAnOutage: a service that is down is waited out, with
// one warning for each time it goes down, however many polls that spans.
func TestThreadWatchOutlastsAnOutage(t *testing.T) {
	svc, a, b, thread := watchedThread(t)
	question := post(t, a, thread, "question")
	svc.down.Store(true)
	whileWaiting(t,
		func() {},
		func() {},
		func() { svc.down.Store(false) },
		func() { svc.down.Store(true) },
		func() {},
		func() {
			svc.down.Store(false)
			post(t, b, thread, "back")
			ark(t, b, "sync")
		})
	out, stderr, err := watch(t, a, thread, "--since", question)
	wantMessages(t, out, err, "back")
	if n := strings.Count(stderr, "still watching"); n != 2 {
		t.Errorf("%d warnings for two outages:\n%s", n, stderr)
	}
}

// TestThreadWatchFindsAThreadItHasNotPulled: the thread id came from another
// machine. Nothing can be said about it until a sync has succeeded, and after
// that everything on it is new here.
func TestThreadWatchFindsAThreadItHasNotPulled(t *testing.T) {
	svc, a, b, _ := watchedThread(t)
	var th store.Thread
	arkJSON(t, b, &th, "thread", "create", "-t", "Started elsewhere")
	post(t, b, th.ID, "please pick this up")
	ark(t, b, "sync")

	svc.down.Store(true)
	slept := whileWaiting(t, func() {}, func() { svc.down.Store(false) })
	out, _, err := watch(t, a, th.ID)
	wantMessages(t, out, err, "please pick this up")
	if len(*slept) != 2 {
		t.Errorf("slept %d times, want 2", len(*slept))
	}
}

// TestThreadWatchEndsWhenTheThreadCloses: nobody can add to a closed thread,
// so there is nothing left to wait for.
func TestThreadWatchEndsWhenTheThreadCloses(t *testing.T) {
	_, a, b, thread := watchedThread(t)

	// Closed with a last word: the word is the news, and the document says
	// the thread is closed.
	whileWaiting(t, func() {
		post(t, b, thread, "that is all")
		ark(t, b, "thread", "close", thread)
		ark(t, b, "sync")
	})
	out, _, err := watch(t, a, thread)
	if d := wantMessages(t, out, err, "that is all"); d.Status != "closed" {
		t.Errorf("status = %q, want closed", d.Status)
	}

	// Closed already.
	slept := whileWaiting(t)
	out, _, err = watch(t, a, thread)
	wantExit(t, out, err, 4)
	if len(*slept) != 0 {
		t.Errorf("waited %v on a closed thread", *slept)
	}

	// Closed in silence, mid-watch.
	var th store.Thread
	arkJSON(t, a, &th, "thread", "create", "-t", "Short-lived")
	ark(t, a, "sync")
	ark(t, b, "sync")
	whileWaiting(t, func() { ark(t, b, "thread", "close", th.ID); ark(t, b, "sync") })
	out, _, err = watch(t, a, th.ID)
	wantExit(t, out, err, 4)

	// Except what was written before its writer heard of the close. That still
	// arrives, and the same --since still finds it, so the watch must not have
	// said that nothing would.
	arkJSON(t, a, &th, "thread", "create", "-t", "Closed early")
	question := post(t, a, th.ID, "question")
	ark(t, a, "sync")
	ark(t, b, "sync")
	post(t, b, th.ID, "written before the close")
	ark(t, a, "thread", "close", th.ID)
	whileWaiting(t)
	out, _, err = watch(t, a, th.ID, "--since", question)
	wantExit(t, out, err, 4)
	if strings.Contains(err.Error(), "no more messages") {
		t.Errorf("the watch promises what it cannot know: %v", err)
	}
	ark(t, b, "sync")
	out, _, err = watch(t, a, th.ID, "--since", question)
	wantMessages(t, out, err, "written before the close")
}

// TestThreadWatchTimeout: the last wait is cut to what is left, and the
// thread is looked at once more when it is over.
func TestThreadWatchTimeout(t *testing.T) {
	_, a, b, thread := watchedThread(t)
	slept := whileWaiting(t)
	out, _, err := watch(t, a, thread, "--interval", "20s", "--timeout", "50s")
	wantExit(t, out, err, 9)
	if want := []time.Duration{20 * time.Second, 20 * time.Second, 10 * time.Second}; !slices.Equal(*slept, want) {
		t.Errorf("slept %v, want %v", *slept, want)
	}

	whileWaiting(t, func() { post(t, b, thread, "just in time"); ark(t, b, "sync") })
	out, _, err = watch(t, a, thread, "--timeout", "10s")
	wantMessages(t, out, err, "just in time")
}

// TestThreadWatchFailsAtOnceWhenWaitingCannotHelp: each of these is as true
// in an hour as it is now.
func TestThreadWatchFailsAtOnceWhenWaitingCannotHelp(t *testing.T) {
	_, a, _, thread := watchedThread(t)
	noRemote := gitRepo(t)
	ark(t, noRemote, "init")
	var local store.Thread
	arkJSON(t, noRemote, &local, "thread", "create", "-t", "Nobody else here")
	unknown := records.NewID()

	cases := []struct {
		name  string
		dir   string
		token string
		args  []string
		code  int
	}{
		{"no remote", noRemote, servertest.Token, []string{local.ID}, 6},
		{"not logged in", a, "", []string{thread}, 5},
		{"credential refused", a, "revoked", []string{thread}, 5},
		{"no such thread", a, servertest.Token, []string{unknown}, 3},
		{"no such message", a, servertest.Token, []string{thread, "--since", unknown}, 3},
		{"empty since", a, servertest.Token, []string{thread, "--since", ""}, 2},
		{"interval too short", a, servertest.Token, []string{thread, "--interval", "1s"}, 2},
		{"negative timeout", a, servertest.Token, []string{thread, "--timeout", "-1s"}, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ARK_TOKEN", tc.token)
			slept := whileWaiting(t)
			out, _, err := watch(t, tc.dir, tc.args...)
			wantExit(t, out, err, tc.code)
			if len(*slept) != 0 {
				t.Errorf("waited %v first", *slept)
			}
		})
	}
}

// spoil makes the service refuse a queued change to a record.
func spoil(t *testing.T, dir, recordID string) {
	t.Helper()
	d, err := db.Open(filepath.Join(dir, ".ark", "ark.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.Exec(`UPDATE mutations SET payload_json = '[]' WHERE record_id = ?`, recordID); err != nil {
		t.Fatal(err)
	}
}

// TestThreadWatchReportsOtherRefusals: a watch's sync sends whatever is
// queued, so it can be the one that hears the service refuse something. That
// is said once and waited through, also when the rest of that sync failed.
func TestThreadWatchReportsOtherRefusals(t *testing.T) {
	for _, pullFails := range []bool{false, true} {
		svc, a, b, thread := watchedThread(t)
		var task store.Task
		arkJSON(t, a, &task, "task", "create", "-t", "Unrelated")
		spoil(t, a, task.ID)
		svc.pullFails.Store(pullFails)
		whileWaiting(t, func() { post(t, b, thread, "answer"); ark(t, b, "sync") })
		out, stderr, err := watch(t, a, thread)
		wantMessages(t, out, err, "answer")
		if n := strings.Count(stderr, "rejected: task"); n != 1 {
			t.Errorf("pull fails %v: the refusal was reported %d times, want 1:\n%s", pullFails, n, stderr)
		}
	}
}

// TestThreadWatchDoesNotWaitOnARefusedQuestion: nobody else will ever see the
// question, so no answer can come, whoever heard the service say so.
func TestThreadWatchDoesNotWaitOnARefusedQuestion(t *testing.T) {
	cases := []struct {
		name  string
		since bool
		first func(svc *watchedService, a string)
	}{
		{"heard by the watch", true, func(*watchedService, string) {}},
		{"heard by the watch, without --since", false, func(*watchedService, string) {}},
		{"heard by a sync whose pull then failed", true, func(svc *watchedService, _ string) { svc.pullFails.Store(true) }},
		{"heard by an earlier sync", true, func(_ *watchedService, a string) {
			if _, err := arkErr(t, a, "sync"); records.ExitCode(err) != 7 {
				t.Fatalf("precondition: ark sync exit %d (%v), want 7", records.ExitCode(err), err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, a, _, thread := watchedThread(t)
			question := post(t, a, thread, "question")
			spoil(t, a, question)
			tc.first(svc, a)
			args := []string{thread, "--timeout", "5m"}
			if tc.since {
				args = append(args, "--since", question)
			}
			slept := whileWaiting(t)
			out, _, err := watch(t, a, args...)
			wantExit(t, out, err, 7)
			if len(*slept) != 0 {
				t.Errorf("waited %v for an answer to a question nobody received", *slept)
			}
		})
	}

	// An old refusal on the thread is not this question's.
	_, a, b, thread := watchedThread(t)
	spoil(t, a, post(t, a, thread, "refused long ago"))
	arkErr(t, a, "sync")
	question := post(t, a, thread, "asked again")
	whileWaiting(t, func() { ark(t, b, "sync"); post(t, b, thread, "answer"); ark(t, b, "sync") })
	out, _, err := watch(t, a, thread, "--since", question)
	wantMessages(t, out, err, "answer")
}

// TestThreadTextCannotDriveTheTerminal: a message is another machine's text.
// Printed raw, an escape sequence in it could retitle the window, clear the
// screen or rewrite the lines above. --json has its own escaping and carries
// the message as it was written.
func TestThreadTextCannotDriveTheTerminal(t *testing.T) {
	_, a, b, _ := watchedThread(t)
	const hostile = "hi\x1b]0;owned\x07\x1b[2J\rover\u009b2J\x7f"
	const body = hostile + "\r\n\tindented, 日本語\n"
	var th store.Thread
	arkJSON(t, b, &th, "thread", "create", "-t", "Title "+hostile)
	ark(t, b, "--agent", "helper "+hostile, "thread", "message", th.ID, "-r", "agent", "-b", body)
	ark(t, b, "sync")

	whileWaiting(t)
	for name, out := range map[string]string{
		"watch": ark(t, a, "thread", "watch", th.ID),
		"view":  ark(t, a, "thread", "view", th.ID),
	} {
		for _, r := range out {
			if unicode.IsControl(r) && r != '\n' && r != '\t' {
				t.Errorf("thread %s wrote control character %U:\n%q", name, r, out)
				break
			}
		}
		if want := "\n\tindented, 日本語\n"; !strings.Contains(out, want) {
			t.Errorf("thread %s spoiled ordinary text; want %q in\n%q", name, want, out)
		}
		if !strings.Contains(out, `hi\x1b]0;owned\x07\x1b[2J\x0dover\x9b2J\x7f`) {
			t.Errorf("thread %s does not show what was there:\n%q", name, out)
		}
	}
	var d threadDetail
	arkJSON(t, a, &d, "thread", "view", th.ID)
	if d.Messages[0].Body != body {
		t.Errorf("--json changed the message: %q", d.Messages[0].Body)
	}
}

// TestThreadWatchStopsWhenTheServiceLosesTheRepository: a service with no
// database for the repository, or a damaged one, cannot deliver a reply until
// a person has been. Both end the watch the way they end `ark sync`.
func TestThreadWatchStopsWhenTheServiceLosesTheRepository(t *testing.T) {
	url, backend := startCorruptibleSyncServer(t)
	a := gitRepo(t)
	ark(t, a, "init")
	ark(t, a, "remote", "set", url)
	var th store.Thread
	arkJSON(t, a, &th, "thread", "create", "-t", "Handover")
	ark(t, a, "sync")
	repoID := repoIDOf(t, a)

	whileWaiting(t, func() { corruptStored(t, backend, repoID, []byte("not a database")) })
	out, _, err := watch(t, a, th.ID)
	wantExit(t, out, err, 8)

	if err := os.Remove(backend.PathFor(repoID)); err != nil {
		t.Fatal(err)
	}
	whileWaiting(t)
	out, _, err = watch(t, a, th.ID)
	wantExit(t, out, err, 7)
	if statusOf(t, a).HistoryReset == nil {
		t.Error("the reset was not recorded for `ark status`")
	}
}

// TestWatchClockSleepIsInterruptible covers the one part of the wait the
// tests above replace.
func TestWatchClockSleepIsInterruptible(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := watchClock.sleep(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}
