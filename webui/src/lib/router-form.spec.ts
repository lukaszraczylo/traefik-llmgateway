import { describe, expect, it } from 'vitest'

import { emptyRouterForm, retargetRouterForm, routerFormFromConfig, routerFormInput } from './router-form'
import { routerSnippet, validateRouter } from './snippets'

const config = {
  classifier: 'v2',
  defaultTier: 'mid',
  selection: 'adaptive',
  adaptive: { explorePct: 0, loopAffinity: false },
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
      'loopAffinity: false',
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

describe('classifier and session keys', () => {
  const emitted = (edit: (form: ReturnType<typeof routerFormFromConfig>) => void, base: Record<string, unknown> = config) => {
    const form = routerFormFromConfig(base)
    edit(form)
    return emit(form)
  }

  it('prefills the defaults of absent keys', () => {
    const form = routerFormFromConfig(config)
    expect([form.askTextTail, form.toolFailAnchored, form.capCutNeutral, form.firstOutputSignal, form.firstOutputDeadline, form.pinIgnoresMargin, form.targetTopShare, form.shadowClassifier]).toEqual([true, true, true, true, false, true, '', ''])
  })

  it('keeps the set values', () => {
    const base = { ...config, askTextTail: false, toolFailAnchored: false, capCutNeutral: false, firstOutputSignal: false, firstOutputDeadline: true, targetTopShare: 20, shadowClassifier: 'off', session: { enabled: true, pinIgnoresMargin: false } }
    const out = emitted(() => {}, base)
    for (const line of ['askTextTail: false', 'toolFailAnchored: false', 'capCutNeutral: false', 'firstOutputSignal: false', 'firstOutputDeadline: true', 'targetTopShare: 20', 'shadowClassifier: "off"', 'pinIgnoresMargin: false']) expect(out.replace(/: off\b/, ': "off"')).toContain(line)
  })

  it('adds no key for an untouched form', () => {
    const out = emitted(() => {})
    for (const key of ['askTextTail', 'toolFailAnchored', 'capCutNeutral', 'firstOutputSignal', 'firstOutputDeadline', 'pinIgnoresMargin', 'targetTopShare', 'shadowClassifier']) expect(out).not.toContain(key)
  })

  it('writes each edit and keeps the other session keys', () => {
    const out = emitted((form) => {
      form.askTextTail = false
      form.toolFailAnchored = false
      form.capCutNeutral = false
      form.firstOutputSignal = false
      form.firstOutputDeadline = true
      form.pinIgnoresMargin = false
      form.targetTopShare = '15'
      form.shadowClassifier = 'v3'
    })
    for (const line of ['askTextTail: false', 'toolFailAnchored: false', 'capCutNeutral: false', 'firstOutputSignal: false', 'firstOutputDeadline: true', 'pinIgnoresMargin: false', 'targetTopShare: 15', 'shadowClassifier: v3', 'ttlSeconds: 900']) expect(out).toContain(line)
  })

  it('writes the default back and removes a cleared value', () => {
    const base = { ...config, askTextTail: false, targetTopShare: 20, shadowClassifier: 'v2', session: { enabled: true, pinIgnoresMargin: false } }
    const out = emitted((form) => {
      form.askTextTail = true
      form.pinIgnoresMargin = true
      form.targetTopShare = ''
      form.shadowClassifier = ''
    }, base)
    for (const line of ['askTextTail: true', 'pinIgnoresMargin: true']) expect(out).toContain(line)
    for (const key of ['targetTopShare', 'shadowClassifier']) expect(out).not.toContain(key)
  })

  it('refuses a top share that the gateway refuses', () => {
    const errors = (share: string, classifier = 'v2') => {
      const form = routerFormFromConfig({ ...config, classifier })
      form.targetTopShare = share
      return validateRouter(routerFormInput(form))
    }
    expect(errors('99')).toEqual([])
    expect(errors('100')).toHaveLength(1)
    expect(errors('1.5')).toHaveLength(1)
    expect(errors('10', 'v1')).toHaveLength(1)
  })
})
