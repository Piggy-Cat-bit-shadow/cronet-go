#!/usr/bin/env bash
# Read-only GitHub API proof for native artifact evidence. It records the
# selected run's exact attempt/commit and all jobs from that attempt; the Go
# publisher compares every artifact record and required target job to it.
set -euo pipefail

run_id="${1:?run id}"
output="${2:?output json path}"
repo="${GITHUB_REPOSITORY:?GITHUB_REPOSITORY is required}"
: "${GH_TOKEN:?GH_TOKEN is required}"

run_json="$(mktemp)"
jobs_json="$(mktemp)"
trap 'rm -f "${run_json}" "${jobs_json}"' EXIT
gh api "repos/${repo}/actions/runs/${run_id}" > "${run_json}"
attempt="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1], encoding="utf-8"))["run_attempt"])' "${run_json}")"
gh api "repos/${repo}/actions/runs/${run_id}/attempts/${attempt}/jobs?per_page=100" > "${jobs_json}"
python3 - "${run_json}" "${jobs_json}" "${output}" <<'PY'
import json
import sys

run = json.load(open(sys.argv[1], encoding="utf-8"))
jobs = json.load(open(sys.argv[2], encoding="utf-8"))
selected_run = {key: run.get(key) for key in (
    "id", "run_attempt", "head_sha", "path", "head_branch", "event", "workflow_id",
)}
selected_run["repository"] = {"full_name": (run.get("repository") or {}).get("full_name")}
selected_jobs = {"total_count": jobs.get("total_count"), "jobs": [
    {key: job.get(key) for key in (
        "id", "run_id", "run_attempt", "head_sha", "name", "status", "conclusion",
    )}
    for job in jobs.get("jobs", [])
]}
with open(sys.argv[3], "w", encoding="utf-8") as handle:
    json.dump({"run": selected_run, "jobs": selected_jobs}, handle, indent=2, sort_keys=True)
    handle.write("\n")
PY
