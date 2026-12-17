package account

import "time"

// MemoryState stores observations only, never a user's memories.
type MemoryState struct {
	Revision       uint64     `json:"-"`
	Enabled        *bool      `json:"enabled,omitempty"`
	CheckedAt      *time.Time `json:"checkedAt,omitempty"`
	ClearStatus    string     `json:"clearStatus,omitempty"`
	ClearAttemptAt *time.Time `json:"clearAttemptAt,omitempty"`
	ClearedAt      *time.Time `json:"clearedAt,omitempty"`
}

type MemoryAction string

const (
	MemoryCheck   MemoryAction = "check"
	MemoryEnable  MemoryAction = "enable"
	MemoryDisable MemoryAction = "disable"
	MemoryClear   MemoryAction = "clear"
)
