package inbox

import (
	"context"
	"slices"
)

// Kind is a kind of decision: its name and the options a decision of the
// kind offers.
type Kind struct {
	Name    string
	Options []Option
	// Detached is a kind whose decision holds nothing of the item whose
	// thread it is opened in: OpenDecisions, which the item's waiting and
	// what closes an item's decisions read, and NotCarriedOut, which the
	// scheduler holds an item on, leave it out, while the person's lists
	// show it as any other.
	Detached bool
}

// Option is one answer a decision offers: its key, what choosing it does,
// and whether the answer has to carry a comment.
type Option struct {
	Key             string
	Does            string
	CommentRequired bool
}

// Handler carries out the answer of a decision; d.Answer holds it. It is
// called outside any store transaction, and may be called twice for one
// answer (after a restart, or when the mark of its first call was lost),
// so it has to allow for that.
type Handler func(ctx context.Context, d Decision) error

// handlerKey is the kind and the option a handler is registered for.
type handlerKey struct{ kind, option string }

// RegisterKind declares a kind of decision with its options. A kind
// already declared, an empty name, no option, an option with an empty key
// or two options with one key is ErrInvalid, and declares nothing.
// Packages declare their kinds while the daemon wires them, before the API
// serves.
func (i *Inbox) RegisterKind(k Kind) error {
	if k.Name == "" {
		return invalid("a decision kind needs a name")
	}
	if len(k.Options) == 0 {
		return invalid("decision kind %s declares no option", k.Name)
	}
	for n, o := range k.Options {
		if o.Key == "" {
			return invalid("decision kind %s declares an option without a key", k.Name)
		}
		if slices.ContainsFunc(k.Options[:n], func(p Option) bool { return p.Key == o.Key }) {
			return invalid("decision kind %s declares the option %s twice", k.Name, o.Key)
		}
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if _, ok := i.kinds[k.Name]; ok {
		return invalid("decision kind %s is already declared", k.Name)
	}
	i.kinds[k.Name] = Kind{Name: k.Name, Options: slices.Clone(k.Options), Detached: k.Detached}
	return nil
}

// AddOption adds o to the options of the declared kind, for the decisions
// opened from now on; those opened before keep theirs. A kind not
// declared, an empty key or a key the kind has is ErrInvalid.
func (i *Inbox) AddOption(kind string, o Option) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	k, ok := i.kinds[kind]
	switch {
	case !ok:
		return invalid("decision kind %s is not declared", kind)
	case o.Key == "":
		return invalid("decision kind %s: an option needs a key", kind)
	case slices.ContainsFunc(k.Options, func(p Option) bool { return p.Key == o.Key }):
		return invalid("decision kind %s already has the option %s", kind, o.Key)
	}
	k.Options = append(slices.Clone(k.Options), o)
	i.kinds[kind] = k
	return nil
}

// OnAnswer makes fn the handler of the answers that choose option in a
// decision of kind, replacing the one registered before. An answer whose
// option has no handler is carried out by being stored.
func (i *Inbox) OnAnswer(kind, option string, fn Handler) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.handlers[handlerKey{kind, option}] = fn
}

// Kind returns the declared kind name with its options as they are now.
func (i *Inbox) Kind(name string) (Kind, bool) {
	i.mu.RLock()
	defer i.mu.RUnlock()
	k, ok := i.kinds[name]
	if !ok {
		return Kind{}, false
	}
	return Kind{Name: k.Name, Options: slices.Clone(k.Options), Detached: k.Detached}, true
}

// detached is the names of the declared kinds that are detached.
func (i *Inbox) detached() []string {
	i.mu.RLock()
	defer i.mu.RUnlock()
	var out []string
	for name, k := range i.kinds {
		if k.Detached {
			out = append(out, name)
		}
	}
	return out
}

// handler is the handler of option in a decision of kind, nil when none
// is registered.
func (i *Inbox) handler(kind, option string) Handler {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.handlers[handlerKey{kind, option}]
}
