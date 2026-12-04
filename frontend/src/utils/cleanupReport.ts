import { StepCompletion, StepOutcome, type MigrationReport, type MigrationStepResult } from '@/api/types'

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
  let text = `${removal.targets} 个目标已确认删除。${removal.explicitSteps} 个显式删除步骤成功`
  const cascaded = removal.cascaded ?? []
  if (cascaded.length > 0) {
    text += '，另 ' + cascaded.map((g) => `${g.count} 个目标随步骤 ${stepNumber(g.byStep)} 删除`).join('，')
  }
  return text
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
    const list = [...removedBy].map(([target, by]) => `${target} 已随步骤 ${stepNumber(by)} 删除`).join('；')
    return `原对象已由前序步骤连带删除：${list}。本步未发送语句`
  }
  if (step.outcome === StepOutcome.StepApplied && step.completion === StepCompletion.CompletionExplicit) {
    const also = (step.alsoRemoved ?? []).map((r) => `${r.target} (步骤 ${stepNumber(r.step)})`)
    return also.length > 0 ? `本步显式执行成功，同时删除了已选的 ${also.join('、')}` : '本步显式执行成功'
  }
  if (removedBy.size > 0) {
    // Only steps that sent nothing get here: a removed target stops the step before any statement.
    return (step.targets ?? [])
      .map((target) => {
        const by = removedBy.get(target)
        return by === undefined ? `${target} 本步未执行，现状未核实` : `${target} 已随步骤 ${stepNumber(by)} 删除`
      })
      .join('；')
  }
  return null
}
