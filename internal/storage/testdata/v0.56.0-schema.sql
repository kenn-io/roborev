-- Schema created by roborev v0.56.0.
CREATE TABLE repos (
  id INTEGER PRIMARY KEY,
  root_path TEXT UNIQUE NOT NULL,
  name TEXT NOT NULL,
  created_at TEXT NOT NULL DEFAULT (datetime('now'))
, identity TEXT);

CREATE TABLE review_jobs (
  id INTEGER PRIMARY KEY,
  repo_id INTEGER NOT NULL REFERENCES repos(id),
  commit_id INTEGER REFERENCES commits(id),
  git_ref TEXT NOT NULL,
  branch TEXT,
  session_id TEXT,
  agent TEXT NOT NULL DEFAULT 'codex',
  model TEXT,
  requested_model TEXT,
  requested_provider TEXT,
  reasoning TEXT NOT NULL DEFAULT 'thorough',
  status TEXT NOT NULL CHECK(status IN ('queued','running','done','failed','canceled','applied','rebased','skipped')) DEFAULT 'queued',
  enqueued_at TEXT NOT NULL DEFAULT (datetime('now')),
  started_at TEXT,
  finished_at TEXT,
  worker_id TEXT,
  error TEXT,
  prompt TEXT,
  retry_count INTEGER NOT NULL DEFAULT 0,
  diff_content TEXT,
  output_prefix TEXT,
  job_type TEXT NOT NULL DEFAULT 'review',
  review_type TEXT NOT NULL DEFAULT '',
  provider TEXT,
  skip_reason TEXT,
  source TEXT
, agentic INTEGER NOT NULL DEFAULT 0, patch_id TEXT, parent_job_id INTEGER, patch TEXT, token_usage TEXT, worktree_path TEXT DEFAULT '', prompt_prebuilt INTEGER NOT NULL DEFAULT 0, command_line TEXT, min_severity TEXT NOT NULL DEFAULT '', retry_not_before TIMESTAMP, uuid TEXT, source_machine_id TEXT, updated_at TEXT, synced_at TEXT);

CREATE TABLE reviews (
  id INTEGER PRIMARY KEY,
  job_id INTEGER UNIQUE NOT NULL REFERENCES review_jobs(id),
  agent TEXT NOT NULL,
  prompt TEXT NOT NULL,
  output TEXT NOT NULL,
  created_at TEXT NOT NULL DEFAULT (datetime('now')),
  closed INTEGER NOT NULL DEFAULT 0
, verdict_bool INTEGER, uuid TEXT, updated_at TEXT, updated_by_machine_id TEXT, synced_at TEXT);

CREATE TABLE responses (
  id INTEGER PRIMARY KEY,
  commit_id INTEGER REFERENCES commits(id),
  responder TEXT NOT NULL,
  response TEXT NOT NULL,
  created_at TEXT NOT NULL DEFAULT (datetime('now'))
, job_id INTEGER REFERENCES review_jobs(id), uuid TEXT, source_machine_id TEXT, synced_at TEXT);

CREATE TABLE ci_pr_reviews (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  github_repo TEXT NOT NULL,
  pr_number INTEGER NOT NULL,
  head_sha TEXT NOT NULL,
  job_id INTEGER NOT NULL REFERENCES review_jobs(id),
  created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
  UNIQUE(github_repo, pr_number, head_sha)
);

CREATE TABLE ci_pr_batches (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  github_repo TEXT NOT NULL,
  pr_number INTEGER NOT NULL,
  head_sha TEXT NOT NULL,
  total_jobs INTEGER NOT NULL,
  completed_jobs INTEGER NOT NULL DEFAULT 0,
  failed_jobs INTEGER NOT NULL DEFAULT 0,
  synthesized INTEGER NOT NULL DEFAULT 0,
  claimed_at TIMESTAMP,
  created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
  updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
  UNIQUE(github_repo, pr_number, head_sha)
);

CREATE TABLE ci_pr_batch_jobs (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  batch_id INTEGER NOT NULL REFERENCES ci_pr_batches(id),
  job_id INTEGER NOT NULL REFERENCES review_jobs(id),
  created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE sync_state (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL
		);

CREATE TABLE commits (
				id INTEGER PRIMARY KEY,
				repo_id INTEGER NOT NULL REFERENCES repos(id),
				sha TEXT NOT NULL,
				author TEXT NOT NULL,
				subject TEXT NOT NULL,
				timestamp TEXT NOT NULL,
				created_at TEXT NOT NULL DEFAULT (datetime('now')),
				UNIQUE(repo_id, sha)
			);

CREATE INDEX idx_review_jobs_status ON review_jobs(status);

CREATE INDEX idx_review_jobs_repo ON review_jobs(repo_id);

CREATE INDEX idx_review_jobs_git_ref ON review_jobs(git_ref);

CREATE INDEX idx_ci_pr_batch_jobs_batch ON ci_pr_batch_jobs(batch_id);

CREATE INDEX idx_ci_pr_batch_jobs_job ON ci_pr_batch_jobs(job_id);

CREATE INDEX idx_review_jobs_branch ON review_jobs(branch);

CREATE INDEX idx_responses_job_id ON responses(job_id);

CREATE INDEX idx_review_jobs_patch_id ON review_jobs(patch_id);

CREATE INDEX idx_reviews_closed ON reviews(closed);

CREATE INDEX idx_reviews_verdict_bool ON reviews(verdict_bool);

CREATE UNIQUE INDEX idx_review_jobs_uuid ON review_jobs(uuid);

CREATE UNIQUE INDEX idx_reviews_uuid ON reviews(uuid);

CREATE UNIQUE INDEX idx_responses_uuid ON responses(uuid);

CREATE INDEX idx_responses_sync ON responses(source_machine_id, synced_at);

CREATE INDEX idx_repos_identity ON repos(identity) WHERE identity IS NOT NULL;

CREATE INDEX idx_commits_sha ON commits(sha);

CREATE UNIQUE INDEX idx_review_jobs_auto_design_dedup
		ON review_jobs(repo_id, commit_id, review_type)
		WHERE source = 'auto_design'
	;

CREATE UNIQUE INDEX idx_review_jobs_auto_design_dedup_ref
			ON review_jobs(repo_id, git_ref, review_type)
			WHERE source = 'auto_design'
		;

CREATE UNIQUE INDEX idx_ci_pr_batch_jobs_uniq
		ON ci_pr_batch_jobs(batch_id, job_id);

