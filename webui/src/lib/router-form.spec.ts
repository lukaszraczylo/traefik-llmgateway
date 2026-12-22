import { describe, expect, it } from 'vitest'

import { emptyRouterForm, retargetRouterForm, routerFormFromConfig, routerFormInput } from './router-form'
import { routerSnippet, validateRouter } from './snippets'

const config = {
  classifier: 'v2',
  defaultTier: 'mid',
  selection: 'adaptive',
  adaptive: { explorePct: 0 },
  session: { enabled: true, ttlSeconds: 900 },
  calibration: { mode: 'shadow', maxLower: 80 },
  decision: { provider: 'gx10', mode: 'live', band: 0 },
  intentTiers: { debug: 'high' },
  weights: { code: 0 },
  reasoningHints: false,
  askStripTags: ['system-reminder'],
  tiers: [
    { name: 'low', minScore: 0, models: ['a/1'] },
    { name: 'mid', minScore: 200, models: ['a/2'] },
    { name: 'high', minScore: 500, models: ['a/3', 'a/4'] },
    { name: 'max', minScore: 800, models: ['a/5'] },
  ],
  keywordRules: [
    { tier: 'high', keywords: ['prove', 'design, then build'] },
    { tier: 'max', keywords: ['audit'] },
  ],
}

const emit = (form: ReturnType<typeof routerFormFromConfig>) => routerSnippet('auto', routerFormInput(form))

describe('routerFormFromConfig', () => {
  it('prefills every tier and keyword rule', () => {
    const form = routerFormFromConfig(config)
    expect(form.tiers.map((t) => [t.name, t.minScore, t.models])).toEqual([
      ['low', '0', 'a/1'],
      ['mid', '200', 'a/2'],
      ['high', '500', 'a/3, a/4'],
      ['max', '800', 'a/5'],
    ])
    expect(form.rules.map((r) => r.tier)).toEqual(['high', 'max'])
    expect(form.selection).toBe('adaptive')
    expect(validateRouter(routerFormInput(form))).toEqual([])
  })

  it('keeps every key the form does not edit', () => {
    const out = emit(routerFormFromConfig(config))
    for (const line of [
      'classifier: v2',
      'defaultTier: mid',
      'selection: adaptive',
      'explorePct: 0',
      'ttlSeconds: 900',
      'mode: shadow',
      'maxLower: 80',
      'provider: gx10',
      'band: 0',
      'debug: high',
      'code: 0',
      'reasoningHints: false',
      'askStripTags: [system-reminder]',
      '"name":"max"',
      '"keywords":["prove","design, then build"]',
      '"keywords":["audit"]',
    ])
      expect(out).toContain(line)
  })

  it('writes an edit and drops a removed rule and a default value', () => {
    const form = routerFormFromConfig({ ...config, maxAttempts: 2, contextEscalation: false })
    form.tiers[1].minScore = '250'
    form.rules = []
    form.selection = 'ordered'
    form.maxAttempts = ''
    form.contextEscalation = true
    const out = emit(form)
    expect(out).toContain('"minScore":250')
    for (const key of ['keywordRules', 'selection:', 'maxAttempts', 'contextEscalation']) expect(out).not.toContain(key)
    expect(out).toContain('session:')
  })

  it('edits a router declared with models, without adding tiers', () => {
    const form = routerFormFromConfig({ models: ['a/1', 'b/1'], maxAttempts: 2 })
    expect(form.pool).toBe(true)
    expect(form.selection).toBe('balanced')
    expect(validateRouter(routerFormInput(form))).toEqual([])
    const out = emit(form)
    expect(out).toContain('models: ["a/1", "b/1"]')
    expect(out).not.toContain('tiers')
    expect(out).not.toContain('selection')
  })

  it('rejects a removed tier that another key still names', () => {
    const form = routerFormFromConfig(config)
    form.tiers.splice(1, 1)
    form.tiers.splice(1, 1)
    const errors = validateRouter(routerFormInput(form)).join(' ')
    expect(errors).toContain('defaultTier "mid"')
    expect(errors).toContain('intentTiers.debug "high"')
  })

  it('does not silently drop a tier row that has models but no name', () => {
    const form = emptyRouterForm()
    form.tiers[0].models = 'a/1'
    expect(validateRouter(routerFormInput(form)).join(' ')).toContain('Every tier with a score or models needs a name')
  })
})

describe('retargetRouterForm', () => {
  const blank = () => ({ form: emptyRouterForm(), draft: null })

  it('starts from the settings of an existing router', () => {
    const next = retargetRouterForm(blank(), config)
    expect(emit(next.form)).toBe(emit(routerFormFromConfig(config)))
  })

  it('restores what was typed when the name stops matching', () => {
    const start = blank()
    start.form.tiers[0].name = 'typed'
    const other = retargetRouterForm(retargetRouterForm(start, config), { models: ['a/1'] })
    expect(other.form.pool).toBe(true)
    expect(retargetRouterForm(other, undefined)).toEqual({ form: start.form, draft: null })
  })

  it('keeps the form for a new name', () => {
    const start = blank()
    expect(retargetRouterForm(start, undefined)).toBe(start)
  })
})
