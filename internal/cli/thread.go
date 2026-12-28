package cli

import (
	"fmt"
	"strings"
	"unicode"

	"github.com/spf13/cobra"

	"github.com/elk-work/ark/internal/app"
	"github.com/elk-work/ark/internal/records"
	"github.com/elk-work/ark/internal/store"
)

func newThreadCmd(g *globals) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "thread",
		Short: "Record the conversations around work",
	}
	cmd.AddCommand(
		newThreadCreateCmd(g),
		newThreadListCmd(g),
		newThreadViewCmd(g),
		newThreadMessageCmd(g),
		newThreadWatchCmd(g),
		newThreadCloseCmd(g),
	)
	return cmd
}

func newThreadCreateCmd(g *globals) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create a thread, optionally linked to a task",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			a, err := g.open(cmd)
			if err != nil {
				return err
			}
			defer a.Close()
			ctx := cmd.Context()
			title, _ := cmd.Flags().GetString("title")
			taskRef, _ := cmd.Flags().GetString("task")
			var taskID string
			if taskRef != "" {
				t, err := a.Store.ResolveTask(ctx, taskRef)
				if err != nil {
					return err
				}
				taskID = t.ID
			}
			th, err := a.Store.CreateThread(ctx, taskID, title)
			if err != nil {
				return err
			}
			p := g.printer(cmd)
			return p.Result(th, func() {
				p.Line("Created thread %s: %s", th.ID, th.Title)
			})
		},
	}
	cmd.Flags().StringP("title", "t", "", "thread title (required)")
	cmd.Flags().String("task", "", "link to task (number or id)")
	cmd.MarkFlagRequired("title")
	return cmd
}

func newThreadListCmd(g *globals) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List threads",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			a, err := g.open(cmd)
			if err != nil {
				return err
			}
			defer a.Close()
			ctx := cmd.Context()
			taskRef, _ := cmd.Flags().GetString("task")
			var taskID string
			if taskRef != "" {
				t, err := a.Store.ResolveTask(ctx, taskRef)
				if err != nil {
					return err
				}
				taskID = t.ID
			}
			threads, err := a.Store.ListThreads(ctx, taskID)
			if err != nil {
				return err
			}
			p := g.printer(cmd)
			if p.JSON {
				if threads == nil {
					threads = []*store.Thread{}
				}
				return p.JSONValue(threads)
			}
			if len(threads) == 0 {
				p.Line("no threads")
				return nil
			}
			rows := make([][]string, len(threads))
			for i, th := range threads {
				rows[i] = []string{shortID(th.ID), th.Status,
					records.Truncate(th.Title, 60), records.FormatTime(th.CreatedAt)}
			}
			p.Table([]string{"THREAD", "STATUS", "TITLE", "CREATED"}, rows)
			return nil
		},
	}
	cmd.Flags().String("task", "", "only threads for this task (number or id)")
	return cmd
}

type threadDetail struct {
	*store.Thread
	Messages []*store.Message `json:"messages"`
}

func newThreadViewCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "view <id>",
		Short: "Show a thread and its messages",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, err := g.open(cmd)
			if err != nil {
				return err
			}
			defer a.Close()
			ctx := cmd.Context()
			th, err := a.Store.ResolveThread(ctx, args[0])
			if err != nil {
				return err
			}
			msgs, err := a.Store.ListMessages(ctx, th.ID)
			if err != nil {
				return err
			}
			if msgs == nil {
				msgs = []*store.Message{}
			}
			return printThread(cmd, g, a, threadDetail{Thread: th, Messages: msgs})
		},
	}
}

// printThread writes a thread for a person to read, or as JSON. Its text was
// written on other machines, so none of it reaches the terminal raw.
func printThread(cmd *cobra.Command, g *globals, a *app.Context, d threadDetail) error {
	names, err := store.ActorNames(cmd.Context(), a.DB)
	if err != nil {
		return err
	}
	p := g.printer(cmd)
	return p.Result(d, func() {
		p.Line("thread %s  [%s]", d.ID, d.Status)
		p.Line("title  %s", printable(d.Title))
		if d.TaskID != "" {
			p.Line("task   %s", d.TaskID)
		}
		for _, m := range d.Messages {
			p.Line("\n[%s] %s (%s) at %s", m.Role, printable(actorName(names, m.CreatedBy)),
				m.CreatedByType, records.FormatTime(m.CreatedAt))
			p.Line("%s", printable(m.Body))
		}
	})
}

// printable spells out the control characters in s, other than newline and
// tab, so that an escape sequence shows as text instead of acting on the
// terminal. A Windows line ending is a newline.
func printable(s string) string {
	var b strings.Builder
	for _, r := range strings.ReplaceAll(s, "\r\n", "\n") {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			fmt.Fprintf(&b, `\x%02x`, r)
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func newThreadMessageCmd(g *globals) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "message <id>",
		Short: "Append a message to a thread",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, err := g.open(cmd)
			if err != nil {
				return err
			}
			defer a.Close()
			b, err := body(cmd)
			if err != nil {
				return err
			}
			role, _ := cmd.Flags().GetString("role")
			meta, _ := cmd.Flags().GetString("metadata")
			m, err := a.Store.AddMessage(cmd.Context(), args[0], role, b, meta)
			if err != nil {
				return err
			}
			p := g.printer(cmd)
			return p.Result(m, func() {
				p.Line("Added %s message %s", m.Role, m.ID)
			})
		},
	}
	addBodyFlags(cmd)
	cmd.Flags().StringP("role", "r", "user", "message role (user, agent, system, tool)")
	cmd.Flags().String("metadata", "", "structured metadata as JSON")
	return cmd
}

func newThreadCloseCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "close <id>",
		Short: "Close a thread",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, err := g.open(cmd)
			if err != nil {
				return err
			}
			defer a.Close()
			th, err := a.Store.CloseThread(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			p := g.printer(cmd)
			return p.Result(th, func() {
				p.Line("Closed thread %s: %s", th.ID, th.Title)
			})
		},
	}
}
