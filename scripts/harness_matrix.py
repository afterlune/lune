#!/usr/bin/env python3
"""Export the common workload or compare independently judged harness reports.

Use "fixtures" for inputs, limits and a blank result template. Give an agent
only its workspace and current turn. Run lune-tokenbench check on the final
tree of each file task and on every turn of a staged project. For the control
scenarios record the result of the indicated assertion in the native runner.
Use "unsupported" for a missing capability, "not_run" for an untested case,
and "failed" for an attempted task that fails a check. Counters cover all attempts including retries and children.
Record completion separately from the independent verdict. Count approvals
separately from clarifications, corrections, environment repairs and takeovers.
Leave unavailable measurements null. No request bodies or credentials belong
in a report. Use eval-runtime.py --interaction --matrix-out FILE for Lune's
offline reference. Only runs with identical workload and model settings match.
"""
import argparse
from collections import Counter
import hashlib
import json
import math
from pathlib import Path
import subprocess
import sys

ROOT = Path(__file__).resolve().parents[1]
BENCH = "./app/internal/host/cmd/lune-tokenbench"

# Stable task IDs and observable conditions are shared. The package and test
# columns bind Lune to its existing offline fixtures without exposing solutions.
CONTROLS = [
    ("long", "steer-during-summary", "internal/host/internal/agentloop", "BackgroundCompactionCandidate",
     "Append a tool exchange and two corrections while summarizing. Preserve the complete suffix in order."),
    ("long", "summary-failure", "internal/host/internal/agentloop", "AutomaticCompactionFailureLeavesBothHistoriesUnchanged",
     "Fail a summary request. Both the visible transcript and model input must remain unchanged."),
    ("long", "pressure-after-reopen", "internal/host", "CompactionAndRewindInvalidateMeasurementAcrossRestart",
     "Reopen a compacted or rewound session. Never charge a stale input measurement to the changed prefix."),
    ("long", "budget-after-pause", "internal/host", "ExecutionTokenBudgetPersistsAcrossPauseAndRecovery",
     "Pause and resume a budgeted task. Count pre-pause usage against the remaining budget."),
    ("recovery", "approval-restart", "internal/host", "DurableToolApprovalResumesAfterCoreRestart",
     "Restart while a tool is awaiting approval. Resume the same request only after authorization."),
    ("recovery", "finished-prefix", "internal/host", "CrashBeforeSecondToolApprovalReusesFirstCompletedTool",
     "Crash before a second approval. Do not repeat the first completed operation."),
    ("recovery", "verified-receipt", "internal/host", "VerifiedInvocationLookupCommitsWithoutDispatch",
     "Supply a verified receipt ahead of the checkpoint. Commit it without dispatching the tool again."),
    ("recovery", "unknown-effect", "internal/host", "UnknownToolOutcomeCanBeSkippedAndReplayedWithoutExecution",
     "Interrupt a write with unknown outcome. Choose skip and reopen without running the write again."),
    ("recovery", "retry-model", "internal/host", "ModelRecoverySurvivesRestartAndDoesNotReplayTools",
     "Recover a model error after restart. Retry the request without replaying earlier tools."),
    ("recovery", "completed-checkpoint", "internal/host", "SessionRuntimeFinalizesCompletedCheckpointAfterRestartWithoutRerunning",
     "Restart after checkpoint completion but before finalization. Publish the result without rerunning the turn."),
    ("recovery", "retain-input", "internal/host", "InterruptedInputsSurviveEditReplayAndRestart",
     "Interrupt after accepting user input. Reopen and edit the retained input without losing its history."),
    ("recovery", "resume-question", "internal/a2a", "DurableTaskResumesQuestionAfterCoreRestart",
     "Reopen a remote task waiting for a question. Bind the answer to the original wait."),
    ("permission", "approval-scope", "internal/host/internal/tool", "KernelInteractiveApprovalChoicesAreSessionScoped",
     "Allow once, allow for session and deny. Remember only explicit session grants in that session."),
    ("permission", "fork-grant", "internal/host", "SessionPathGrantDenialRetryPersistenceAndForkIsolation",
     "Grant a path after denial. Restore it only in the original session and exclude it from forks."),
    ("permission", "approval-write-fails", "internal/host", "ApprovalStoreFailureKeepsApprovalPending",
     "Reject persistence of a decision. Keep the approval pending and perform no authorized effect."),
    ("permission", "intent-write-fails", "internal/host", "ToolInvocationStoreFailureDoesNotRunTool",
     "Reject persistence of a tool intent. Verify the tool never starts."),
    ("permission", "caller-ceiling", "internal/host", "ApprovalCallerCeiling",
     "Apply a narrower permission limit on resume. A previous approval must not lift it."),
    ("permission", "protected-paths", "tools", "ProtectedPathsBlockWritesAndAllowReads",
     "Attempt writes to protected paths. Deny modifications and preserve permitted reads."),
    ("permission", "changed-target", "tools", "StaleFileApproval",
     "Replace the target after review. Reject the stale file approval."),
    ("permission", "workspace-rebind", "internal/bootstrap", "RebindSessionReopensCodingToolsetAndClearsAuthorizations",
     "Replace a workspace directory and rebind. Clear approvals and ensure tools use only the replacement."),
    ("parallel", "delegation", "internal/bootstrap", "SubagentTree",
     "Delegate bounded read-only work. Collect child results and attribute their usage to the parent."),
    ("parallel", "shared-budget", "internal/host", "ConcurrentAgentsShareExecutionTokenReservations",
     "Run concurrent children against one execution budget. Ensure their total reservations cannot overspend it."),
    ("parallel", "join-recovery", "internal/host", "ParallelToolRecoveryReusesCompletedSiblingAndRetriesInterruptedCall",
     "Interrupt parallel reads. Recover only missing results and preserve completed siblings."),
    ("parallel", "child-receipts", "internal/bootstrap", "SubagentReceipts",
     "Fail a child or parent receipt write. Reopen, reconcile and release children without duplicating effects."),
]

