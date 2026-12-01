-- SQLite schema created by roborev v0.71.0, with no user data.
CREATE TABLE agent_hook_snoozes (
  repo_id INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
  worktree_path TEXT NOT NULL,
  branch TEXT NOT NULL,
  snoozed_until TEXT NOT NULL,
  updated_at TEXT NOT NULL DEFAULT (datetime('now')),
  PRIMARY KEY (repo_id, worktree_path, branch)
);
CREATE TABLE ci_pr_panels (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  github_repo TEXT NOT NULL,
  pr_number INTEGER NOT NULL,
  head_sha TEXT NOT NULL,
  panel_run_uuid TEXT NOT NULL,
  synthesis_job_id INTEGER,
  created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
  posting_claimed_at TIMESTAMP,
  posted_at TIMESTAMP,
  retired_at TIMESTAMP,
  outcome TEXT,
  first_attempt_at TEXT,
  attempt_count INTEGER,
  synthesis_agent TEXT,
  synthesis_model TEXT,
  allow_stale_post INTEGER NOT NULL DEFAULT 0,
  UNIQUE(github_repo, pr_number, head_sha)
);
CREATE TABLE ci_pr_review_attempts (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  github_repo TEXT NOT NULL,
  pr_number INTEGER NOT NULL,
  head_sha TEXT NOT NULL,
  attempt INTEGER NOT NULL DEFAULT 1,
  first_attempt_at TEXT NOT NULL,
  next_attempt_at TEXT,
  last_error_class TEXT NOT NULL DEFAULT '',
  consecutive_genuine_attempts INTEGER NOT NULL DEFAULT 0,
  last_error_excerpt TEXT NOT NULL DEFAULT '',
  last_panel_run_uuid TEXT NOT NULL DEFAULT '',
  state TEXT NOT NULL DEFAULT 'pending',
  updated_at TEXT NOT NULL,
  UNIQUE(github_repo, pr_number, head_sha)
);
CREATE TABLE ci_pr_reviews (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  github_repo TEXT NOT NULL,
  pr_number INTEGER NOT NULL,
  head_sha TEXT NOT NULL,
  job_id INTEGER NOT NULL REFERENCES review_jobs(id),
  created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
  UNIQUE(github_repo, pr_number, head_sha)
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
CREATE TABLE daemon_state (
  key TEXT PRIMARY KEY,
  value TEXT NOT NULL,
  updated_at TEXT NOT NULL DEFAULT (datetime('now'))
);
CREATE TABLE experiment_assignments (
  review_unit_kind TEXT NOT NULL,
  review_unit_uuid TEXT NOT NULL,
  experiment_id TEXT NOT NULL REFERENCES experiment_definitions(experiment_id),
  arm TEXT NOT NULL,
  subject_hash TEXT NOT NULL,
  effective_config_hash TEXT NOT NULL,
  effective_config_json TEXT NOT NULL,
  assigned_at TEXT NOT NULL,
  source_machine_id TEXT NOT NULL,
  synced_at TEXT,
  PRIMARY KEY (review_unit_kind, review_unit_uuid, experiment_id)
);
CREATE TABLE experiment_definitions (
  experiment_id TEXT PRIMARY KEY,
  definition_hash TEXT NOT NULL,
  definition_json TEXT NOT NULL,
  first_seen_at TEXT NOT NULL,
  source_machine_id TEXT NOT NULL,
  synced_at TEXT
);
CREATE TABLE legacy_reviews (
 archive_id INTEGER PRIMARY KEY,
 id INTEGER, job_id INTEGER NOT NULL, agent TEXT NOT NULL, prompt TEXT NOT NULL,
 output TEXT NOT NULL, created_at TEXT NOT NULL, closed INTEGER NOT NULL,
 reviewed_file_count INTEGER, excluded_file_count INTEGER, verdict_bool INTEGER,
 structured_output TEXT, uuid TEXT UNIQUE, updated_by_machine_id TEXT,
 updated_at TEXT, synced_at TEXT, migration_error TEXT NOT NULL, resolved_at TEXT
 );
CREATE TABLE release_notes_cache (
  id INTEGER PRIMARY KEY CHECK (id = 1),
  etag TEXT NOT NULL DEFAULT '',
  releases_json TEXT NOT NULL,
  fetched_at TEXT NOT NULL
);
CREATE TABLE repos (
  id INTEGER PRIMARY KEY,
  root_path TEXT UNIQUE NOT NULL,
  name TEXT NOT NULL,
  created_at TEXT NOT NULL DEFAULT (datetime('now'))
, identity TEXT);
CREATE TABLE rerun_requests (
  request_id TEXT PRIMARY KEY,
  source_job_id INTEGER NOT NULL,
  result_job_id INTEGER NOT NULL,
  panel_run_uuid TEXT,
  created_at TEXT NOT NULL DEFAULT (datetime('now'))
);
CREATE TABLE responses (
  id INTEGER PRIMARY KEY,
  commit_id INTEGER REFERENCES commits(id),
  responder TEXT NOT NULL,
  response TEXT NOT NULL,
  source TEXT NOT NULL DEFAULT 'local',
  created_at TEXT NOT NULL DEFAULT (datetime('now'))
, job_id INTEGER REFERENCES review_jobs(id), uuid TEXT, source_machine_id TEXT, synced_at TEXT);
CREATE TABLE review_job_session_history (
		source_machine_id TEXT NOT NULL,
		session_id TEXT NOT NULL,
		job_uuid TEXT NOT NULL,
		started_at TEXT NOT NULL,
		created_at TEXT NOT NULL DEFAULT (datetime('now')),
		PRIMARY KEY (source_machine_id, session_id, job_uuid, started_at)
	);
CREATE TABLE "review_jobs" (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  repo_id INTEGER NOT NULL REFERENCES repos(id),
  commit_id INTEGER REFERENCES commits(id),
  git_ref TEXT NOT NULL,
  branch TEXT,
  ci_base_branch TEXT,
  session_id TEXT,
  session_resumed INTEGER NOT NULL DEFAULT 0,
  resume_source_job_uuid TEXT,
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
  dirty_files TEXT,
  output_prefix TEXT,
  job_type TEXT NOT NULL DEFAULT 'review',
  review_type TEXT NOT NULL DEFAULT '',
  provider TEXT,
  skip_reason TEXT,
  source TEXT,
  backup_agent TEXT NOT NULL DEFAULT '',
  backup_model TEXT NOT NULL DEFAULT ''
, agentic INTEGER NOT NULL DEFAULT 0, patch_id TEXT, parent_job_id INTEGER, patch TEXT, token_usage TEXT, worktree_path TEXT DEFAULT '', prompt_prebuilt INTEGER NOT NULL DEFAULT 0, command_line TEXT, agent_invoked INTEGER NOT NULL DEFAULT 0, min_severity TEXT NOT NULL DEFAULT '', retry_not_before TIMESTAMP, budget_routing_locked INTEGER NOT NULL DEFAULT 0, budget_original_agent TEXT NOT NULL DEFAULT '', budget_original_backup_agent TEXT NOT NULL DEFAULT '', budget_original_backup_model TEXT NOT NULL DEFAULT '', panel_run_uuid TEXT, panel_role TEXT, panel_name TEXT, panel_member_name TEXT, panel_member_index INTEGER, panel_member_config_json TEXT, claim_blocked INTEGER NOT NULL DEFAULT 0, non_voting INTEGER NOT NULL DEFAULT 0, uuid TEXT, source_machine_id TEXT, updated_at TEXT, synced_at TEXT, analysis_type TEXT, analysis_files TEXT, analysis_commit_sha TEXT);
CREATE TABLE reviews (
  id INTEGER PRIMARY KEY,
  job_id INTEGER UNIQUE NOT NULL REFERENCES review_jobs(id),
  agent TEXT NOT NULL,
  prompt TEXT NOT NULL,
  output TEXT NOT NULL,
  created_at TEXT NOT NULL DEFAULT (datetime('now')),
  closed INTEGER NOT NULL DEFAULT 0,
  reviewed_file_count INTEGER,
  excluded_file_count INTEGER
, verdict_bool INTEGER, structured_output TEXT, uuid TEXT, updated_at TEXT, updated_by_machine_id TEXT, synced_at TEXT);
CREATE TABLE sync_state (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL
		);
CREATE INDEX idx_commits_sha ON commits(sha);
CREATE INDEX idx_experiment_assignments_subject
		  ON experiment_assignments(experiment_id, subject_hash)
	;
CREATE INDEX idx_legacy_reviews_unresolved_job ON legacy_reviews(job_id) WHERE resolved_at IS NULL;
CREATE INDEX idx_repos_identity ON repos(identity) WHERE identity IS NOT NULL;
CREATE INDEX idx_responses_commit_id ON responses(commit_id);
CREATE INDEX idx_responses_job_id ON responses(job_id);
CREATE INDEX idx_responses_sync ON responses(source_machine_id, synced_at);
CREATE UNIQUE INDEX idx_responses_uuid ON responses(uuid);
CREATE UNIQUE INDEX idx_review_jobs_auto_design_dedup
		ON review_jobs(repo_id, commit_id, review_type)
		WHERE source = 'auto_design'
	;
CREATE UNIQUE INDEX idx_review_jobs_auto_design_dedup_ref
			ON review_jobs(repo_id, git_ref, review_type)
			WHERE source = 'auto_design'
		;
CREATE INDEX idx_review_jobs_branch ON review_jobs(branch);
CREATE INDEX idx_review_jobs_enqueued_position
		ON review_jobs (datetime(CASE WHEN enqueued_at GLOB '*[+-][0-9][0-9]:[0-9][0-9]' OR enqueued_at LIKE '%Z' THEN enqueued_at ELSE enqueued_at || 'Z' END) DESC, id DESC);
CREATE INDEX idx_review_jobs_git_ref ON review_jobs(git_ref);
CREATE INDEX idx_review_jobs_panel ON review_jobs(panel_run_uuid, panel_role, panel_member_index);
CREATE INDEX idx_review_jobs_patch_id ON review_jobs(patch_id);
CREATE INDEX idx_review_jobs_repo ON review_jobs(repo_id);
CREATE INDEX idx_review_jobs_started_session
		ON review_jobs(session_id)
		WHERE started_at IS NOT NULL AND session_id IS NOT NULL AND session_id != '';
CREATE INDEX idx_review_jobs_status ON review_jobs(status);
CREATE INDEX idx_review_jobs_synth_blocked
		ON review_jobs(panel_run_uuid)
		WHERE panel_role = 'synthesis' AND claim_blocked = 1;
CREATE UNIQUE INDEX idx_review_jobs_uuid ON review_jobs(uuid);
CREATE INDEX idx_reviews_closed ON reviews(closed);
CREATE UNIQUE INDEX idx_reviews_uuid ON reviews(uuid);
CREATE INDEX idx_reviews_verdict_bool ON reviews(verdict_bool);
