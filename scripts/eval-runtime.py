#!/usr/bin/env python3
"""Run the deterministic offline workload, including the scripted host providers."""
import argparse
import json
import os
import pathlib
import re
import subprocess
import sys
import tempfile

CASES = {
    "extensions/subagent": ["RoleModelLimitsDoNotInheritSingleModel"],
    "internal/a2a": ["ExistingSessionPermissionCeiling","RepliesStayBoundToTheirWait","DurableTaskResumesQuestionAfterCoreRestart"],
    "internal/modelruntime": ["EstimateRawPortableItems"],
    "internal/modelauth": ["SelectedChatGPTRequiresOneAvailableSelection", "SelectedChatGPTRetriesOnlyLostCatalogRead"],
    "internal/settings": ["WorkspaceChoiceInterleaving", "ToolchainInitializationPreservesExplicitGrants", "ExplicitModelChoiceDisablesRolesAndRetainsAuto", "DraftWithDeletedRole", "EffortOnlyKeepsCurrentRoleAndProfile", "SharedConfigReadsOneSnapshot", "ConcurrentConfigPreviews", "ProviderDefaultsRespectCredentialOrigin",
                          "ProviderReadFailureDoesNotSendAnonymousRequests", "TestWebProviderUsesEffectiveCredentialSourceForOriginChange"],
    "extensions/mcp": ["UnconfirmedRemoteWrite", "RemoteDispatchEvidence", "StdioExitBeforeInitialize", "StdioStartupFailureKeepsStderrPrivate", "StdioWriteFailureCompletesRequest"],
    "internal/commandlog": ["StreamHasOneCollector", "RetentionAcrossChunkAndRuneBoundaries", "SuffixStartPreservesInvalidBytes"],
    "internal/logcmd": ["LogsReadTailOrExplicitPage", "CommandTargetsAndBatchStop"],
    "extensions/commands": ["CommandEvidenceLatestVisibleLogs", "LogTailSpansPages", "FindRetainedCommand", "FindNeverJoinsMissingBytes", "FindPreservesHitWithinModelBudget",
                            "FindSnapshotRespectsLiveAndTerminalBoundaries", "CommandReferencesUseOnlyAuthorizedHeaders", "HistoricalReadIsNotOwnership", "ExecutorReportedLossIsNotACursorGap", "CommandPreviewUsesRawCursors", "CommandTailAndPreviewModes", "PreviewHonorsEnvelopeAndLineLimits", "SingleLinePreviewStartsRecoveryAtZero",
                            "CommandMissingExitNeedsRecovery", "CommandMetadataQueries", "LostLaunchAcknowledgement", "WorkerSnapshotReadFailure", "CommandUTF8Pages", "CommandModelOutputBudget", "ResumableCommandBudget",
                            "DetachedCommandSharesOutcomeAcrossLookups", "CommandDocumentVersionsFenceStaleObservers"],
    "extensions/commands/worker": ["WorkerMissingExit", "UnverifiedSnapshotRequiresLeaseLoss", "TakeoverDuringWorkerHandshake", "LostWorkerRequiresReconciliation"],
    "adapters/model": ["PortableRejectsIncompleteBatches"],
    "adapters/model/responses": ["ResponsesReplayScopesReusedIDsToCompletedPairs", "ResponsesDoesNotRepairOverlappingCalls"],
    "adapters/model/integration_test": ["CoreDefaultAssemblyAndStartupOverrides"],
    "internal/bootstrap": ["ProcessExitBetweenWriteAndReceipt", "PlanExtensionStateSurvivesPauseAndRestart", "WithdrawnPlanCannotBeImplemented", "RecoveredCommandEvidence", "DiagnosisUsesRetainedCommandEvidence", "CommandHistoryReadAuthority", "CommandLogResumeCeiling", "LongCommandRequestBudget", "DefaultToolDeclarations", "DerivedTurnCrashBeforeDispatch", "DerivedTurnLostAcknowledgement", "ImplementPlanUserInput", "StoppedGoalCannotRunPendingCalls", "StoppedGoalRejectsLateApproval", "PauseGoalReconcilesUncommittedWait", "GoalControlAtFollowUpCommit", "GoalBudgetAcrossPause",
        "SubagentReceipts", "RebindSessionReopensCodingToolsetAndClearsAuthorizations", "CrossServiceApprovalWithCeiling", "ReloadPreservesExplicitMCPServers", "GoalUsageWriteFailure", "UsageSettlementDuringPause",
                           "ReloadProjectConfigDefersSubagentUpdateWhileTaskRunning"],
    "internal/host/cmd/lune-tokenbench": ["AssessmentAnswerDiagnostics", "AssessmentHistoryTreatment", "AssessmentWithoutCompaction", "OverviewRejectsIncompleteOrMixedReports", "ReplayUsesActualRequests", "OfflineTaskReplay", "PortableFixturesAndIndependentChecker", "TokenbenchCLIRegistersBuiltInProtocols", "ExactWorkspaceChecks", "CachePhasePreservesTailAndUnknown", "BenchmarkJournalDoesNotRollAt200", "LongReportRestart", "ResumeRequiresWholePlan", "EvaluationFileScope", "JudgeRejectsModifiedFixtures",
                                            "OldTextCompactorPreservesRecentEvidence", "OldTextCompactorFallsBackWithoutMutation",
                                            "PrunePreservesFailuresAndNonReadEvidence", "PruneRequiresVerifiedSource",
                                            "PruneNumberedPageInLongTurn", "PruneStopsAtTargetAndPreservesPrefix",
                                            "PressureCompactsOneAuditReread", "PressureDefersRepeatedSummariesOfSmallHead",
                                            "EarlySummaryPricesPreservedInput", "EarlySummaryReservationBoundary", "EarlySummaryLeavesWarmMainRequest",
                                            "VerificationLeavesBudgetForLaterTurns", "VerificationReusesSettledReservationMargin", "LiveReminderUsesCommittedSessionCost",
                                            "RecoveredEvidenceSurvivesAnotherHandoff", "ReadEvidenceUsesCommittedResults",
                                            "ReplayRequiresOnlyMissingAuditEvidence", "ReplayBindsRecoveredLineToFileAcrossTurns",
                                            "JournalReconcilesCoverageAndUnknownCosts",
                                            "ReplayContextMeasuresReuseWithoutDisclosingContents", "CacheReportReadOnlyWeightedUsage", "CacheTimeline",
                                            "BenchmarkIdentityIsExplicitAndIsolated", "RateRevisionContract", "RevisedFeeNeedsCurrentEvidence",
                                            "LastVerificationForSubmittedRevision", "UnrelatedFailurePreservesVerification", "VerificationBindsCommandToSubmittedRevision", "CommandEvidenceRequiresVerificationAfterEdits","LongCLIRequiresExplicitScope",
                                            "ClassifyLongVerificationGaps", "VerificationReminderContract", "RoutingTurnThreeRejectsPartialRuleChanges",
                                            "LoginProviderFraming", "LoginRejectsUnboundedRequests", "SelectedTrialStopsAtFirstUnmeasuredRequest",
                                            "DiagnosticBudgetPauseBeforeRestart", "LongDecisionIncludesAllCosts", "LongDecisionPrintsCostsWithoutPromotingMixedData"],
    "internal/app": ["TypedWorkspaceIndex", "TasksSurviveUnreadableWorkspace", "IndependentWebPreferences", "DraftModelSourceAndCompactionDefaults", "ModelSourceAcrossEntrypoints", "MissingSharedCredentialDoesNotFallBack", "ModelSourceRejectsExecution",
                     "UnboundProviderKeyIsRejected", "OneShotCommandStatusReflectsExit", "OneShotExistingSessionCeiling", "OneShotDoesNotDrainExistingQueue", "OfflineSessionCheck", "EmbeddedHostRetainsTurnUntilReconnect"],
    "extensions/workflow/goals": ["ContinuationCannotOverwriteConcurrentGoalChange",
                                 "ConcurrentBudgetEditReevaluatesCurrentActivation"],
    "internal/host/model/cachewire": ["TraceProviderWireShapes", "CacheCandidatesAreNotProviderHits", "WireEvidenceIndependentOfLogging", "CandidateBytesRequireStableFields"],
    "internal/host/internal/contextengine": ["FitOutput", "SummaryCutsIgnoreUnrequestedRepeats", "IntraTurnCompactionNeverSeparatesNativeContinuation", "PlanLocalCompactionRetainsRecentTurns"],
    "internal/host/internal/agentloop": ["SelectionKeepsWholeCategoryAndBoundsFeedback", "TriggerCheckpointPreservesTailAndTools", "OnlyDeliveredBatchMayPublishObservations", "SummaryTargetsReferToOneExchange", "SummaryRejectsUnrequestedOrIncompleteEvidence",
                                        "ParallelSummaryInAgentLoop", "ParallelSummaryPreservesOutputPositions", "ParallelSummaryReusedIDsAndMixedSizes",
                                        "ParallelSummaryFragments", "ParallelSummaryFragmentFailure", "ParallelSummaryOversizedMember",
                                        "ParallelSummaryBudgetBoundary", "ParallelSummaryCountsPriorHandoff", "ParallelSummaryFailureIsAtomic", "ParallelSummaryKeepsAtomicExchanges",
                                        "MeasuredInputFollowsOnlyMatchingHistory", "BudgetUsesMeasuredPrefixAndRawSuffix", "JoinedReceiptsAcrossExternalWait", "MeasuredOutputCap", "RepeatReadHintOnceAndOnlyInModelContext", "BackgroundCompactionCandidate", "SummaryWireDeclarationsAndChoice", "ConversationCheckpointTransaction", "CacheTraceReportsBindingAndReasoningChanges",
                                        "DiscoveredToolsAndRequestPrefixSurviveNextTask"],
    "extensions/workflow/analysis": ["DiagnosisPreservesCommandEvidence", "DiagnosisUsesNeutralEvidenceBoundary", "HandoffPromptContract"],
    "extensions/workspacereview": ["GitStageBindsWorkspaceAndSerializesWriters", "CollectMaterialsSnapshotDigestsCompleteTruncatedUntrackedText", "PromptEscapesCollidingBoundary"],
    "extensions/device": ["OfflineReceiptIsBoundAndNeverReobserved", "PairedDeviceRefusesReplacedWorkspace"],
    "extensions/rpc/cmd/lune-core": ["DeviceReceiptCLI"],
    "extensions/rpc/rpcserver": ["DeviceReceiptAcrossWSSAndRestart", "BrowserWSSAuthUsesSubprotocolAndOriginAllowlist", "ExtendedRuntimeProtocolCapabilities", "AnalysisApply", "ReceiptLookupIsReadOnly", "WorkspaceReviewAndDiagnosisRPCs", "TurnReplaceHistoryIsAtomicAndIdempotent",
                                 "InteractiveWorkspacePreference", "AnalysisLinkSurvivesClientsRestartAndFollowup", "AnalysisLookupDoesNotInventReportForUnfinishedTurn", "QueuedReplacementCeiling", "DesktopSessionActions", "WSSConcurrentConflictingQuestionAnswersChooseOne",
                                 "DiagnosisEventWindowAndFromNow", "RPCApprovalCeilingOnTakeover", "DeltaIncludesChangedToolLinksAndNarration", "ViewPageByteBudget"],
    "internal/taskdiff": ["Fold", "Limits", "VerifiedRestore"],
    "internal/tui": ["RuntimeStateContract", "ReviewCommand", "FirstLazySessionTurnSubscribesBeforeLiveOutput", "UnsentSubmissionRecovery", "ReviewDraftRestoresOnlyCommand",
        "FastCommandFollowsActiveProfileAndPersistsDraftChoice", "FooterUsesAuthoritativeTotal", "UsageAcrossAgentAndExport", "AutoSurvivesDraftAndReopen", "SnapshotUsageDeduplicatesReconnectAndPreservesLiveContext", "HostApprovalAlwaysRequiresCard", "TaskDiffViewer", "CacheCoverageDistinguishesUnknownFromZero"],
    "internal/cli": ["CLIReviewCreatesIndependentSession", "TaskDiffCLI"],
    "tools": ["CommandStatusFindAndDiscovery", "CommandStatusSchema", "BuiltInDescriptionsRetainKeyConstraints", "StandaloneCommandFailureBudget", "DirectCommandMissingExit", "TerminalControlKeys", "KnownDenialIsNotUnknown", "DirectCommandObservation", "ConfirmedWorkspaceWrites", "BatchFileEdits", "DefaultFileReceipts", "FileObservationRequiresCompleteText",
              "StaleFileApproval", "ConditionalFilePublish", "ConcurrentFilePublish", "EditLargeFileMatchesAcrossReadChunks",
              "ReadFileReturnsBoundedMultimodalOutput", "EditAndWriteReturnActualChangesOnlyAfterSuccess",
              "LargeEditWithNonUniqueTextLeavesOriginal"],
    "internal/host/tool": ["TerminalCommandStatus", "HardByteBudgetNeverExceeded"],
    "internal/host": [
        "MixedUsageRestoresAllAttemptsOnce", "FailedAttemptWithoutResponseLeavesUnknownCost",
        "SessionRuntimeWaitingCancellationIsScoped", "SessionRuntimePauseAndCancelQueue", "SessionRuntimeCancelsOneQueuedTurnWithoutInterruptingActiveOrReordering",
        "DeviceClassRegistration", "DevicePermissions", "DeviceApprovalRecovery", "DeviceRecoveryBindsOriginalTarget",
        "AtomicSessionSettingEdits", "ReleasingOldTaskPreservesNewAttemptAndParent", "FinishingTaskDoesNotClearNextSessionTaskCancellation",
        "FailedOutcomeCommitStopsDrainUntilSessionReopens", "PausedTaskResumeUsesCheckpointModelAndEffort", "RecoveryWaiterSurvivesAttemptRelease",
        "AgentUsageTotalsOutliveRecentRequestLimit", "ExternalWaitFailureSettlesOnce", "FailedToolProjectionAfterReceiptCleanup", "OnAgentUsageContextEmitsRequestDurationMs", "TaskProjectionNeverRevivesReleasedClaim",
        "CompactionBudgetPauseSurvivesRestart", "MeasuredFloorPreventsUnfundedCall", "CompactionAndRewindInvalidateMeasurementAcrossRestart", "ServerCompactionRejectsPartialCheckpoint", "SteeringRequiresCompatibleAuthority", "IncompleteResponsePauses", "PresentationIsolation", "ConcurrentExternalWaits",
        "VerifiedCommandLookupPublishesExitOnFirstReplay", "VerifiedInvocationLookupCommitsWithoutDispatch", "UnacknowledgedInputRequiresRecovery", "FileObservationRepeatedCallID", "FileObservationRestart", "PrivateReceiptWireIsolation",
        "SessionIsolation", "RecoveryFailureReleasesSynchronousWaiter", "SessionSubscriptionsEndOnCoreShutdown", "RecoveryProjectionRequiresMatchingReceipts", "CheckAndRepairUsage", "InvalidBindingsAndShutdownPanic",
        "ReloadUsesFrozenHostBindings", "CoreConcurrentSessionsIsolationSmoke", "WorkingContextAcrossProfiles",
        "ShutdownPreservesActiveCheckpointAndQueuedTurns", "ApprovalCallerCeiling", "RecoveryReads", "ResumeLimitSurvivesLostAcknowledgement",
        "ForkPausedTaskClonesCheckpointAndDurableReceipts", "SQLiteTurnPromotesCheckpointTail", "SessionRuntimeWaitTurnReturnsPausedThenResumedResult",
        "CommandOutcomeSurvivesEventProjection", "RecoveredCommandRetainsExitEvidence", "ExecutionResourceCleanupAfterDiscard", "DeleteSessionTreeRollback", "SessionResourcesBlockDeleteAndRebind", "QueuedTurnFreezesProfileAndRefusesAccountChange", "UsageRetryBeyondReadWindow",
        "StreamReadDurableBeforeModelCompletion", "CrashBeforeSecondToolApprovalReusesFirstCompletedTool",
        "ParallelToolRecoveryReusesCompletedSiblingAndRetriesInterruptedCall",
        "UnknownToolOutcomeCanBeSkippedAndReplayedWithoutExecution",
        "ApprovalStoreFailureKeepsApprovalPending", "ModelRecoverySurvivesRestartAndDoesNotReplayTools",
        "AutomaticCompactionUsesStoredMeasuredInput", "SessionViewStableAcrossCommitForkAndRewind",
        "InterruptedInputsSurviveEditReplayAndRestart",
    ],
    "internal/host/internal/tool": ["RecoveryBindingIncludesRegisteredContract", "SelfBudgetedOutputCannotExceedHostLimit", "KernelRegistryResolvesDeclaredAliasesAndRejectsConflicts", "KernelRegistryOverrideAndAtomicRestore", "KernelRegistryFallbackOwnerAndStreamRead", "AuthorizedTargetSurvivesConcurrentReplacement"],
    "adapters/storage/sqlite/session": ["TaskCenterUsageProjection", "VisitTranscriptInvocations", "ToolInvocationUnknownOutcomeRequiresExplicitResolution", "DerivedTurnCommit", "AnalysisMetadataRollsBackWhenQueueInsertFails", "PausedOwnerAdmission",
        "TranscriptForkSharesOnlyDisplayPages", "ExecutionReadChecksBothStreams", "ToolReplyAtomicSettlement", "AtomicResumeAdmission", "AdmitToolApprovalAtomic",
                                        "TaskHeadersIgnoreConversationBodies", "SharedHistorySurvivesRollbackAndOwnerDeletion",
                                        "TimelineResumptionValidatesSessionAndPrefix",
                                        "UsageNotificationFailureRollsBack", "WaitingCancellationAtomicity", "QueuedEditCompareAndSwap", "DeleteChecksWholeSet", "CompletionRollback", "PausedForkRollback", "TaskChanges", "TaskChangesRollback", "TaskChangesBudget",
                                        "ExecutionTokenBudgetReservationsAreAtomicAcrossConcurrentBranches"],
}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--bench", action="store_true", help="check allocation and scaling budgets")
    parser.add_argument("--interaction", action="store_true", help="require Linux terminal recovery, isolated worktrees and real tmux TUI")
    parser.add_argument("--matrix-out", type=pathlib.Path, help="write the 60-case offline harness report (includes --interaction)")
    args = parser.parse_args()
    if args.matrix_out:
        from harness_matrix import CONTROLS, offline_report, workload
        if args.matrix_out.exists():
            parser.error("use a new report path")
        args.interaction = True
        for _, _, package, test, _ in CONTROLS:
            CASES.setdefault(package, []).append(test)
    root = pathlib.Path(__file__).resolve().parents[1]
    if args.interaction:
        if sys.platform != "linux":
            parser.error("--interaction requires Linux with Bubblewrap and tmux")
        CASES["tools"].extend(["InteractiveTerminalRecovery", "CommandWorkerSurvivesHostExit", "BackgroundWorkerSurvivesTwoHostExits"])
        CASES["internal/app"].append("IsolatedCheckout")
    targets = {("github.com/afterlune/lune/app/" + pkg, "Test" + test)
               for pkg, names in CASES.items() for test in names}
    pattern = "^(" + "|".join(sorted(name for _, name in targets)) + ")$"
    flags = ["-run", pattern]
    if args.bench:
        flags += ["-bench", "^Benchmark(CommandHistory|SessionViewRefresh|ConversationWrites|TurnRecovery|CompactedSession|ContextCompaction|BatchEdit|RegistryDefinitions|BuiltinFileTools)$", "-benchtime=3x", "-benchmem"]
    command = ["go", "test", "-count=1", "-json", *flags,
               *["./app/" + pkg for pkg in CASES]]
    passed = set()
    metrics = {}
    durations = []
    with subprocess.Popen(command, cwd=root,
                          text=True, stdout=subprocess.PIPE) as proc:
        for line in proc.stdout:
            event = json.loads(line)
            key = event.get("Package"), event.get("Test")
            if key in targets and event["Action"] == "pass":
                passed.add(key)
                durations.append(event["Elapsed"])
                print(json.dumps({"case": key[1], "seconds": event["Elapsed"]}))
            # Go can flush a benchmark name and its measurements in
            # separate output events. Both carry the same test identity.
            name = event.get("Test", "")
            if name.startswith("Benchmark") and "ns/op" in event.get("Output", ""):
                row = {unit: float(value) for value, unit in
                       re.findall(r"([0-9.]+) ([A-Za-z]+/op)", event["Output"])}
                schema = re.search(r"([0-9.]+) schema-bytes", event["Output"])
                if schema:
                    row["schema-bytes"] = float(schema.group(1))
                metrics[name] = row
                print(json.dumps({"benchmark": name, **row}))
    regressions = []
    if args.bench:
        for backend in ("memory", "sqlite"):
            for operation in ("visibility", "references", "list", "restore", "idle", "recover"):
                key = f"BenchmarkCommandHistory/{backend}/{operation}"
                if metrics.get(key, {}).get("B/op", float("inf")) > 1 << 20:
                    regressions.append(key)
        for size in [5, 20]:
            key = f"BenchmarkBatchEdit/{size}"
            if metrics.get(key, {}).get("B/op", float("inf")) > 4_000_000:
                regressions.append(key)
        for name in ["BenchmarkTurnRecovery", "BenchmarkCompactedSession/new-turn"]:
            for size in [1000, 10000, 100000]:
                key = f"{name}/{size}"
                row = metrics.get(key, {})
                if row.get("B/op", float("inf")) > 20_000_000:
                    regressions.append(key)
            if metrics.get(name + "/100000", {}).get("B/op", 0) > 2 * metrics.get(name + "/1000", {}).get("B/op", 0):
                regressions.append(name + "/growth")
    with tempfile.TemporaryDirectory() as tmp:
        report = pathlib.Path(tmp) / "offline.json"
        subprocess.run(["go", "run", "./app/internal/host/cmd/lune-tokenbench", "run",
                        "--out", str(report)], check=True, stdout=subprocess.DEVNULL,
                       cwd=root)
        for task in json.loads(report.read_text())["cases"]:
            print(json.dumps({"task": task["id"], "status": task["status"],
                              "millis": task["durationMillis"], "requests": task["requestCount"],
                              "calls": task["toolCalls"], "failures": task["toolFailures"], "retries": task["toolRetries"],
                              "estimated_input": task.get("estimatedInput"),
                              "tokens": task["usage"]["total"] if task["measured"] else None,
                              "cached": task["usage"]["cached"] if task["measured"] else None}))
        if args.matrix_out:
            projects = pathlib.Path(tmp) / "projects.json"
            subprocess.run(["go", "run", "./app/internal/host/cmd/lune-tokenbench", "run",
                            "--suite", "projects", "--out", str(projects)],
                           check=True, cwd=root, stdout=sys.stderr)
        if args.interaction:
            bundle = pathlib.Path(tmp) / "bin"
            bundle.mkdir()
            binary = bundle / "lune"
            for name, package in [("lune", "./app/cmd"), ("lune-sandbox", "./app/extensions/sandbox/cmd/lune-sandbox")]:
                subprocess.run(["go", "build", "-o", str(binary.with_name(name)), package], cwd=root, check=True)
            helper = binary.with_name("lune-sandbox")
            # The long-task lab uses foreground-only tools. Check managed logs
            # through the production CLI, separately from the shared matrix.
            sys.stdout.flush()
            subprocess.run([sys.executable, "-B", "scripts/eval-clients.py", "lune", "--bundle", str(bundle),
                            "--command-logs"], check=True, cwd=root)
            subprocess.run(["go", "test", "-count=1", "-run", "^Test(SingleCommandAuditSummary|LabIsolationAndOracle|RateRevisionPublicChecks|RoutingRevisionInSandbox|LongLiveAdapterWithLocalServer|OAuthSuiteAdmission|SelectedPairThroughNativeHelper|SelectedPairStopsOnProviderFailure)$",
                            "./app/internal/host/cmd/lune-tokenbench"], check=True, cwd=root,
                           env=dict(os.environ, LUNE_TEST_SANDBOX=str(helper)), stdout=sys.stderr)
            subprocess.run(["go", "run", "./app/internal/host/cmd/lune-tokenbench", "run", "--suite", "assessment",
                            "--sandbox-helper", str(helper), "--out", str(pathlib.Path(tmp) / "assessment.json")],
                           check=True, cwd=root, stdout=sys.stderr)
            long_report = pathlib.Path(tmp) / "long.json"
            subprocess.run(["go", "run", "./app/internal/host/cmd/lune-tokenbench", "run", "--suite", "long",
                            "--sandbox-helper", str(helper), "--paired", "--out", str(long_report)],
                           check=True, cwd=root, stdout=sys.stderr)
            for path in (long_report, long_report.with_suffix(".candidate.json")):
                report = json.loads(path.read_text())
                for task in report["cases"]:
                    print(json.dumps({"long_task": task["id"], "strategy": report["strategy"],
                                      "turns": task["turns"], "verified_turns": task.get("verifiedTurns", 0),
                                      "requests": task["requestCount"], "restarted": task.get("restarted", False),
                                      "commands": task["commands"], "compactions": task.get("compactions", 0),
                                      "verification_reminders": sum(d.get("verificationPrompted", False) for d in task["diagnostics"]),
                                      "verification_gaps": [d.get("verificationGap") for d in task["diagnostics"] if not d["commandVerified"]],
                                      "replay_context": task["replayContext"]}))
            # The child shares stdout with this JSONL stream.
            sys.stdout.flush()
            subprocess.run([sys.executable, "scripts/eval-tui.py", str(binary)], cwd=root, check=True, timeout=120)
            if args.matrix_out:
                # Exercise the real binary with no access to a user's home or network.
                from hashlib import sha256
                build = sha256(binary.read_bytes()).hexdigest()
                native = pathlib.Path(tmp) / "native.json"
                subprocess.run([sys.executable, "-B", "scripts/eval-clients.py", "lune", "--bundle", str(bundle),
                                "--build", build, "--out", str(native)], check=True, cwd=root)
                summary = offline_report(workload(), passed, json.loads(projects.read_bytes()), json.loads(long_report.read_bytes()))
                summary["build"] = build
                with args.matrix_out.open("x", encoding="utf-8") as out:
                    json.dump(summary, out, indent=2)
                    out.write("\n")
    print(json.dumps({"passed": len(passed), "total": len(targets),
                      "case_seconds": round(sum(durations), 3), "benchmarks": len(metrics),
                      "allocation_regressions": regressions,
                      "missing_or_failed": sorted(targets - passed)}))
    return proc.returncode or int(passed != targets or bool(regressions))


if __name__ == "__main__":
    sys.exit(main())
