#!/usr/bin/env python3
"""Run the deterministic offline workload, including the scripted host providers."""
import json
import pathlib
import subprocess
import sys

CASES = {
    "internal/settings": ["SharedConfigReadsOneSnapshot", "ConcurrentConfigPreviews"],
    "extensions/commands": ["DetachedCommandSharesOutcomeAcrossLookups", "CommandDocumentVersionsFenceStaleObservers"],
    "extensions/commands/worker": ["TakeoverDuringWorkerHandshake", "LostWorkerRequiresReconciliation"],
    "internal/app": ["LocalServiceRetainsTurnUntilReconnect", "UnauthenticatedLocalRequestsNeverOpenWorkspace"],
    "extensions/workflow/goals": ["ContinuationCannotOverwriteConcurrentGoalChange",
                                 "ConcurrentBudgetEditReevaluatesCurrentActivation"],
    "internal/host/model/cachewire": ["TraceProviderWireShapes"],
    "internal/host/internal/agentloop": ["SummaryWireDeclarationsAndChoice", "ConversationCheckpointTransaction", "CacheTraceReportsBindingAndReasoningChanges",
                                        "DiscoveredToolsAndRequestPrefixSurviveNextTask"],
    "extensions/rpc/rpcserver": ["WSSConcurrentConflictingQuestionAnswersChooseOne",
                                 "RPCApprovalCeilingOnTakeover", "DeltaIncludesChangedToolLinksAndNarration", "ViewPageByteBudget"],
    "tools": ["ReadFileReturnsBoundedMultimodalOutput", "EditAndWriteReturnActualChangesOnlyAfterSuccess",
              "LargeEditWithNonUniqueTextLeavesOriginal"],
    "internal/host": [
        "ApprovalCallerCeiling", "RecoveryReads", "ResumeLimitSurvivesLostAcknowledgement",
        "ForkPausedTaskClonesCheckpointAndDurableReceipts", "SQLiteTurnPromotesCheckpointTail", "SessionRuntimeWaitTurnReturnsPausedThenResumedResult",
        "SessionResourcesBlockDeleteAndRebind", "QueuedTurnFreezesProfileAndRefusesAccountChange", "UsageRetryBeyondReadWindow",
        "StreamReadDurableBeforeModelCompletion", "CrashBeforeSecondToolApprovalReusesFirstCompletedTool",
        "ParallelToolRecoveryReusesCompletedSiblingAndRetriesInterruptedCall",
        "UnknownToolOutcomeCanBeSkippedAndReplayedWithoutExecution",
        "ApprovalStoreFailureKeepsApprovalPending", "ModelRecoverySurvivesRestartAndDoesNotReplayTools",
        "AutomaticCompactionUsesStoredMeasuredInput", "SessionViewStableAcrossCommitForkAndRewind",
        "InterruptedInputsSurviveEditReplayAndRestart",
    ],
    "adapters/storage/sqlite/session": ["AtomicResumeAdmission", "AdmitToolApprovalAtomic",
                                        "TaskHeadersIgnoreConversationBodies", "SharedHistorySurvivesRollbackAndOwnerDeletion",
                                        "TimelineResumptionValidatesSessionAndPrefix",
                                        "CompletionRollback", "PausedForkRollback",
                                        "ExecutionTokenBudgetReservationsAreAtomicAcrossConcurrentBranches"],
}


def main():
    targets = {("github.com/afterlune/lune/app/" + pkg, "Test" + test)
               for pkg, names in CASES.items() for test in names}
    pattern = "^(" + "|".join(sorted(name for _, name in targets)) + ")$"
    flags = ["-run", pattern]
    if "--bench" in sys.argv:
        flags += ["-bench", "^Benchmark(SessionViewRefresh|ConversationWrites|TurnRecovery)$", "-benchtime=3x", "-benchmem"]
    command = ["go", "test", "-count=1", "-json", *flags,
               *["./app/" + pkg for pkg in CASES]]
    passed = set()
    with subprocess.Popen(command, cwd=pathlib.Path(__file__).resolve().parents[1],
                          text=True, stdout=subprocess.PIPE) as proc:
        for line in proc.stdout:
            event = json.loads(line)
            key = event.get("Package"), event.get("Test")
            if key in targets and event["Action"] == "pass":
                passed.add(key)
                print(json.dumps({"case": key[1], "seconds": event["Elapsed"]}))
            if event.get("Output", "").startswith("Benchmark") and "ns/op" in event["Output"]:
                print(event["Output"].strip())
    print(json.dumps({"passed": len(passed), "total": len(targets),
                      "missing_or_failed": sorted(targets - passed)}))
    return proc.returncode or int(passed != targets)


if __name__ == "__main__":
    sys.exit(main())
