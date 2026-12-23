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
workflow_json="$(mktemp)"
trap 'rm -f "${run_json}" "${jobs_json}" "${workflow_json}"' EXIT
gh api "repos/${repo}/actions/runs/${run_id}" > "${run_json}"
attempt="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1], encoding="utf-8"))["run_attempt"])' "${run_json}")"
workflow_file="$(python3 -c 'import json,os,sys; print(os.path.basename(json.load(open(sys.argv[1], encoding="utf-8"))["path"]))' "${run_json}")"
gh api "repos/${repo}/actions/workflows/${workflow_file}" > "${workflow_json}"
gh api --paginate --slurp "repos/${repo}/actions/runs/${run_id}/attempts/${attempt}/jobs?per_page=100" > "${jobs_json}"
python3 - "${run_json}" "${jobs_json}" "${workflow_json}" "${output}" <<'PY'
import json
import sys

run = json.load(open(sys.argv[1], encoding="utf-8"))
job_pages = json.load(open(sys.argv[2], encoding="utf-8"))
workflow = json.load(open(sys.argv[3], encoding="utf-8"))
if isinstance(job_pages, dict):
    job_pages = [job_pages]
total_count = job_pages[0].get("total_count") if job_pages else 0
jobs = []
for page in job_pages:
    if page.get("total_count") != total_count:
        raise SystemExit("jobs pages disagree on total_count")
    jobs.extend(page.get("jobs", []))
selected_run = {key: run.get(key) for key in (
    "id", "run_attempt", "head_sha", "path", "head_branch", "event", "workflow_id", "status", "conclusion",
)}
selected_run["repository"] = {"full_name": (run.get("repository") or {}).get("full_name")}
selected_workflow = {key: workflow.get(key) for key in ("id", "path", "name", "state")}
selected_jobs = {"total_count": total_count, "jobs": []}
for job in jobs:
    selected = {key: job.get(key) for key in (
        "id", "run_id", "run_attempt", "head_sha", "name", "status", "conclusion",
    )}
    selected["steps"] = [{key: step.get(key) for key in ("name", "status", "conclusion")} for step in job.get("steps", [])]
    selected_jobs["jobs"].append(selected)
with open(sys.argv[4], "w", encoding="utf-8") as handle:
    json.dump({"run": selected_run, "workflow": selected_workflow, "jobs": selected_jobs}, handle, indent=2, sort_keys=True)
    handle.write("\n")
PY
