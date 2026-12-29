# Antigravity quickstart files

This folder holds the manifests from the [Antigravity quickstart](../../docs/quickstart.md). The Workspace has a failing test. The Gateway adds the Gemini API key outside the sandbox. One Task runs the agent, and the probe Task shows what a sandbox can see.

Run the steps on the quickstart page, or give this folder to a coding agent. `AGENTS.md` tells the agent how to run the steps and what to report.

AX does not record how a task's command ended, so the tasks write their results to files in `/workspace/.ax`. Both tasks set `spec.remoteAccess.enabled: true`, for local development only, so you can read those files with `ax ssh`.

## If a step fails

- `egress denied` with HTTP 403 from the Gemini API: the Secret is missing, unlabeled, or in another namespace. Create it as step 2 of the quickstart shows.
- `ax ssh` refuses to connect: the task does not set `spec.remoteAccess.enabled: true`. Keep it in both task files, then create the task again.
- No `/workspace/.ax/result` after a few minutes: the agent or the tests did not finish, or the task crashed. Check these:

  ```bash
  ax ssh fix-test -- cat /tmp/agent.log
  ax ssh fix-test -- cat /workspace/.ax/output
  ax describe task fix-test
  ```

For problems with the install itself, see [Installation](../../docs/installation.md).
