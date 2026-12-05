// Pure DTO types, enums, and stateless URL helpers re-exported without pulling in @wailsio/runtime.
// Components and pure utilities should import types/enums from here so unit tests
// and UI modules never initialize the Wails runtime or attempt localhost connections.
export * from '@bindings/hesper/internal/dto/models'

export type TableDesignMode = 'create' | 'alter'

export type SchemaDiffStatus =
  | 'identical'
  | 'only_in_source'
  | 'only_in_target'
  | 'modified'
  | 'unsupported'

export type SchemaDiffChangeKind = 'added' | 'removed' | 'modified'

export const SCHEMA_DIFF_STATUS = {
  Identical: 'identical',
  OnlyInSource: 'only_in_source',
  OnlyInTarget: 'only_in_target',
  Modified: 'modified',
  Unsupported: 'unsupported',
} as const

export const SCHEMA_DIFF_CHANGE = {
  Added: 'added',
  Removed: 'removed',
  Modified: 'modified',
} as const

export type ERCardinality = '1:1' | '1:N'

export const ER_CARDINALITY = {
  OneToOne: '1:1',
  OneToMany: '1:N',
} as const

export const UPDATE_DOWNLOAD_PROGRESS_EVENT = 'updater:progress' as const

export function streamUrl(ref: string, download = false): string {
  return `/stream/${encodeURIComponent(ref)}${download ? '?download=1' : ''}`
}
