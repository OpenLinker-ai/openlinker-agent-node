#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
if [[ "$(id -u)" == 0 ]]; then
  echo 'Native isolation acceptance must run as a non-root user.' >&2
  exit 1
fi
: "${OPENLINKER_TEST_NATIVE_CODEX_BIN:?Set the pinned official Codex executable.}"
: "${OPENLINKER_TEST_NATIVE_CLAUDE_BIN:?Set the pinned official Claude executable.}"
: "${OPENLINKER_TEST_NATIVE_GEMINI_BIN:?Set the pinned official Gemini CLI executable.}"
export GOWORK=off
node --test scripts/native-sandbox-runner.test.mjs tools/native-sandbox/runtime.test.mjs
native_test_log=$(mktemp)
trap 'rm -f "$native_test_log"' EXIT
packages=(
  ./pkg/adapters/sessionsandbox
  ./pkg/adapters/providerprocess
  ./pkg/adapters/codexturn
  ./pkg/adapters/acpturn
  ./pkg/adapters/agentsandbox
  ./pkg/adapters/internal/modelgateway
  ./pkg/adapters/internal/sandboxprobe
  ./pkg/adapters/skillpackages
  ./pkg/adapters
  ./internal/agentnode
  ./cmd/openlinker-agent-node
)
go test -race -count=1 -timeout 60m -v "${packages[@]}" | tee "$native_test_log"
required=(
  TestNativeClaudeMCPAuthenticationInstalledClient
  TestNativeCodexImageInputInstalledClient
  TestNativeCodexFileInputInstalledClient
  TestInstalledClientsPassTheStartupCheck
  TestInstalledClientsFailTheStartupCheckWithAWeakenedSandbox
  TestInstalledClaudeWithOnlyFileToolsStartsAndRunsNoCommand
  TestInstalledClientsReadOnlyTheGrantedPartOfASharedTemporaryDirectory
  TestInstalledClientsReadNoOrdersInTheDataDirectoryOfTheNode
  TestInstalledClientsContinueAfterACommandLockedItsDirectories
  TestInstalledClientsStartNothingAnEarlierOrderPlanted
  TestInstalledClientsLeaveNoCommandBehindWhenCanceled
  TestInstalledClientsEndAfterTheirNodeWasKilled
  TestInstalledClientsWorkWithTheSettingsOfTheSeller
  TestInstalledClientsDeliverHoweverSlowlyTheirProgressIsStored
  TestInstalledCodexUsesTheGatewayKeyWithoutRevealingIt
  TestInstalledAgentsPassTheStartupCheck
  TestInstalledAgentsWorkInTheSandbox
  TestInstalledAgentsMayChooseTheirOwnModel
  TestInstalledAgentsContinueConversations
  TestInstalledAgentsKeepBuyersApart
  TestInstalledAgentsStopWhenAnOrderIsCanceled
  TestInstalledAgentsReachSelectedTools
  TestInstalledAgentsNameRefusedModelRequests
  TestInstalledAgentsWithoutIsolationFollowTheSellersPermission
  TestInstalledAgentsWithoutIsolationReachSelectedToolsInATrustedFolder
  TestSelectedToolsAreNotPromisedToAnAgentThatMayNotUseTools
  TestTheAgentWorksInItsOwnDirectories
  TestTheAgentCannotReplaceItsOwnDirectories
  TestFilesFromOutsideCannotBeLinked
  TestPrivateFilesStayUnreadable
  TestPrivateFilesStayUnchanged
  TestOnlyTheModelPortAndTheBrokerSocketAreReachable
  TestOtherProcessesCannotBeInspectedOrStopped
  TestLeftoversAreFoundAfterTheAgentEnds
  TestTheKernelEnforcesFileAndProcessLimits
  TestTheSellersModelKeyStaysOutsideTheSandbox
  TestBuyersCannotReachEachOther
  TestACanceledAgentLeavesNothingRunning
  TestIsolatedRunsStopAtTheirResourceLimits
  TestAGuardThatCannotStartLeavesNoCheckRunning
  TestIsolatedRunsLeaveNoDetachedToolProcess
  TestTerminateSandboxedWorksWhateverACommandDidToItsWorkspace
  TestCanceledRunsEndCommandsThatAreNotInTheirSandboxYet
  TestCanceledAgentsWithoutIsolationLeaveNoCommandThatTheyStarted
  TestCrashedClientsLeaveNoCommandThatWasJustStarting
  TestCrashedClientsLeaveNoProgramOfTheirOwn
  TestAClientWhoseProgramsCannotBeTrackedIsEndedAndCleanedUp
  TestAnAgentWhoseProgramsCannotBeTrackedIsEndedAndCleanedUp
  TestTheNumberOfAClientIsNotUsedOnceItsExitWasSeen
  TestNothingIsEndedOnceTheSessionIsGoneOrReplaced
  TestAnOrderWhoseSessionWasDeletedIsReportedAndTheNextOneWorks
  TestAnOrderThatLostItsSessionNeverTouchesTheNextOne
  TestAnOrderThatLostItsSessionIsNotRememberedInTheNextOne
  TestAnOrderThatLosesItsSessionAfterItsLastCheckLeavesTheNextOneAlone
  TestAnOrderThatLosesItsSessionWhileItWaitsForTheLoginNeverStarts
  TestAnOrderThatLosesItsSessionWhileItWaitsForItsMemoryNeverStarts
  TestAnOrderThatLosesItsSessionWhileItsTaskIsWrittenNeverStarts
  TestNoClientIsStartedInTheSessionOfTheNextOrder
  TestAnOrderReachesItsFilesOnlyThroughTheDirectoryItTook
  TestWhateverAnOrderIsDoingWhenItsSessionIsReplacedTheNextOneIsLeftAlone
  TestFilesForAClientAreStoredInTheDirectoryOfItsOwnSession
  TestFilesForAClientNeverReachTheSessionOfTheNextOrder
  TestPackagesStayInTheWorkspaceThatWasOpened
  TestTheRecordOfTheNextOrderIsNotRead
  TestAnotherNodeCanEndTheClientOfARun
  TestLeftoversOfAKilledNodeAreStopped
  TestNodeStopsWhatAnEarlierNodeLeftBeforeItsCheck
  TestNativeAdaptersStopTheClientOfAKilledNode
  TestProbeRefusesCommandsThatNodeCannotRecognize
  TestIsolationRequiresClientsWithoutKnownHoles
  TestIsolatedOrdersNeverRunGitInTheirWorkspace
  TestOrdersContinueWhateverACommandDidToTheDirectoriesOfNode
  TestEveryOrderStartsWithDirectoriesWhoseNewFilesAreUsable
  TestAnEntryOfNodeIsRemovedWhateverACommandMadeOfIt
  TestOnlyADirectoryIsReopenedInTheWorkspace
  TestARepositoryInAWorkspaceOfCommandsIsLeftAlone
  TestFilesThatReplaceACachedOneNeitherBlockNorFillTheMemory
  TestAStoppedOrderLeavesTheOtherOneRunning
  TestEveryAdapterReportsResultsTheSameWay
  TestEveryAdapterReportsFailuresTheSameWay
  TestNoAdapterRevealsItsHostInAFailure
  TestEveryAdapterKeepsAConversationAcrossAFailure
  TestEveryAdapterReportsProgressTheSameWay
  TestEveryAdapterDeliversHoweverSlowlyItsProgressIsStored
  TestAStoppedOrderDoesNotWaitForTheRestOfItsProgress
  TestEveryAdapterStopsWhenAnOrderIsCanceled
  TestEveryAdapterEndsAtItsTimeLimit
  TestEveryAdapterWithoutIsolationLeavesTheQueueWhenItsOrderEnds
  TestEveryAdapterCountsTheWaitForACheckAsPartOfTheOrder
  TestNoAdapterHandsOverAnOrderThatIsAlreadyCanceled
  TestEveryAdapterUsesOnlyTheIdentityFromCore
  TestEveryAdapterIsTriedBeforeItIsReady
  TestCompiledNodeConnectsToolsToASandboxedACPAgent
  TestProbeAcceptsAConfinedClient
  TestProbeNamesASingleHole
  TestProbeReportsABackgroundProcessThatDoesNothingForAWhile
  TestTheBackgroundProcessOfACheckEndsWithIt
  TestProbeAcceptsEmptyPlaceholdersOfPrivateFiles
  TestProbeReportsReadablePrivateFiles
  TestProbeSetsAcceptedWeaknessesApart
  TestStartupCheckRunsTheRealToolSandbox
  TestStartupCheckRequiresTheClientToEnd
  TestStartupCheckAcceptsEveryChoiceOfClaudeTools
  TestSharedTemporaryDirectoriesCannotBeGranted
  TestStartupCheckKnowsTheCertificatesOfTheCodexProxy
  TestStartupCheckWorksBesideAReadOnlyTemporaryDirectory
  TestOrdersShareTheCheckOfAnUpdatedClient
  TestTheStartupCheckNeverUsesTheSellersAccount
  TestNothingIsApprovedAfterACancellation
  TestMaintenanceLeavesEverythingElseUnchanged
  TestStartupCheckReportsWhatCodexCannotHideOnMacOS
  TestStartupCheckSaysThatClaudeUsedAnotherModelService
  TestStartupCheckNamesTheHole
  TestStartupCheckRefusesASharedTemporaryDirectory
  TestPrivateFilesOfTheNodeCannotBeGranted
  TestStartupCheckLooksForPrivateFilesOfTheNode
  TestPrivateFilesInSystemDirectoriesStopTheStart
  TestACheckThatEndsWhileItIsConfirmedDoesNotCount
  TestAClientThatIsReplacedDuringItsCheckDoesNotCount
  TestChangedClientIsCheckedAgainBeforeTheNextRun
  TestStartupCheckHasATimeLimit
  TestOrdersShareAFailedCheck
  TestAnOrderDoesNotFailBecauseOfAClientThatWasReplaced
  TestStartupCheckRefusesACodexConfigurationThatNeedsAWithheldKey
  TestIsolatedCodexReceivesItsGatewayKeyOutsideItsEnvironment
)
if [[ "$(uname -s)" == Darwin ]]; then
  required+=(
    TestMeterCountsNobodyElseWhenTheSessionIsGone
    TestAPolicyIsOnlyWrittenIntoTheFilePreparedForIt
    TestAProgramIsRecognizedAsSoonAsItEntersItsSandbox
    TestAProtectedSessionStopsNoOrderAndHidesNoFile
    TestTheNextOrderWorksWhateverACommandProtected
    TestHiddenEnvironmentStaysUsableButInvisibleToOtherPrograms
    TestCompiledNodeHidesItsSecretsFromOtherPrograms
    TestStartupCheckReportsAProxyPasswordThatCodexCannotHide
    TestStartupCheckTellsTheNodeWhatCodexCannotHide
  )
