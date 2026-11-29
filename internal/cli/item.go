package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// itemStates are the states of a work item, in the order an item goes
// through them.
var itemStates = []string{"new", "planning", "awaiting_approval", "ready", "implementing", "reviewing", "landing",
	"verifying", "publishing", "done", "abandoned"}

// maxText is the longest text of an item, in Unicode code points.
const maxText = 20_000

func init() {
	AddWorkspaceListColumn("items", openItems)
	registerGroup("item", "take in work items, plan, list, show, note, take over, pause, resume and abandon them", itemCommands)
}

// itemCommands are the commands of nightshift item, in the order its usage
// lists them.
var itemCommands = []subcommand{
	{
		name:     "new",
		synopsis: "new <slug> --text <text> [--kind defect|change_request] [--no-plan-approval]",
		summary:  "create a work item from a text",
		setup:    setupItemNew,
	},
	{
		name:     "import",
		synopsis: "import <slug> (--issue <N> [--no-plan-approval] | --spec <NN>)",
		summary:  "create a work item from an issue of the forge or from a spec package",
		setup:    setupItemImport,
	},
	{
		name:     "plan",
		synopsis: "plan <N> [--no-plan-approval]",
		summary:  "have a work item planned that waits in new, such as a part split off another",
		setup:    setupItemPlan,
	},
	{
		name:     "list",
		synopsis: "list [<slug>] [--state <state>]",
		summary:  "list the work items, of one workspace or in one state",
		setup:    setupItemList,
	},
	{
		name:     "show",
		synopsis: "show <N>",
		summary:  "show a work item, its source and what it waits on",
		setup:    setupItemShow,
	},
	{
		name:     "note",
		synopsis: "note <N> <text>",
		summary:  "tell a work item something its next session must follow, interrupting none",
		setup:    setupItemNote,
	},
	{
		name:     "take-over",
		synopsis: "take-over <N>",
		summary:  "push to a work item's branch yourself: end its session and run nothing for it until you resume it",
		setup:    setupItemTakeOver,
	},
	{
		name:     "abandon",
		synopsis: "abandon <N>",
		summary:  "end a work item that has not landed",
		setup:    setupItemAbandon,
	},
	{
		name:     "pause",
		synopsis: "pause <N>",
		summary:  "hold a work item: end its session and start none until it is resumed",
		setup:    setupItemPause,
	},
	{
		name:     "resume",
		synopsis: "resume <N>",
		summary:  "let a paused work item go on with the step of its state",
		setup:    setupItemResume,
	},
}

// subcommand is one command of a group of commands, such as nightshift
// item new.
type subcommand struct {
	// name is the word after the group's name that selects the command.
	name string
	// synopsis follows "nightshift <group> " in the command's usage.
	synopsis string
	// summary is the line that describes the command in the group's usage.
	summary string
	// setup declares the command's flags on fs and returns the function
	// that runs it with its positional arguments once fs is parsed. Flags
	// are accepted before and after the positional arguments.
	setup func(fs *flag.FlagSet) func(c *Call, args []string) int
}

// registerGroup registers the command group, which selects one of cmds by
// its first argument.
func registerGroup(group, summary string, cmds []subcommand) {
	Register(Command{
		Name:     group,
		Synopsis: group + " <command> [arguments]",
		Summary:  summary,
		Setup: func(*flag.FlagSet) func(*Call, []string) int {
			return func(c *Call, args []string) int { return runGroup(c, group, cmds, args) }
		},
	})
}

func printGroupUsage(w io.Writer, group string, cmds []subcommand) {
	fmt.Fprintf(w, "usage: nightshift %s <command> [arguments] [flags]\n", group)
	fmt.Fprintln(w, "\ncommands:")
	for _, sc := range cmds {
		fmt.Fprintf(w, "  %-10s %s\n", sc.name, sc.summary)
	}
}

