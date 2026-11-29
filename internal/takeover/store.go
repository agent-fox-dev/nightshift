package takeover

import "github.com/agent-fox-dev/nightshift/internal/store"

func init() {
	store.Register("takeover",
		// Per take-over: its id; the item; the number of the change's
		// current version when it was taken over; how it came, command or
		// decision <id>; when it started, in UnixNano; and when it ended,
		// in UnixNano, with the version then, both NULL while it lasts and
		// the version NULL also when it could not be read at the end. Rows
		// are kept after their end.
		`CREATE TABLE takeovers (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			item INTEGER NOT NULL,
			version INTEGER NOT NULL,
			via TEXT NOT NULL,
			started INTEGER NOT NULL,
			ended INTEGER,
			end_version INTEGER
		)`,
		// An item has at most one take-over that lasts.
		`CREATE UNIQUE INDEX takeovers_lasting ON takeovers (item) WHERE ended IS NULL`,
	)
}
