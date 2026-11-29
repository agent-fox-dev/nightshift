package plan

// OnSentBack makes fn be called by ReviseWith once the plan decisions of
// the item are closed and before its plan changes, so that a test can run
// what a pass runs in between.
func OnSentBack(s *Service, fn func(n int64)) { s.sentBack = fn }
