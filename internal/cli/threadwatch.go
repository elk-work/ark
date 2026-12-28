package cli

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/elk-work/ark/internal/cloud"
	"github.com/elk-work/ark/internal/db"
	"github.com/elk-work/ark/internal/records"
	"github.com/elk-work/ark/internal/store"
	arksync "github.com/elk-work/ark/internal/sync"
)

const (
	watchInterval = 30 * time.Second
	// watchMinInterval is the rate `ark login` polls at. A pull against a
	// remote service takes a second or two, so anything much shorter is a
	// client that never stops asking.
	watchMinInterval = 5 * time.Second
)

// watchClock is the time a watch waits by. It is a variable so that a test
// can wait for hours without taking any.
var watchClock = struct {
	now   func() time.Time
	sleep func(context.Context, time.Duration) error
}{
	now: time.Now,
	sleep: func(ctx context.Context, d time.Duration) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(d):
			return nil
		}
	},
}

func newThreadWatchCmd(g *globals) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "watch <id>",
		Short: "Wait for new messages on a thread, print them, and exit",
		Long: `Wait for new messages on a thread, print them, and exit.

It syncs on an interval and ends as soon as this checkout holds a message it
did not hold when the watch began, whoever wrote it. Run it in the background
and let its exit wake you.

To wait for the answer to a message, watch from that message, so that a reply
which lands before the watch starts is reported at once:

  id=$(ark --json thread message <thread> -r agent -b "..." | jq -r .id)
  ark thread watch <thread> --since "$id"

Exit codes:
  0  new messages, printed in the order they arrived here
  4  the thread is closed and nothing new is on it
  9  --timeout passed with nothing new

With --json the output is the document "ark thread view --json" prints, holding
only the new messages. It is printed only on exit 0. A sync that fails for a
reason that may pass (offline, a server error) is reported once on stderr and
retried; one that waiting cannot fix ends the watch with its usual exit code.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			interval, _ := cmd.Flags().GetDuration("interval")
			timeout, _ := cmd.Flags().GetDuration("timeout")
			since, _ := cmd.Flags().GetString("since")
			since = strings.ToUpper(strings.TrimSpace(since))
			if interval < watchMinInterval {
				return records.Validationf("--interval must be at least %s", watchMinInterval)
			}
			if timeout < 0 {
				return records.Validationf("--timeout must not be negative")
			}
			if since == "" && cmd.Flags().Changed("since") {
				// Almost always a script whose capture of the id failed.
				// Watching from now instead would open the very gap the flag
				// is there to close.
				return records.Validationf("--since needs a message id")
			}

			w := &threadWatch{g: g, cmd: cmd, thread: args[0], since: since}
			start := watchClock.now()
			for {
				done, err := w.poll()
				if done || err != nil {
					return err
				}
				wait := interval
				if timeout > 0 {
					left := timeout - watchClock.now().Sub(start)
					if left <= 0 {
						return w.timedOut(timeout)
					}
					wait = min(wait, left)
				}
				if err := watchClock.sleep(cmd.Context(), wait); err != nil {
					return err
				}
			}
		},
	}
	cmd.Flags().String("since", "", "report every message that arrived here after this one (id)")
	cmd.Flags().Duration("interval", watchInterval, "time between syncs (at least 5s)")
	cmd.Flags().Duration("timeout", 0, "give up after this long, with exit code 9 (default: never)")
	return cmd
}

// threadWatch is what a watch remembers between polls. It holds no database:
// each poll opens one and closes it, so a wait of hours keeps no lock, needs
// no cleaning up when it is interrupted, and cannot be left holding a file
// that something else has since replaced.
type threadWatch struct {
	g      *globals
	cmd    *cobra.Command
	thread string // as given, then the full id once it resolves
	since  string // likewise
	client *cloud.Client
	// seen is the messages this checkout held when the watch began, and
	// what "new" is measured against without --since. It is a set of ids and
	// not the highest one: see store.MessagesByArrival.
	seen    map[string]bool
	synced  bool // a sync has succeeded, so what is missing here is missing
	failing bool // the current run of failed syncs has been reported
}

// poll syncs once and looks at the thread. It is done when it has printed new
// messages; an error ends the watch, and neither means keep waiting.
func (w *threadWatch) poll() (done bool, err error) {
	ctx := w.cmd.Context()
	a, err := w.g.open(w.cmd)
	if db.IsBusy(err) {
		return false, w.tolerate(err)
	}
	if err != nil {
		return false, err
	}
	defer a.Close()

	if w.client == nil {
		// No remote and no credential both surface here, once, and are not
		// tolerated: "no remote" shares its exit code with "offline", and
		// waiting fixes only one of them.
		if w.client, err = arksync.Client(a); err != nil {
			return false, err
		}
	}
	if w.seen == nil {
		_, held, err := w.read(ctx, a.Store)
		if err != nil && !isNotFound(err) {
			return false, err
		}
		w.seen = map[string]bool{}
		for _, m := range held {
			w.seen[m.ID] = true
		}
	}

	res, err := arksync.Poll(ctx, a, w.client)
	if err != nil {
		if err := w.tolerate(err); err != nil {
			return false, err
		}
		if res == nil {
			res = &arksync.Result{}
		}
	} else {
		w.synced, w.failing = true, false
	}
	// This sync empties the queue `ark sync` would have reported on, so what
	// the service refused has to be said here or it is said nowhere.
	for _, issue := range res.Issues {
		w.warn("%s: %s %s — %s; see `ark status`", issue.Status, issue.RecordType,
			shortID(issue.RecordID), issue.Error)
	}

	th, held, err := w.read(ctx, a.Store)
	var fresh []*store.Message
	if err == nil {
		fresh, err = w.unreported(held)
	}
	switch {
	case err == nil && len(fresh) > 0:
		return true, printThread(w.cmd, w.g, a, threadDetail{Thread: th, Messages: fresh})
	case res.HistoryReset != nil:
		// Pulls ask for what follows this checkout's cursor, and the service
		// is now behind it: a reply could arrive there and never reach here.
		return false, historyResetError(res.HistoryReset)
	case isNotFound(err) && !w.synced:
		return false, nil // the service may hold it; nobody has been able to ask
	case err != nil:
		return false, err
	}
	if refused, err := w.refused(ctx, a.Store, res, th, held); err != nil {
		return false, err
	} else if refused {
		return false, records.Partialf(
			"the service refused a change to thread %s, so nobody else can see it to answer; see `ark status`", th.ID)
	}
	if th.Status == "closed" {
		return false, records.Conflictf("thread %s is closed and has no new messages", th.ID)
	}
	return false, nil
}

// read loads the thread and its messages in arrival order.
func (w *threadWatch) read(ctx context.Context, s *store.Store) (*store.Thread, []*store.Message, error) {
	th, err := s.ResolveThread(ctx, w.thread)
	if err != nil {
		return nil, nil, err
	}
	w.thread = th.ID
	msgs, err := s.MessagesByArrival(ctx, th.ID)
	return th, msgs, err
}

// unreported picks the messages this watch is for out of those held.
func (w *threadWatch) unreported(held []*store.Message) ([]*store.Message, error) {
	if w.since == "" {
		var fresh []*store.Message
		for _, m := range held {
			if !w.seen[m.ID] {
				fresh = append(fresh, m)
			}
		}
		return fresh, nil
	}
	at := -1
	for i, m := range held {
		if !strings.HasPrefix(m.ID, w.since) {
			continue
		}
		if at >= 0 {
			return nil, records.Validationf("ambiguous id prefix %q (matches %s and %s)",
				w.since, held[at].ID, m.ID)
		}
		at = i
	}
	if at < 0 {
		return nil, records.NotFoundf("no message matching %q on thread %s", w.since, w.thread)
	}
	w.since = held[at].ID
	return held[at+1:], nil
}

// refused reports whether the service turned down what this watch is waiting
// for an answer to: a message this poll sent, or the thread or the --since
// message in any sync before it, which may have been somebody else's `ark
// sync`. An older refusal of another message is not a reason to stop
// listening, and neither is one about any other record.
func (w *threadWatch) refused(ctx context.Context, s *store.Store, res *arksync.Result,
	th *store.Thread, held []*store.Message) (bool, error) {
	for _, issue := range res.Issues {
		if issue.Status == "rejected" && slices.ContainsFunc(held, func(m *store.Message) bool {
			return m.ID == issue.RecordID
		}) {
			return true, nil
		}
	}
	if diverged, err := s.Diverged(ctx, records.TypeThread, th.ID); diverged || err != nil {
		return diverged, err
	}
	if w.since == "" {
		return false, nil
	}
	return s.Diverged(ctx, records.TypeMessage, w.since)
}

