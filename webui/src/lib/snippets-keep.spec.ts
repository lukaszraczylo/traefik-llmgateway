import { describe, expect, it } from 'vitest'
import { parse } from 'yaml'

import {
  emptiedGrants,
  groupGrantSnippet,
  groupLimitsSnippet,
  groupMemberLimitsSnippet,
  limitsFromForm,
  limitsToForm,
  listValue,
  modelMetaSnippet,
  pricingSnippet,
  userGrantJsonFragment,
  userLimitsJsonFragment,
  validateRouter,
} from './snippets'

type Obj = Record<string, unknown>

// YAML 1.1 reads off and yes as booleans, so an unquoted string shows up here.
const root = (snippet: string): Obj => (parse(snippet, { version: '1.1' }) as { spec: { plugin: { llmgateway: Obj } } }).spec.plugin.llmgateway
const group = (snippet: string): Obj => (root(snippet).groups as Record<string, Obj>).eng
const NESTED = { a: { b: [0, false, 'off', 'yes', '1e3', 'x,y'] } }

const GROUP: Obj = {
  providers: ['gx10', 'off'],
  models: ['a,b', 'yes', '1e3'],
  mcpServers: ['fetch'],
  mcpTools: { fetch: ['get,all'], 'off': [] },
  cache: false,
  cacheTTL: '1e3',
  limits: { requestsPerDay: 0, pacing: { startPct: 80, maxDelay: '10s' } },
  future: NESTED,
}

const same = (grant: Obj) => ({
  providers: listValue((grant.providers as string[]).join(', '), grant.providers as string[]),
  models: listValue((grant.models as string[]).join(', '), grant.models as string[]),
  mcpServers: grant.mcpServers as string[],
  agents: [] as string[],
})

describe('group grant of a restricted group', () => {
  it('never writes an empty list for a list the operator did not touch', () => {
    const out = group(groupGrantSnippet('eng', { ...same(GROUP), models: ['a,b'] }, GROUP))
    expect(out.providers).toEqual(['gx10', 'off'])
    expect(out.mcpServers).toEqual(['fetch'])
    expect(out).toEqual({ ...GROUP, models: ['a,b'] })
    expect(emptiedGrants({ ...same(GROUP), models: ['a,b'] }, GROUP)).toEqual([])
  })

  it('keeps an explicit empty list, and warns only for a list the edit empties', () => {
    const base = { providers: ['gx10'], agents: [] }
    const grant = { providers: [], models: [], mcpServers: [], agents: [] }
    expect(group(groupGrantSnippet('eng', grant, base))).toEqual({ providers: [], agents: [] })
    expect(emptiedGrants(grant, base)).toEqual(['providers'])
  })

  it('warns for every empty list of a new group', () => {
    expect(emptiedGrants({ providers: ['gx10'], models: [], mcpServers: [], agents: [] }, undefined)).toEqual(['models', 'mcpServers', 'agents'])
  })
})

const LIMITS: Obj = { requestsPerMinute: 30, requestsPerDay: 0, costPerDayUSD: 1.5, pacing: { startPct: 80, maxDelay: '10s' }, future: NESTED }

function edited(change: Partial<ReturnType<typeof limitsToForm>>) {
  return limitsFromForm({ ...limitsToForm(LIMITS), ...change }, LIMITS)
}

describe('limits snippets keep the limits the operator did not touch', () => {
  it('group limits', () => {
    const out = group(groupLimitsSnippet('eng', edited({ requestsPerMinute: '60' }), LIMITS))
    expect(out.limits).toEqual({ ...LIMITS, requestsPerMinute: 60 })
  })

  it('member limits, with a cleared limit gone', () => {
    const out = group(groupMemberLimitsSnippet('eng', edited({ requestsPerMinute: '' }), LIMITS))
    const { requestsPerMinute: _gone, ...rest } = LIMITS
    expect(out.memberLimits).toEqual(rest)
  })

  it('user limits', () => {
    const out = parse(`{${userLimitsJsonFragment(edited({ costPerDayUSD: '2' }), LIMITS)}}`) as Obj
    expect(out.limits).toEqual({ ...LIMITS, costPerDayUSD: 2 })
  })

  it('writes an empty block when every limit is cleared', () => {
    const base = { requestsPerDay: 5 }
    expect(group(groupLimitsSnippet('eng', limitsFromForm(limitsToForm(undefined), base), base)).limits).toEqual({})
  })
})

describe('user personal grant', () => {
  it('keeps the untouched list and writes an emptied one', () => {
    const base = { providers: ['gx10', 'a,b'], models: ['off'] }
    const out = JSON.parse(`{${userGrantJsonFragment({ providers: base.providers, models: [] }, base)}}`) as Obj
    expect(out).toEqual({ providers: base.providers, models: [] })
  })
})

describe('price and model entries keep their other keys', () => {
  const price: Obj = { inputPerM: 1, outputPerM: 2, cachedInputPerM: 0, cacheWritePerM: 0.5, cacheWrite1hPerM: 3, note: 'off', future: NESTED }

  it('pricing', () => {
    const out = root(pricingSnippet('a,b/m', { inputPerM: 4, outputPerM: 2 }, price)).pricing as Obj
    expect(out['a,b/m']).toEqual({ ...price, inputPerM: 4 })
  })

  const meta: Obj = { contextTokens: 100, vision: false, inputCostPerMTokMicroUsd: 7, outputCostPerMTokMicroUsd: 0, free: false, tag: '1e3', future: NESTED }

  it('modelMeta', () => {
    const out = root(modelMetaSnippet('p/yes', { contextTokens: 200 }, meta)).modelMeta as Obj
    expect(out['p/yes']).toEqual({ ...meta, contextTokens: 200 })
  })

  it('modelMeta drops what the operator cleared', () => {
    const out = root(modelMetaSnippet('p/m', {}, { contextTokens: 5, free: true, vision: false })).modelMeta as Obj
    expect(out['p/m']).toEqual({ vision: false })
  })
})

describe('listValue', () => {
  const original = ['a,b', 'c', 'find x, then fix']
  it('keeps an untouched entry whole when another entry changes', () => {
    expect(listValue('a,b, d, find x, then fix', original)).toEqual(['a,b', 'd', 'find x, then fix'])
    expect(listValue('a,b, c, find x, then fix, e', original)).toEqual([...original, 'e'])
  })
  it('splits an entry the operator edited', () => {
    expect(listValue('a,bb', original)).toEqual(['a', 'bb'])
  })
})

describe('validateRouter shadow settings', () => {
  const router = (base: Obj) => ({
    base,
    tiers: [{ name: 's', minScore: 0, models: ['p/a'] }],
    keywordRules: [],
    selection: 'ordered' as const,
    maxAttempts: 0,
    contextEscalation: true,
  })
  it.each(['v2', 'v3'])('refuses shadowWeights with shadowClassifier %s', (shadowClassifier) => {
    expect(validateRouter(router({ shadowWeights: {}, shadowClassifier })).join()).toContain('cannot both be set')
  })
  it('accepts either one alone', () => {
    expect(validateRouter(router({ shadowWeights: {}, shadowClassifier: 'off' }))).toEqual([])
    expect(validateRouter(router({ shadowClassifier: 'v2' }))).toEqual([])
  })
})
