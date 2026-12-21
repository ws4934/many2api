package egress

import "time"

// ConnectionPhase only contains a locally assigned stage and elapsed time.
// The last entry is where a failed request stopped.
type ConnectionPhase struct {
	Stage      string `json:"stage"`
	DurationMS int64  `json:"durationMs"`
}

// ProfileProbe is a point-in-time check. It never changes routing or node health.
type ProfileProbe struct {
	TestedAt   time.Time         `json:"testedAt"`
	LatencyMS  int64             `json:"latencyMs"`
	ExitIP     string            `json:"exitIp,omitempty"`
	Country    string            `json:"country,omitempty"`
	ErrorCode  string            `json:"errorCode,omitempty"`
	HTTPStatus int               `json:"httpStatus,omitempty"`
	Phases     []ConnectionPhase `json:"phases,omitempty"`
}
