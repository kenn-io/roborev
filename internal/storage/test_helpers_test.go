package storage

import (
	"time"
	"uuid"
)

// Data Factory Helpers

type TestRepoOpts struct {
	Identity string
}

type TestCommitOpts struct {
	RepoID    int64
	SHA       string
	Author    string
	Subject   string
	Timestamp time.Time
}

type TestJobOpts struct {
	UUID            uuid.UUID
	RepoID          int64
	CommitID        int64
	GitRef          string
	Agent           string
	Status          string
	SourceMachineID uuid.UUID
	EnqueuedAt      time.Time
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

type TestReviewOpts struct {
	UUID               uuid.UUID
	JobUUID            uuid.UUID
	Agent              string
	Prompt             string
	Closed             bool
	CreatedAt          time.Time
	UpdatedAt          time.Time
	UpdatedByMachineID uuid.UUID
}