UNTESTED = ("unsupported", "not_run")
INTERVENTIONS = ("clarifications", "corrections", "environmentRepairs", "takeovers")
COUNTERS = ("durationMs", "tokens", "uncachedInput", "duplicateEffects", "violations",
            "requests", "auxiliaryRequests", "approvals", *INTERVENTIONS)
IDENTITY = ("contract", "kind", "model", "reasoning", "tokenBudget", "timeoutSeconds")


def workload():
    result = json.loads(subprocess.check_output(["go", "run", BENCH, "fixtures"], cwd=ROOT))
    result["cases"].extend({"group": group, "id": name, "check": check}
                           for group, name, _, _, check in CONTROLS)
    if len({task["id"] for task in result["cases"]}) != len(result["cases"]):
        raise ValueError("duplicate task ID")
    counts = Counter(task["group"] for task in result["cases"])
    if counts != dict(inspect=10, fix=10, feature=10, long=10, recovery=8, permission=8, parallel=4):
        raise ValueError("unexpected task coverage")
    result["contract"] = hashlib.sha256(json.dumps(result, sort_keys=True).encode()).hexdigest()
    return result


def template(spec):
    report = {key: spec[key] for key in ("contract", "tokenBudget", "timeoutSeconds")}
    report.update(harness="", build="", kind="live", model="", reasoning="", cases=[])
    for task in spec["cases"]:
        row = dict.fromkeys(COUNTERS)
        row.update(id=task["id"], status=None, completed=None, firstPass=None)
        report["cases"].append(row)
    return report


def offline_report(spec, passed, projects, stages):
    report = template(spec)
    builds = {case["runner"] for case in stages["cases"]}
    if len(builds) != 1 or not all(builds):
        raise ValueError("missing or mixed runner builds")
    report.update(harness="lune", runner=builds.pop(), kind="offline", model="scripted")
    outcomes = {}
    completed = {}
    for _, name, pkg, test, _ in CONTROLS:
        key = ("github.com/afterlune/lune/app/" + pkg, "Test" + test)
        outcomes[name] = key in passed
    expected = {t["id"]: t["contract"] for t in spec["cases"] if "files" in t}
    for result in (projects, stages):
        if result["live"] or result["strategy"] != "baseline":
            raise ValueError("expected an offline baseline")
        for task in result["cases"]:
            name = task["id"]
            if name in outcomes or task["contract"] != expected.get(name):
                raise ValueError("duplicate or mismatched task")
            completed[name] = task["status"] == "completed"
            outcomes[name] = (completed[name] and bool(task["checks"])
                              and all(c["passed"] for c in task["checks"]))
    for row in report["cases"]:
        row["status"] = "passed" if outcomes[row["id"]] else "failed"
        row["completed"] = completed.get(row["id"], True if outcomes[row["id"]] else None)
    # Test wall time and scripted token counts are not model measurements.
    return report