// runGroup selects the command of group named by args[0] and runs it with
// the rest, the global flags accepted among them too.
func runGroup(c *Call, group string, cmds []subcommand, args []string) int {
	if len(args) == 0 {
		fmt.Fprintf(c.Stderr, "nightshift %s: no command given\n", group)
		printGroupUsage(c.Stderr, group, cmds)
		return 2
	}
	i := slices.IndexFunc(cmds, func(sc subcommand) bool { return sc.name == args[0] })
	if i < 0 {
		fmt.Fprintf(c.Stderr, "nightshift %s: unknown command %q\n", group, args[0])
		printGroupUsage(c.Stderr, group, cmds)
		return 2
	}
	sc := cmds[i]
	fs := flag.NewFlagSet("nightshift "+group+" "+sc.name, flag.ContinueOnError)
	fs.SetOutput(c.Stderr)
	// Empty but for --json, so that only what is given here overrides what
	// the call resolved from the flags before the command's name.
	g := globals{json: c.JSON}
	g.define(fs)
	run := sc.setup(fs)
	fs.Usage = func() {
		fmt.Fprintf(c.Stderr, "usage: nightshift %s %s\n\n%s\n\nflags:\n", group, sc.synopsis, sc.summary)
		fs.PrintDefaults()
	}
	positional, err := parseInterleaved(fs, args[1:])
	if err != nil {
		return usageExit(err)
	}
	c.override(g)
	c.name, c.usage = group+" "+sc.name, fs.Usage
	return run(c, positional)
}

// override applies the global flags given after the command's name.
func (c *Call) override(g globals) {
	if g.addr != "" {
		c.addr = g.addr
	}
	if g.tokenFile != "" {
		c.tokenPath = g.tokenFile
	}
	c.JSON = g.json
}

// parseRest parses the flags among args, the positional arguments of a
// command of its own and what follows them, and returns the positional
// arguments: Run's parse stops at the first one. define declares the
// command's flags with the values they hold as their defaults, so that
// what was parsed before stays.
func (c *Call) parseRest(args []string, define func(fs *flag.FlagSet)) ([]string, error) {
	fs := flag.NewFlagSet("nightshift "+c.name, flag.ContinueOnError)
	fs.SetOutput(c.Stderr)
	g := globals{json: c.JSON}
	g.define(fs)
	define(fs)
	fs.Usage = c.usage
	positional, err := parseInterleaved(fs, args)
	if err != nil {
		return nil, err
	}
	c.override(g)
	return positional, nil
}

// post sends v as the JSON body of a POST for path, as Request does.
func (c *Call) post(path string, v any) ([]byte, int) {
	body, err := json.Marshal(v)
	if err != nil {
		fmt.Fprintf(c.Stderr, "nightshift %s: %v\n", c.name, err)
		return nil, 1
	}
	return c.Request(http.MethodPost, path, bytes.NewReader(body))
}

// positiveID is the one positional argument of a command that takes the
// id or number what and nothing else, or the usage error's exit code.
func positiveID(c *Call, args []string, what string) (int64, int) {
	switch {
	case len(args) == 0:
		return 0, c.UsageError("no %s given", what)
	case len(args) > 1:
		return 0, c.UsageError("unexpected argument %q", args[1])
	}
	id, ok := parsePositive(args[0])
	if !ok {
		return 0, c.UsageError("the %s %q is not a positive integer", what, args[0])
	}
	return id, 0
}

