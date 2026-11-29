package impl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/agent-fox-dev/nightshift/internal/item"
)

// titleLength is how many code points of its text's first line an item
// has as its title.
const titleLength = 80

// openItem is one thing an implementation left open, as a session's
// result document lists it. A member may be a text or a list of texts.
type openItem struct {
	Title   json.RawMessage `json:"title"`
	Missing json.RawMessage `json:"missing"`
	Why     json.RawMessage `json:"why"`
	Closes  json.RawMessage `json:"closes"`
}

// textOf is the text of a member of a result document: a string as it
// is, the elements of a list joined with ", ", anything else as it was
// written; empty for a member that is not there.
func textOf(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return strings.TrimSpace(text)
	}
	var list []json.RawMessage
	if json.Unmarshal(raw, &list) == nil {
		var parts []string
		for _, el := range list {
			if part := textOf(el); part != "" {
				parts = append(parts, part)
			}
		}
		return strings.Join(parts, ", ")
	}
	if text = strings.TrimSpace(string(raw)); text == "null" {
		return ""
	}
	return text
}

// text is the text of the item made of the open item: its title, then
// what is missing, why, and what it closes, each a paragraph where it is
// there, cut to the length an item's text may have.
func (o openItem) text() string {
	var parts []string
	for _, part := range []string{textOf(o.Title), textOf(o.Missing), textOf(o.Why)} {
		if part != "" {
			parts = append(parts, part)
		}
	}
	if closes := textOf(o.Closes); closes != "" {
		parts = append(parts, "closes: "+closes)
	}
	return cutRunes(strings.Join(parts, "\n\n"), item.MaxText)
}

// cutRunes is text cut to at most n code points.
func cutRunes(text string, n int) string {
	if r := []rune(text); len(r) > n {
		return string(r[:n])
	}
	return text
}

// titleLine is the title an item made of text gets: its first line that
// is not blank, cut as the item service cuts it.
func titleLine(text string) string {
	for line := range strings.SplitSeq(text, "\n") {
		if line = strings.TrimSuffix(line, "\r"); strings.TrimSpace(line) != "" {
			return cutRunes(line, titleLength)
		}
	}
	return ""
}

// errOpenItems is the error of a result document whose open items cannot
// be read, which no later reading of it changes.
var errOpenItems = errors.New("reading the open items of its session's result")

// HandleResult makes a defect linked to the item n of each open item the
// result document of an accepted implementer session lists, in the
// document's order, whatever kind the document gives it: what an
// implementation left open is unplanned work for a person to see. An open
// item whose title an item linked to n already has makes none, so that a
// result handled twice makes each item once. A document that lists none
// makes none.
func (s *Service) HandleResult(ctx context.Context, n int64, result json.RawMessage) error {
	if len(result) == 0 {
		return nil
	}
	var doc struct {
		OpenItems []openItem `json:"open_items"`
	}
	if err := json.Unmarshal(result, &doc); err != nil {
		return fmt.Errorf("item %d: %w: %w", n, errOpenItems, err)
	}
	if len(doc.OpenItems) == 0 {
		return nil
	}
	parent, err := s.items.Get(ctx, n)
	if err != nil {
		return err
	}
	titles := map[string]bool{}
	for _, c := range parent.Children {
		child, err := s.items.Get(ctx, c)
		if err != nil {
			return err
		}
		titles[child.Title] = true
	}
	for _, o := range doc.OpenItems {
		text := o.text()
		title := titleLine(text)
		if title == "" || titles[title] {
			continue
		}
		if _, err := s.items.CreateLinked(ctx, n, item.KindDefect, text); err != nil {
			return fmt.Errorf("item %d: creating the item of the open item %q: %w", n, title, err)
		}
		titles[title] = true
	}
	return nil
}