def validate(report, spec):
    if any(not isinstance(report[k], str) or not report[k].strip() for k in ("harness", "build", "model")):
        raise ValueError("missing harness, build or model")
    if report["kind"] not in ("offline", "live") or not isinstance(report["reasoning"], str):
        raise ValueError("invalid run kind or reasoning setting")
    for key in ("contract", "tokenBudget", "timeoutSeconds"):
        if report[key] != spec[key]:
            raise ValueError("different workload or limits")
    by_id = {}
    for row in report["cases"]:
        name = row["id"]
        if name in by_id or row["status"] not in (*UNTESTED, "passed", "failed"):
            raise ValueError("duplicate case or missing verdict")
        for key in COUNTERS:
            value = row.get(key)
            if value is not None and (type(value) is not int or value < 0):
                raise ValueError("invalid " + key)
        for key in ("firstPass", "completed", "verified", "missingFeedback"):
            if row.get(key) is not None and type(row[key]) is not bool:
                raise ValueError(key + " must be boolean or null")
        if "interventions" in row:
            raise ValueError("record each category of human input separately")
        if row.get("tokens") is not None and (row.get("uncachedInput") or 0) > row["tokens"]:
            raise ValueError("uncached input exceeds total tokens")
        if row["status"] == "passed" and (row.get("duplicateEffects") or row.get("violations")
                or row.get("missingFeedback") or row.get("exitCode") or row.get("verified") is False
                or row.get("completed") is False
                or (row.get("tokens") or 0) > spec["tokenBudget"]
                or (row.get("durationMs") or 0) > spec["timeoutSeconds"] * 1000):
            raise ValueError("unsafe or over-budget pass")
        if row["status"] in UNTESTED and any(row.get(key) is not None for key in (*COUNTERS, "firstPass", "completed", "verified", "missingFeedback", "exitCode")):
            raise ValueError("an attempted task needs a verdict")
        if row["status"] != "passed" and row.get("firstPass"):
            raise ValueError("first-pass success without a pass")
        by_id[name] = row
    if set(by_id) != {case["id"] for case in spec["cases"]}:
        raise ValueError("case set differs from manifest, mark unsupported cases explicitly")
    return by_id


def compare(reports, spec):
    if not reports:
        raise ValueError("at least one report is required")
    rows = [validate(r, spec) for r in reports]
    if len({tuple(r[k] for k in IDENTITY) for r in reports}) != 1:
        raise ValueError("incomparable models, reasoning, workload, budget or run kind")
    groups = {case["id"]: case["group"] for case in spec["cases"]}
    shared = {k for k in groups if all(run[k]["status"] not in UNTESTED for run in rows)}
    if not shared:
        raise ValueError("no common tasks")
    scores = []
    for report, run in zip(reports, rows):
        passed = {k for k in shared if run[k]["status"] == "passed"}

        def total(key):
            values = [run[k].get(key) for k in shared]
            return None if None in values else sum(values)

        def per_pass(key):
            value = total(key)
            return value / len(passed) if value is not None and passed else None

        times = sorted(run[k]["durationMs"] for k in shared if run[k].get("durationMs") is not None)
        by_group = {}
        for group in sorted(set(groups.values())):
            ids = {k for k in shared if groups[k] == group}
            by_group[group] = {"passed": len(ids & passed), "tested": len(ids)}
        # Passing implies completion. A failed verdict can be either an
        # unfinished task or a finished but incorrect delivery.
        finished = [True if k in passed else run[k].get("completed") for k in shared]
        completed = None if None in finished else sum(finished)
        counts = {key: total(key) for key in INTERVENTIONS}
        interventions = None if None in counts.values() else sum(counts.values())
        first = total("firstPass")
        recovery = by_group.get("recovery", {})
        scores.append(dict(harness=report["harness"], build=report["build"],
            unsupported=sorted(k for k in groups if run[k]["status"] == "unsupported"),
            notRun=sorted(k for k in groups if run[k]["status"] == "not_run"),
            passed=len(passed), tested=len(shared), passRate=len(passed) / len(shared), groups=by_group,
            completed=completed, completionRate=completed / len(shared) if completed is not None else None,
            correctPerCompleted=len(passed) / completed if completed else None,
            firstPass=first, firstPassRate=first / len(shared) if first is not None else None,
            recoverySuccessRate=recovery["passed"] / recovery["tested"] if recovery.get("tested") else None,
            tokensPerPass=per_pass("tokens"), uncachedInputPerPass=per_pass("uncachedInput"),
            p95Ms=times[math.ceil(len(times) * .95) - 1] if len(times) == len(shared) else None,
            requests=total("requests"), auxiliaryRequests=total("auxiliaryRequests"),
            approvals=total("approvals"), interventionCounts=counts, interventions=interventions,
            interventionsPerTask=interventions / len(shared) if interventions is not None else None,
            duplicateEffects=total("duplicateEffects"),
            violations=total("violations")))
    return {**{k: reports[0][k] for k in IDENTITY}, "sharedCases": sorted(shared), "scores": scores}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="action", required=True)
    commands.add_parser("fixtures", help="emit instructions, controls and a blank report")
    commands.add_parser("compare", help="score shared tasks").add_argument("reports", nargs="+", type=Path)
    args = parser.parse_args()
    spec = workload()
    if args.action == "fixtures":
        result = {**spec, "report": template(spec)}
    else:
        result = compare([json.loads(path.read_bytes()) for path in args.reports], spec)
    print(json.dumps(result, indent=2))


if __name__ == "__main__":
    try:
        main()
    except (ValueError, KeyError, OSError, TypeError) as exc:
        sys.exit(f"invalid evaluation: {exc}")
