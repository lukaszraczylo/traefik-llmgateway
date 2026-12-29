import type { AdminCatalogResponse, AdminPerfResponse, AdminUsageModelsResponse, PriceSource } from '@/types/api'

/**
 * One Models page row: the catalog joined with the usage ranking and fleet performance. The catalog
 * drives the rows. Both other responses are capped by the server, so a missing model reads as zero.
 */
export interface ModelCatalogRow {
  /** Canonical "provider/model" — the join key across all three source responses. */
  id: string
  /** The bare upstream model id, without the provider prefix (AdminCatalogModel.model). */
  model: string
  providerName: string
  /** AdminCatalogModel.kind — '' when the model has none. */
  kind: string
  /** AdminCatalogModel.endpoint — a pathBaseUrls pseudo-model: no price, no context. */
  endpoint: boolean
  contextTokens?: number
  inputPerMTokUsd?: number
  outputPerMTokUsd?: number
  priceSource: PriceSource
  /** True for a ':free' suffix model — display-only; priceSource carries the real billing truth regardless (types/api.ts's own AdminCatalogModel doc comment). */
  displayFree?: boolean
  aliases: string[]
  /** Smart routers that target this model. */
  routers?: string[]
  /** False when the range ranking (capped by the server) has no entry: requests is then 0 by absence, not a measured zero. */
  ranked?: boolean
  requests: number
  tokensIn: number
  tokensOut: number
  costMicroUsd: number
  /** Detail-only; undefined when the backend omits it. */
  promptCacheReadTokens?: number
  promptCacheWriteTokens?: number
  promptCacheSavedMicroUsd?: number
  p50Ms?: number
  p95Ms?: number
  attempts: number
  failures: number
}

/** Joins the three responses by canonical id. */
export function buildModelCatalogRows(
  catalog: AdminCatalogResponse,
  ranking: AdminUsageModelsResponse,
  perf: AdminPerfResponse,
): ModelCatalogRow[] {
  const rankingById = new Map(ranking.models.map((m) => [m.id, m]))
  // A ranking without detail carries only `value`, which is the request count when ranked by req.
  const valueIsRequests = ranking.metric === 'req'
  const perfById = new Map((perf.rows ?? []).map((r) => [r.id, r]))

  const rows: ModelCatalogRow[] = []
  for (const provider of catalog.providers) {
    for (const m of provider.models) {
      const usage = rankingById.get(m.id)
      const perfRow = perfById.get(m.id)
      rows.push({
        id: m.id,
        model: m.model,
        providerName: provider.name,
        kind: m.kind ?? '',
        endpoint: m.endpoint ?? false,
        contextTokens: m.contextTokens,
        inputPerMTokUsd: m.inputPerMTokUsd,
        outputPerMTokUsd: m.outputPerMTokUsd,
        priceSource: m.priceSource,
        displayFree: m.displayFree,
        aliases: m.aliases ?? [],
        routers: m.routers ?? [],
        ranked: usage !== undefined,
        requests: usage?.requests ?? (valueIsRequests ? usage?.value : undefined) ?? 0,
        tokensIn: usage?.tokensIn ?? 0,
        tokensOut: usage?.tokensOut ?? 0,
        costMicroUsd: usage?.costMicroUsd ?? 0,
        promptCacheReadTokens: usage?.promptCacheReadTokens,
        promptCacheWriteTokens: usage?.promptCacheWriteTokens,
        promptCacheSavedMicroUsd: usage?.promptCacheSavedMicroUsd,
        p50Ms: perfRow?.p50Ms,
        p95Ms: perfRow?.p95Ms,
        attempts: perfRow?.attempts ?? 0,
        failures: perfRow?.failures ?? 0,
      })
    }
  }
  return rows
}
