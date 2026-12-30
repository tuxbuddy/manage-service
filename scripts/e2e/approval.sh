#!/usr/bin/env bash
# Isolated Go fixtures only. No external database, node or OS operations.
set -euo pipefail
cd "$(dirname "$0")/../.."
export GOWORK=off
go test -count=1 -v -run '^Test(B06.*|GrantConsumeLifecycle|ConsumeExpired|RefundRestoresCredential|ParamsHashCanonical|CoverageMetrics|CreateRejectionsAudited|HighRiskRequiresSuperAdmin|ApprovalCredentialOneTimeAndParamsBinding|RequiredCapabilityNodeRejectEndToEnd|LeaseExpiryReconcileToFailed|LateReportConvergesUnknown|NormalizeTargetReportStatus|RunScopesAgentsByProjectAndMaintainer|ReportDeniedIsTerminalFailedWithReason|TerminalOwnerAuthz|SameContentDeduplicatesWithinScopeOnly|FixPlanAndRemediate|ScanDisabledByDefault|TriggerScanGated|TargetVerificationEndToEnd|AlertEvidenceReplay|RevokedMemberCannotReadOrRetry|StandaloneDiagnosisMustMatchEvidenceTarget|RepeatedMetricKeepsDistinctObservations|AuditRequestIDPropagatesFromHeader|AuditHTTPActorAndSemanticAction|AuditServiceIdentityPerSource|DiagnosisAgentEndpointsFullChain|DiagnosisAgentEndpointsMainListenerShape)$' \
  ./internal/app/{approval,diagnosis,ops,command,terminal,artifact,vuln,baseline,verify} \
  ./internal/transport/http/{middleware,parity}