// tolerate swallows a failure that waiting may fix, saying so the first time
// in a row it happens, and returns any other.
func (w *threadWatch) tolerate(err error) error {
	if !mayPass(err) {
		return err
	}
	if !w.failing {
		w.failing = true
		w.warn("sync failed, still watching: %v", err)
	}
	return nil
}

// mayPass reports whether a failed poll is worth repeating.
func mayPass(err error) bool {
	var e *records.Error
	if !errors.As(err, &e) {
		// Unclassified: a response cut short, a proxy's login page, a 429.
		// Going on is the safer mistake, because it has been said on stderr;
		// a wait that ended over a blip loses the reply it was for.
		return true
	}
	switch e.Kind {
	case records.KindOffline:
		return true
	case records.KindConflict:
		return true // the service lost a write race and asks for a retry
	case records.KindDatabase:
		return db.IsBusy(err)
	}
	return false
}

func (w *threadWatch) timedOut(after time.Duration) error {
	if w.failing {
		return records.Timeoutf("no new message on thread %s after %s, and the last sync failed", w.thread, after)
	}
	return records.Timeoutf("no new message on thread %s after %s", w.thread, after)
}

func (w *threadWatch) warn(format string, args ...any) {
	fmt.Fprintf(w.cmd.ErrOrStderr(), "ark: "+format+"\n", args...)
}

func isNotFound(err error) bool {
	var e *records.Error
	return errors.As(err, &e) && e.Kind == records.KindNotFound
}
