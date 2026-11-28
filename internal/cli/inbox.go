package cli

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

func init() {
	Register(Command{
		Name:     "inbox",
		Synopsis: "inbox [--action | --unread]",
		Summary:  "list the decisions that wait for you and the threads with something new",
		Setup:    setupInbox,
	})
	registerGroup("thread", "read the threads of the inbox", []subcommand{{
		name:     "show",
		synopsis: "show <id>",
		summary:  "show a thread's entries and its open decisions, and mark it read",
		setup:    setupThreadShow,
	}})
	registerGroup("decision", "read the decisions of the inbox", []subcommand{{
		name:     "show",
		synopsis: "show <id>",
		summary:  "show a decision, its evidence, its options and its answer",
		setup:    setupDecisionShow,
	}})
	Register(Command{
		Name:     "decide",
		Synopsis: "decide <id> --option <key> [--comment <text>] [--record]",
		Summary:  "answer a decision with one of its options",
		Setup:    setupDecide,
	})
}

// listedDecision is a decision as the inbox prints it.
type listedDecision struct {
	ID        int64   `json:"id"`
	Kind      string  `json:"kind"`
	Workspace *string `json:"workspace"`
	Item      *int64  `json:"item"`
	Question  string  `json:"question"`
}

// listedThread is a thread as the inbox prints it.
type listedThread struct {
	ID           int64   `json:"id"`
	Workspace    *string `json:"workspace"`
	Item         *int64  `json:"item"`
	Title        string  `json:"title"`
	LastActivity string  `json:"last_activity"`
}

// whereOf is the workspace and item a line of the inbox names: the
// workspace, or brief for the brief's thread, then " item <n>" where there
// is one.
func whereOf(workspace *string, item *int64) string {
	where := "brief"
	if workspace != nil {
		where = *workspace
	}
	if item != nil {
		where += " item " + strconv.FormatInt(*item, 10)
	}
	return where
}

func setupInbox(fs *flag.FlagSet) func(*Call, []string) int {
	action := fs.Bool("action", false, "list only the decisions that wait for you")
	unread := fs.Bool("unread", false, "list only the threads with something new")
	return func(c *Call, args []string) int {
		switch {
		case len(args) > 0:
			return c.UsageError("unexpected argument %q", args[0])
		case *action && *unread:
			return c.UsageError("give --action or --unread, not both")
		}
		answer := map[string][]json.RawMessage{}
		if !*unread {
			items, code := c.allPages("/api/v1/decisions")
			if code != 0 {
				return code
			}
			answer["action"] = items
		}
		if !*action {
			items, code := c.allPages("/api/v1/threads?view=unread")
			if code != 0 {
				return code
			}
			answer["unread"] = items
		}
		if c.JSON {
			out, _ := json.Marshal(answer)
			fmt.Fprintf(c.Stdout, "%s\n", out)
			return 0
		}
		if items, ok := answer["action"]; ok {
			if code := c.printSection(items, "Action", "Action: nothing waits for you", func(raw json.RawMessage) (string, error) {
				var d listedDecision
				err := json.Unmarshal(raw, &d)
				return fmt.Sprintf("%d %s %s %s", d.ID, d.Kind, whereOf(d.Workspace, d.Item), d.Question), err
			}); code != 0 {
				return code
			}
		}
		if items, ok := answer["unread"]; ok {
			return c.printSection(items, "Unread", "Unread: nothing new", func(raw json.RawMessage) (string, error) {
				var th listedThread
				err := json.Unmarshal(raw, &th)
				return fmt.Sprintf("%d %s %s %s", th.ID, whereOf(th.Workspace, th.Item), th.Title, th.LastActivity), err
			})
		}
		return 0
	}
}

// printSection prints the section of the inbox headed head, one line per
// item, or the line empty when there is none.
func (c *Call) printSection(items []json.RawMessage, head, empty string, line func(json.RawMessage) (string, error)) int {
	if len(items) == 0 {
		fmt.Fprintln(c.Stdout, empty)
		return 0
	}
	lines := make([]string, 0, len(items))
	for _, raw := range items {
		l, err := line(raw)
		if err != nil {
			fmt.Fprintf(c.Stderr, "nightshiftd answered an item of the inbox that is not JSON: %v\n", err)
			return 1
		}
		lines = append(lines, l)
	}
	fmt.Fprintf(c.Stdout, "%s\n%s\n", head, strings.Join(lines, "\n"))
	return 0
}

// allPages requests the list at path and every page after it, following
// next_cursor until it is null, and returns the items of all of them.
func (c *Call) allPages(path string) ([]json.RawMessage, int) {
	items := []json.RawMessage{}
	cursor := ""
	for {
		page := path
		if cursor != "" {
			sep := "?"
			if strings.Contains(path, "?") {
				sep = "&"
			}
			page += sep + "cursor=" + url.QueryEscape(cursor)
		}
		answer, code := c.Request(http.MethodGet, page, nil)
		if code != 0 {
			return nil, code
		}
		var list struct {
			Items      []json.RawMessage `json:"items"`
			NextCursor *string           `json:"next_cursor"`
		}
		if err := json.Unmarshal(answer, &list); err != nil {
			fmt.Fprintf(c.Stderr, "nightshiftd answered a list that is not JSON: %v\n", err)
			return nil, 1
		}
		items = append(items, list.Items...)
		if list.NextCursor == nil || *list.NextCursor == "" {
			return items, 0
		}
		cursor = *list.NextCursor
	}
}

