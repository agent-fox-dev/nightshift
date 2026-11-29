package note

import "github.com/agent-fox-dev/nightshift/internal/store"

func init() {
	store.Register("note",
		// Per note: its id, from a counter that never gives an id twice,
		// also after a removal; the item; the text as the person gave it;
		// the time it was given, in UnixNano; whom it was handed to,
		// planner or implementer, empty while nobody holds it; the
		// planner session that last completed while it was pending, which
		// carries it once the planner holds no finding of the person as
		// waiting, empty for none; and the session it was delivered to
		// with the time of the delivery in UnixNano, empty and 0 while it
		// is pending.
		`CREATE TABLE notes (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			item INTEGER NOT NULL,
			text TEXT NOT NULL,
			time INTEGER NOT NULL,
			handed_to TEXT NOT NULL DEFAULT '',
			carrier TEXT NOT NULL DEFAULT '',
			delivered_session TEXT NOT NULL DEFAULT '',
			delivered_time INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE INDEX notes_item ON notes (item, id)`,
		// The decisions a note's hand-over was to close and could not,
		// tried again until they are closed: their kind, * for every kind,
		// empty for none, and the newest decision of the item's thread
		// when the note was kept, past which none is closed.
		`ALTER TABLE notes ADD COLUMN closes TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE notes ADD COLUMN closes_through INTEGER NOT NULL DEFAULT 0`,
	)
}
