package events

// Why a starved nudge queue is held (SessionNudgeQueueStarvedPayload.Reason).
const (
	// NudgeQueueHeldTurnRunning: the session's agent is running a turn.
	NudgeQueueHeldTurnRunning = "turn_running"
	// NudgeQueueHeldTurnUnreadable: the look at the session's turn failed.
	NudgeQueueHeldTurnUnreadable = "turn_unreadable"
	// NudgeQueueHeldSendRefused: no turn holds the queue, but the runtime
	// refuses the send, for example into an open dialog.
	NudgeQueueHeldSendRefused = "send_refused"
)

// SessionNudgeQueueStarvedPayload is the typed payload of
// session.nudge_queue_starved events.
type SessionNudgeQueueStarvedPayload struct {
	SessionName      string `json:"session_name" doc:"Runtime name of the session whose queue is held."`
	QueueLength      int    `json:"queue_length" doc:"Queued nudges due for the session."`
	OldestAgeSeconds int64  `json:"oldest_age_seconds" doc:"Seconds since the oldest of them was queued."`
	Reason           string `json:"reason" enum:"turn_running,turn_unreadable,send_refused" doc:"Why the queue is held."`
	Detail           string `json:"detail,omitempty" doc:"The error of the failed look or the refused send."`
}

// IsEventPayload marks SessionNudgeQueueStarvedPayload as an events.Payload variant.
func (SessionNudgeQueueStarvedPayload) IsEventPayload() {}

func init() {
	RegisterPayload(SessionNudgeQueueStarved, SessionNudgeQueueStarvedPayload{})
}