// parsePositive reads a positive decimal integer written with digits only.
func parsePositive(s string) (int64, bool) {
	if s == "" || strings.Trim(s, "0123456789") != "" {
		return 0, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil && n > 0
}

// noPlanApproval defines --no-plan-approval on fs.
func noPlanApproval(fs *flag.FlagSet) *bool {
	return fs.Bool("no-plan-approval", false, "start implementing once planned, without asking you to approve the plan")
}

func setupItemNew(fs *flag.FlagSet) func(*Call, []string) int {
	text := fs.String("text", "", "the item's `text`, 1 to 20,000 characters; its first line is the title")
	var kind string
	fs.Func("kind", "the item's `kind`, defect or change_request (default change_request)", func(v string) error {
		if v != "defect" && v != "change_request" {
			return errors.New("not defect or change_request")
		}
		kind = v
		return nil
	})
	unplanned := noPlanApproval(fs)
	return func(c *Call, args []string) int {
		slug, code := slugOnly(c, args)
		switch {
		case code != 0:
			return code
		case *text == "":
			return c.UsageError("give the item's text with --text")
		case utf8.RuneCountInString(*text) > maxText:
			return c.UsageError("the text has %d characters, more than %d", utf8.RuneCountInString(*text), maxText)
		}
		body := map[string]any{"workspace": slug, "text": *text}
		if kind != "" {
			body["kind"] = kind
		}
		if *unplanned {
			body["no_plan_approval"] = true
		}
		return c.printCreated(c.post("/api/v1/items", body))
	}
}

// specNumber is a spec package's number as the import takes it.
var specNumber = regexp.MustCompile(`^[0-9]{2,}$`)

func setupItemImport(fs *flag.FlagSet) func(*Call, []string) int {
	var issue int64
	fs.Func("issue", "the `number` of the forge's issue to import", func(v string) error {
		n, ok := parsePositive(v)
		if !ok {
			return errors.New("not a positive integer")
		}
		issue = n
		return nil
	})
	var spec string
	fs.Func("spec", "the `number` of the spec package to import, two digits or more, such as 04", func(v string) error {
		if !specNumber.MatchString(v) {
			return errors.New("not two or more digits, such as 04")
		}
		spec = v
		return nil
	})
	unplanned := noPlanApproval(fs)
	return func(c *Call, args []string) int {
		slug, code := slugOnly(c, args)
		switch {
		case code != 0:
			return code
		case (issue == 0) == (spec == ""):
			return c.UsageError("give either --issue or --spec")
		case spec != "" && *unplanned:
			return c.UsageError("--no-plan-approval is for an issue; a package's plan needs no approval")
		}
		body := map[string]any{"workspace": slug}
		if spec != "" {
			body["spec"] = spec
		} else {
			body["issue"] = issue
		}
		if *unplanned {
			body["no_plan_approval"] = true
		}
		return c.printCreated(c.post("/api/v1/items/import", body))
	}
}

// printCreated prints the item a creation answered, its number and its
// thread, and returns the exit code.
func (c *Call) printCreated(answer []byte, code int) int {
	if code != 0 {
		return code
	}
	var it shownItem
	if code, text := c.printAnswer(answer, &it, "an item"); !text {
		return code
	}
	fmt.Fprintf(c.Stdout, "item %d\nthread %s\n", it.Number, it.Thread)
	return 0
}

// shownItem is the item object as list and show print it.
type shownItem struct {
	Number     int64  `json:"number"`
	Workspace  string `json:"workspace"`
	Kind       string `json:"kind"`
	Title      string `json:"title"`
	State      string `json:"state"`
	StateSince string `json:"state_since"`
	Source     struct {
		Type     string `json:"type"`
		Issue    int64  `json:"issue"`
		URL      string `json:"url"`
		SpecID   string `json:"spec_id"`
		SpecName string `json:"spec_name"`
		Item     int64  `json:"item"`
	} `json:"source"`
	Parent    *int64  `json:"parent"`
	Children  []int64 `json:"children"`
	Thread    string  `json:"thread"`
	WaitingOn *struct {
		ID       int64  `json:"id"`
		Kind     string `json:"kind"`
		Question string `json:"question"`
	} `json:"waiting_on"`
	WaitsFor *string  `json:"waits_for"`
	Markers  []string `json:"markers"`
}

// markers is " [<marker>, …]", or nothing for an item without markers.
func (it shownItem) markers() string {
	if len(it.Markers) == 0 {
		return ""
	}
	return " [" + strings.Join(it.Markers, ", ") + "]"
}

func setupItemList(fs *flag.FlagSet) func(*Call, []string) int {
	var state string
	fs.Func("state", "list only the items in `state`, one of "+strings.Join(itemStates, ", "), func(v string) error {
		if !slices.Contains(itemStates, v) {
			return errors.New("not a state of an item")
		}
		state = v
		return nil
	})
	return func(c *Call, args []string) int {
		if len(args) > 1 {
			return c.UsageError("unexpected argument %q", args[1])
		}
		query := url.Values{}
		if len(args) == 1 {
			query.Set("workspace", args[0])
		}
		if state != "" {
			query.Set("state", state)
		}
		path := "/api/v1/items"
		if len(query) > 0 {
			path += "?" + query.Encode()
		}
		answer, code := c.Request(http.MethodGet, path, nil)
		if code != 0 {
			return code
		}
		var list struct {
			Items []shownItem `json:"items"`
		}
		if code, text := c.printAnswer(answer, &list, "a list of items"); !text {
			return code
		}
		for _, it := range list.Items {
			line := fmt.Sprintf("#%d %s %s%s", it.Number, it.Workspace, it.State, it.markers())
			if w := it.WaitingOn; w != nil {
				line += fmt.Sprintf(" waiting on %s decision %d", w.Kind, w.ID)
			}
			fmt.Fprintln(c.Stdout, line+" "+it.Title)
		}
		return 0
	}
}

func setupItemShow(*flag.FlagSet) func(*Call, []string) int {
	return func(c *Call, args []string) int {
		number, code := positiveID(c, args, "item number")
		if code != 0 {
			return code
		}
		answer, code := c.Request(http.MethodGet, "/api/v1/items/"+strconv.FormatInt(number, 10), nil)
		if code != 0 {
			return code
		}
		var it shownItem
		if code, text := c.printAnswer(answer, &it, "an item"); !text {
			return code
		}
		fmt.Fprintf(c.Stdout, "item %d (%s) %s\n", it.Number, it.Kind, it.Title)
		fmt.Fprintf(c.Stdout, "workspace: %s\n", it.Workspace)
		fmt.Fprintf(c.Stdout, "state: %s since %s%s\n", it.State, it.StateSince, it.markers())
		if w := it.WaitingOn; w != nil {
			fmt.Fprintf(c.Stdout, "waiting on: %s decision %d: %s\n", w.Kind, w.ID, w.Question)
		} else {
			fmt.Fprintln(c.Stdout, "waiting on: nothing")
		}
		if it.WaitsFor != nil {
			fmt.Fprintf(c.Stdout, "waits for: %s\n", *it.WaitsFor)
		}
		switch src := it.Source; src.Type {
		case "issue":
			fmt.Fprintf(c.Stdout, "source: issue #%d %s\n", src.Issue, src.URL)
		case "spec":
			fmt.Fprintf(c.Stdout, "source: package %s_%s\n", src.SpecID, src.SpecName)
		case "item":
			fmt.Fprintf(c.Stdout, "source: item %d\n", src.Item)
		default:
			fmt.Fprintf(c.Stdout, "source: %s\n", src.Type)
		}
		if it.Parent != nil {
			fmt.Fprintf(c.Stdout, "parent: item %d\n", *it.Parent)
		}
		if len(it.Children) > 0 {
			children := make([]string, 0, len(it.Children))
			for _, n := range it.Children {
				children = append(children, "item "+strconv.FormatInt(n, 10))
			}
			fmt.Fprintf(c.Stdout, "children: %s\n", strings.Join(children, ", "))
		}
		fmt.Fprintf(c.Stdout, "thread: %s\n", it.Thread)
		return 0
	}
}

func setupItemAbandon(*flag.FlagSet) func(*Call, []string) int {
	return func(c *Call, args []string) int {
		number, code := positiveID(c, args, "item number")
		if code != 0 {
			return code
		}
		answer, code := c.Request(http.MethodPost, "/api/v1/items/"+strconv.FormatInt(number, 10)+"/abandon", nil)
		if code != 0 {
			return code
		}
		if c.JSON {
			c.Stdout.Write(answer)
			return 0
		}
		fmt.Fprintf(c.Stdout, "item %d abandoned\n", number)
		return 0
	}
}

func setupItemPlan(fs *flag.FlagSet) func(*Call, []string) int {
	unapproved := noPlanApproval(fs)
	return func(c *Call, args []string) int {
		number, code := positiveID(c, args, "item number")
		if code != 0 {
			return code
		}
		body := map[string]any{}
		if *unapproved {
			body["no_plan_approval"] = true
		}
		answer, code := c.post("/api/v1/items/"+strconv.FormatInt(number, 10)+"/plan", body)
		if code != 0 {
			return code
		}
		if c.JSON {
			c.Stdout.Write(answer)
			return 0
		}
		fmt.Fprintf(c.Stdout, "planning item %d\n", number)
		return 0
	}
}

// openItems is the column items of `workspace list`: the workspace's open
// items, "<total> open (<count> <state>, …)" in the order of the states,
// or "0 open"; nothing when the object has no member items.
func openItems(obj map[string]any) string {
	counts, ok := obj["items"].(map[string]any)
	if !ok {
		return ""
	}
	states := make([]string, 0, len(counts))
	for state := range counts {
		states = append(states, state)
	}
	// A state this client does not know comes after the known ones.
	slices.SortFunc(states, func(a, b string) int {
		ia, ib := slices.Index(itemStates, a), slices.Index(itemStates, b)
		if ia < 0 {
			ia = len(itemStates)
		}
		if ib < 0 {
			ib = len(itemStates)
		}
		if ia != ib {
			return ia - ib
		}
		return strings.Compare(a, b)
	})
	total := 0
	var parts []string
	for _, state := range states {
		n, ok := counts[state].(float64)
		if !ok || n < 1 {
			continue
		}
		total += int(n)
		parts = append(parts, fmt.Sprintf("%d %s", int(n), state))
	}
	if total == 0 {
		return "0 open"
	}
	return fmt.Sprintf("%d open (%s)", total, strings.Join(parts, ", "))
}