func setupThreadShow(*flag.FlagSet) func(*Call, []string) int {
	return func(c *Call, args []string) int {
		id, code := positiveID(c, args, "thread id")
		if code != 0 {
			return code
		}
		answer, code := c.Request(http.MethodGet, "/api/v1/threads/"+strconv.FormatInt(id, 10), nil)
		if code != 0 {
			return code
		}
		var th struct {
			ID      int64  `json:"id"`
			Title   string `json:"title"`
			Entries []struct {
				Time   string `json:"time"`
				Kind   string `json:"kind"`
				Text   string `json:"text"`
				Unread bool   `json:"unread"`
			} `json:"entries"`
			OpenDecisions []struct {
				ID   int64  `json:"id"`
				Kind string `json:"kind"`
			} `json:"open_decisions"`
		}
		if code, text := c.printAnswer(answer, &th, "a thread"); !text {
			return code
		}
		fmt.Fprintf(c.Stdout, "thread %d: %s\n", th.ID, th.Title)
		for _, e := range th.Entries {
			mark := "  "
			if e.Unread {
				mark = "* "
			}
			fmt.Fprintf(c.Stdout, "%s%s %s %s\n", mark, e.Time, e.Kind, e.Text)
		}
		for _, d := range th.OpenDecisions {
			fmt.Fprintf(c.Stdout, "decision %d (%s) waits: nightshift decision show %d\n", d.ID, d.Kind, d.ID)
		}
		return 0
	}
}

func setupDecisionShow(*flag.FlagSet) func(*Call, []string) int {
	return func(c *Call, args []string) int {
		id, code := positiveID(c, args, "decision id")
		if code != 0 {
			return code
		}
		answer, code := c.Request(http.MethodGet, "/api/v1/decisions/"+strconv.FormatInt(id, 10), nil)
		if code != 0 {
			return code
		}
		var d struct {
			ID       int64  `json:"id"`
			Kind     string `json:"kind"`
			State    string `json:"state"`
			Thread   string `json:"thread"`
			Item     *int64 `json:"item"`
			Question string `json:"question"`
			Blocks   string `json:"blocks"`
			Evidence []struct {
				Label string `json:"label"`
				URL   string `json:"url"`
				Text  string `json:"text"`
			} `json:"evidence"`
			Options []struct {
				Key             string `json:"key"`
				Does            string `json:"does"`
				CommentRequired bool   `json:"comment_required"`
				Recommended     bool   `json:"recommended"`
			} `json:"options"`
			Answer *struct {
				Option  string `json:"option"`
				Comment string `json:"comment"`
				Record  bool   `json:"record"`
				Time    string `json:"time"`
			} `json:"answer"`
			ClosedReason *string `json:"closed_reason"`
		}
		if code, text := c.printAnswer(answer, &d, "a decision"); !text {
			return code
		}
		fmt.Fprintf(c.Stdout, "decision %d (%s) %s\n%s\n", d.ID, d.Kind, d.State, d.Question)
		thread := "thread: " + d.Thread
		if d.Item != nil {
			thread += " item " + strconv.FormatInt(*d.Item, 10)
		}
		fmt.Fprintln(c.Stdout, thread)
		if d.Blocks != "" {
			fmt.Fprintf(c.Stdout, "blocks: %s\n", d.Blocks)
		}
		for _, e := range d.Evidence {
			what := e.URL
			if what == "" {
				what = e.Text
			}
			fmt.Fprintf(c.Stdout, "evidence: %s: %s\n", e.Label, what)
		}
		for _, o := range d.Options {
			line := fmt.Sprintf("option %s: %s", o.Key, o.Does)
			if o.Recommended {
				line += " (recommended)"
			}
			if o.CommentRequired {
				line += " (comment required)"
			}
			fmt.Fprintln(c.Stdout, line)
		}
		switch {
		case d.Answer != nil:
			line := fmt.Sprintf("answered %s: %s", d.Answer.Time, d.Answer.Option)
			if d.Answer.Comment != "" {
				line += ": " + d.Answer.Comment
			}
			if d.Answer.Record {
				line += " (recorded)"
			}
			fmt.Fprintln(c.Stdout, line)
		case d.ClosedReason != nil:
			fmt.Fprintf(c.Stdout, "closed: %s\n", *d.ClosedReason)
		}
		return 0
	}
}

// decideFlags are the flags of decide.
type decideFlags struct {
	option string
	// comment is nil unless --comment was given.
	comment *string
	record  bool
}

// define declares the flags on fs with the values they hold as their
// defaults, so that they are declared again for the flags after the id.
func (f *decideFlags) define(fs *flag.FlagSet) {
	fs.StringVar(&f.option, "option", f.option, "the `key` of the option you choose")
	fs.Func("comment", "a `text` to go with the answer", func(v string) error {
		f.comment = &v
		return nil
	})
	fs.BoolVar(&f.record, "record", f.record, "ask for the answer to be recorded as a rule for later decisions")
}

func setupDecide(fs *flag.FlagSet) func(*Call, []string) int {
	f := &decideFlags{}
	f.define(fs)
	return func(c *Call, args []string) int {
		args, err := c.parseRest(args, f.define)
		if err != nil {
			return usageExit(err)
		}
		id, code := positiveID(c, args, "decision id")
		switch {
		case code != 0:
			return code
		case f.option == "":
			return c.UsageError("give the option you choose with --option")
		}
		body := map[string]any{"option": f.option}
		if f.comment != nil {
			body["comment"] = *f.comment
		}
		if f.record {
			body["record"] = true
		}
		answer, code := c.post("/api/v1/decisions/"+strconv.FormatInt(id, 10)+"/answer", body)
		if code != 0 {
			return code
		}
		if c.JSON {
			c.Stdout.Write(answer)
			return 0
		}
		fmt.Fprintf(c.Stdout, "decision %d answered: %s\n", id, f.option)
		return 0
	}
}
