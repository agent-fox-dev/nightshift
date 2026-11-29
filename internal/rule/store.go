package rule

import "github.com/agent-fox-dev/nightshift/internal/store"

func init() {
	store.Register("rule",
		// One row per rule, by the id of the decision whose answer it
		// records: the decision's kind, its thread's workspace and the
		// thread, its question and its answer; where the rule is written
		// (empty until chosen); its state; its fork (empty until created);
		// how many of the fork's branches it gave up; the number of its
		// change and the version it was proposed at, 0 while it has none;
		// the reasons of its sessions that failed in a row, as a JSON
		// array; whether the branch of a completed session awaits its
		// check; the file and the text it was proposed with; the rule
		// decision opened for it, 0 for none; the commit its change landed
		// as; whether that was handed to the health command and the push;
		// and when it was stored, in UnixNano.
		`CREATE TABLE rules (
			decision INTEGER PRIMARY KEY,
			kind TEXT NOT NULL,
			workspace TEXT NOT NULL,
			thread INTEGER NOT NULL,
			question TEXT NOT NULL,
			answer TEXT NOT NULL,
			comment TEXT NOT NULL DEFAULT '',
			target TEXT NOT NULL DEFAULT '' CHECK (target IN ('', 'adr', 'steering', 'decisions')),
			state TEXT NOT NULL CHECK (state IN ('writing', 'proposed', 'approved', 'landed', 'published', 'discarded', 'failed')),
			fork TEXT NOT NULL DEFAULT '',
			discarded INTEGER NOT NULL DEFAULT 0,
			change_number INTEGER NOT NULL DEFAULT 0,
			change_version INTEGER NOT NULL DEFAULT 0,
			failures TEXT NOT NULL DEFAULT '[]',
			checking INTEGER NOT NULL DEFAULT 0,
			file TEXT NOT NULL DEFAULT '',
			text TEXT NOT NULL DEFAULT '',
			rule_decision INTEGER NOT NULL DEFAULT 0,
			landed_sha TEXT NOT NULL DEFAULT '',
			handed_over INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL
		)`,
		// The comment of the person's last revise, which the rule's next
		// session is given; the version of the change the three checks
		// were reported on, 0 for none; and the text of the entry
		// rule_failed of a land the hub refused, stored before the change
		// is abandoned, empty for none.
		`ALTER TABLE rules ADD COLUMN revision TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE rules ADD COLUMN reported_version INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE rules ADD COLUMN refusal TEXT NOT NULL DEFAULT ''`,
	)
}