fi
required_subtests=(
  TestNativeClaudeMCPAuthenticationInstalledClient/claude
  TestInstalledClientsPassTheStartupCheck/codex
  TestInstalledClientsPassTheStartupCheck/claude
  TestInstalledClientsFailTheStartupCheckWithAWeakenedSandbox/codex
  TestInstalledClientsFailTheStartupCheckWithAWeakenedSandbox/claude
  TestInstalledAgentsWorkInTheSandbox/gemini
  TestInstalledClientsEndAfterTheirNodeWasKilled/codex
  TestInstalledClientsEndAfterTheirNodeWasKilled/claude
  TestInstalledClientsEndAfterTheirNodeWasKilled/gemini
  TestSelectedToolsReachTheAgent/isolated
  TestEveryAdapterReportsResultsTheSameWay/codex
  TestEveryAdapterReportsResultsTheSameWay/claude
  TestEveryAdapterReportsResultsTheSameWay/acp
  TestEveryAdapterIsTriedBeforeItIsReady/codex
  TestEveryAdapterIsTriedBeforeItIsReady/claude
  TestEveryAdapterIsTriedBeforeItIsReady/acp
)
for name in "${required[@]}"; do
  if ! grep -q "^--- PASS: $name " "$native_test_log" || grep -Eq -- "--- SKIP: $name([ /]|\$)" "$native_test_log"; then
    echo "$name must run and pass." >&2
    exit 1
  fi
done
for name in "${required_subtests[@]}"; do
  if ! grep -q "^[[:space:]]*--- PASS: $name " "$native_test_log"; then
    echo "$name must run and pass." >&2
    exit 1
  fi
done
