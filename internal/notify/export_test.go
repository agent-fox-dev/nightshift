package notify

// OnStart makes n call f with the process id of each command it starts.
func OnStart(n *Notifier, f func(pid int)) { n.started = f }
