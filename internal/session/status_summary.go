package session

// SummaryBucket maps statuses to five summary buckets using the TUI and web's rule.
// Starting, queued and unknown statuses count as idle. CLI and core JSON
// summaries keep queued separate so every session is counted exactly once.
func SummaryBucket(status Status) Status {
	switch status {
	case StatusRunning, StatusWaiting, StatusIdle, StatusStopped, StatusError:
		return status
	default:
		return StatusIdle
	}
}
