#### Follow a job to its result

Keep the `Enqueued job <id>` ID, even if the wait is interrupted (see Panels
for panel reviews). `roborev job wait --from-skill --job <id>` waits for that
existing job and displays its result; `roborev job show --from-skill --job <id>`
shows all findings once it finishes. Use the explicit `--job` to avoid treating
a numeric ID as a Git ref. A skipped job reports its reason, not a review.

If it is queued or running, check `roborev daemon status` and `roborev job list --from-skill`
for queue and worker state. A wait error does not necessarily mean the job
stopped: reconnect and wait on the same ID. If the job failed, inspect the
reason with `roborev job show --from-skill --job <id>` and report it. For a missing provider,
check installation and availability with `roborev agent check --agent <name>`
and correct the provider setup before retrying. Report a canceled job as
canceled, not as a passing review. To cancel a queued or running job, use
`roborev job cancel --from-skill <id>`; terminal jobs cannot be canceled.

To retry the original review after resolving a failure, select the job in
`roborev tui` and press `r`. Select the synthesis row for a panel; its rerun
creates a new panel run. The TUI does not report its new parent ID. Do not
guess from the job list or launch a duplicate if you cannot establish the exact
successor; ask the user to confirm it from the rerun response (its `job_id`)
or stop. A rerun retries the original job and may resolve settings from current
configuration. To review changed code, request a new review with the appropriate
commit or branch
selection and follow its new job ID.

If submission failed before an ID was issued, report the error; check
`roborev daemon status` or initialize the repository with `roborev init` as
appropriate before submitting again.
