package account

import "time"

type MuseOutcome string

const (
	MuseProduct       MuseOutcome = "PRODUCT"
	MuseCheckpoint    MuseOutcome = "AGE_CHECKPOINT"
	MuseWaitlist      MuseOutcome = "WAITLIST"
	MuseFail          MuseOutcome = "FAIL"
	MuseOutcomeWindow             = 30
)

// No credentials, emails or user identifiers belong in site-wide statistics.
// The task key is used for deduplication only and is never returned by the API.
type MuseRegistrationSample struct {
	TaskID     string
	GroupID    string
	GroupName  string
	Outcome    MuseOutcome
	FinishedAt time.Time
}

// MuseRegistrationRecord is private to one admin. The timeline contains
// only local event codes and times, never provider messages or credentials.
type MuseRegistrationRecord struct {
	ID              string
	AdminID         uint64
	Batch           bool
	GroupName       string
	EncryptedEmail  string
	EncryptedTarget string
	Status          string
	Result          string
	AccountID       uint64
	LastStep        string
	ErrorCode       string
	CreatedAt       time.Time
	UpdatedAt       time.Time
	ExpiresAt       time.Time
	FinishedAt      *time.Time
	Timeline        string
}

type MuseRecordEvent struct {
	Step string    `json:"step"`
	At   time.Time `json:"at"`
}

type MuseRecordUpdate struct {
	Event           MuseRecordEvent
	Result          string
	AccountID       uint64
	EncryptedTarget string
	ErrorCode       string
	ExpiresAt       time.Time
	Finish          bool
}
