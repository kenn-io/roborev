package pgsync

import (
	"crypto/rand"
	"time"
	"uuid"
)

type TestRepoOpts struct {
	Identity string
}

func (opts *TestRepoOpts) applyDefaults() {
	if opts.Identity == "" {
		opts.Identity = "https://github.com/test/repo-" + rand.Text() + ".git"
	}
}

type TestCommitOpts struct {
	RepoID    int64
	SHA       string
	Author    string
	Subject   string
	Timestamp time.Time
}

func (opts *TestCommitOpts) applyDefaults() {
	if opts.SHA == "" {
		opts.SHA = rand.Text()
	}
	if opts.Author == "" {
		opts.Author = "Test Author"
	}
	if opts.Subject == "" {
		opts.Subject = "Test Subject"
	}
	if opts.Timestamp.IsZero() {
		opts.Timestamp = time.Now()
	}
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

func (opts *TestJobOpts) applyDefaults() {
	if opts.UUID == uuid.Nil() {
		opts.UUID = uuid.New()
	}
	if opts.GitRef == "" {
		opts.GitRef = "HEAD"
	}
	if opts.Agent == "" {
		opts.Agent = "test"
	}
	if opts.Status == "" {
		opts.Status = "done"
	}
	if opts.SourceMachineID == uuid.Nil() {
		opts.SourceMachineID = uuid.New()
	}

	now := time.Now()
	if opts.EnqueuedAt.IsZero() {
		opts.EnqueuedAt = now
	}
	if opts.CreatedAt.IsZero() {
		opts.CreatedAt = now
	}
	if opts.UpdatedAt.IsZero() {
		opts.UpdatedAt = now
	}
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

func (opts *TestReviewOpts) applyDefaults() {
	if opts.UUID == uuid.Nil() {
		opts.UUID = uuid.New()
	}
	if opts.Agent == "" {
		opts.Agent = "test"
	}
	now := time.Now()
	if opts.CreatedAt.IsZero() {
		opts.CreatedAt = now
	}
	if opts.UpdatedAt.IsZero() {
		opts.UpdatedAt = now
	}
	if opts.UpdatedByMachineID == uuid.Nil() {
		opts.UpdatedByMachineID = uuid.New()
	}
}
