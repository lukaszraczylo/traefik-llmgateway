// Pure join and ordering for pricing health: served models against the catalog, unpriced first.
import type { AdminCatalogModel, AdminUsageModelEntry, PriceSource } from '@/types/api'

/**
 * A served model joined with its catalog entry. priceSource is the billing truth; the ranking's `free`
 * flag is display only.
 */
export interface PricingHealthRow {
  id: string
  priceSource: PriceSource
  displayFree: boolean
  requests: number
  tokensIn: number
  tokensOut: number
  costMicroUsd: number
  contextTokens?: number
  inputPerMTokUsd?: number
  outputPerMTokUsd?: number
  aliases?: string[]
}

/**
 * Joins by canonical id. An id missing from the catalog (removed, or not loaded yet) is skipped, not
 * shown as unpriced.
 */
export function joinPricingHealth(models: AdminUsageModelEntry[], catalog: Map<string, AdminCatalogModel>): PricingHealthRow[] {
  const rows: PricingHealthRow[] = []
  for (const m of models) {
    const cat = catalog.get(m.id)
    if (!cat) continue
    rows.push({
      id: m.id,
      priceSource: cat.priceSource,
      displayFree: cat.displayFree ?? false,
      requests: m.requests ?? 0,
      tokensIn: m.tokensIn ?? 0,
      tokensOut: m.tokensOut ?? 0,
      costMicroUsd: m.costMicroUsd ?? 0,
      contextTokens: cat.contextTokens,
      inputPerMTokUsd: cat.inputPerMTokUsd,
      outputPerMTokUsd: cat.outputPerMTokUsd,
      aliases: cat.aliases,
    })
  }
  return rows
}

/** 'unpriced' first because it needs action; 'free' last. */
const PRICING_HEALTH_SOURCE_RANK: Record<PriceSource, number> = {
  unpriced: 0,
  override: 1,
  builtin: 2,
  litellm: 3,
  free: 4,
}

/** By source rank, then requests descending. Returns a new array. */
export function pricingHealthOrder(rows: PricingHealthRow[]): PricingHealthRow[] {
  return [...rows].sort((a, b) => {
    const bySource = PRICING_HEALTH_SOURCE_RANK[a.priceSource] - PRICING_HEALTH_SOURCE_RANK[b.priceSource]
    if (bySource !== 0) return bySource
    return b.requests - a.requests
  })
}
