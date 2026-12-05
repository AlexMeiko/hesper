import { StepCompletion, StepOutcome, type MigrationReport, type MigrationStepResult } from '@/api/types'
import { t } from '@/i18n'

// Step numbers shown to the user start at 1; reports carry 0-based indexes.
export const stepNumber = (index: number) => index + 1

/**
 * Words the removal summary of a PostgreSQL DROP report, for example
 * "3 个目标已确认删除。1 个显式删除步骤成功，另 2 个目标随步骤 1 删除". The backend counts each target once, from one
 * removal record per original object, whatever the outcome of the target's own step. Reports without a summary
 * (other operations) and reports that removed nothing give null: nothing is claimed about where a removal came from.
 */
export function describeRemoval(report: MigrationReport | null | undefined): string | null {
  const removal = report?.removal
  if (!removal || removal.targets === 0) return null
  const summary = t('wb.cleanupReport.removalSummary', {
    targets: removal.targets,
    explicitSteps: removal.explicitSteps,
  })
  const cascaded = removal.cascaded ?? []
  if (cascaded.length > 0) {
    const cascadedText = cascaded
      .map((g) => t('wb.cleanupReport.removalCascadedItem', { count: g.count, step: stepNumber(g.byStep) }))
      .join(t('wb.cleanupReport.removalCascadedSep'))
    return t('wb.cleanupReport.removalSummaryWithCascaded', { summary, cascaded: cascadedText })
  }
  return summary
}

// Whether a step of the report removed targets of other steps: then counting executed steps would mislead.
export function hasCascadedRemoval(report: MigrationReport | null | undefined): boolean {
  return (report?.removal?.cascaded ?? []).length > 0
}

/**
 * Explains, for one step, where the removal of its targets came from, from the records the backend allocated to
 * the step: an applied step whose targets earlier steps removed, an explicit step that also removed selected
 * targets of later steps, or a step that failed or did not run with part or all of its targets removed by an
 * earlier step, where each name is accounted for. null when there is nothing to add to the outcome.
 */
export function describeStepCompletion(step: MigrationStepResult): string | null {
  const removedBy = new Map((step.cascaded ?? []).map((c) => [c.target, c.byStep]))
  if (step.outcome === StepOutcome.StepApplied && step.completion === StepCompletion.CompletionCascaded) {
    const list = [...removedBy]
      .map(([target, by]) => t('wb.cleanupReport.targetDroppedByStep', { target, step: stepNumber(by) }))
      .join(t('wb.common.reasonSep'))
    return t('wb.cleanupReport.stepCascadedNoStmt', { list })
  }
  if (step.outcome === StepOutcome.StepApplied && step.completion === StepCompletion.CompletionExplicit) {
    const also = (step.alsoRemoved ?? []).map((r) =>
      t('wb.cleanupReport.alsoRemovedItem', { target: r.target, step: stepNumber(r.step) }),
    )
    return also.length > 0
      ? t('wb.cleanupReport.stepExplicitAlsoRemoved', { targets: also.join(t('wb.common.listSep')) })
      : t('wb.cleanupReport.stepExplicitSucceeded')
  }
  if (removedBy.size > 0) {
    // Only steps that sent nothing get here: a removed target stops the step before any statement.
    return (step.targets ?? [])
      .map((target) => {
        const by = removedBy.get(target)
        return by === undefined
          ? t('wb.cleanupReport.targetNotRunUnverified', { target })
          : t('wb.cleanupReport.targetDroppedByStep', { target, step: stepNumber(by) })
      })
      .join(t('wb.common.reasonSep'))
  }
  return null
}
