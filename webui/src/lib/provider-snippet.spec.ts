import { describe, expect, it } from 'vitest'

import { isSecretRef, mayBecomeSecretRef, providerSnippet, validateProvider } from './snippets'
import type { ProviderInput } from './snippets'

const input: ProviderInput = { type: 'openai', baseUrl: '', apiKey: '', discovery: false, models: [] }

describe('secret references', () => {
  it('accepts env: and file: references', () => {
    for (const ref of ['env:OPENAI_API_KEY', 'file:/run/secrets/openai']) expect(isSecretRef(ref)).toBe(true)
  })

  it('refuses a plain secret and a half reference', () => {
    for (const value of ['sk-abc123', 'env:', 'file:', 'env:sk-abc', 'file:sk-abc', 'Bearer x', '']) expect(isSecretRef(value)).toBe(false)
  })

  it('lets a reference be typed one character at a time', () => {
    for (const ref of ['env:OPENAI_API_KEY', 'file:/run/secrets/openai']) {
      for (let i = 0; i <= ref.length; i++) expect(mayBecomeSecretRef(ref.slice(0, i)), ref.slice(0, i)).toBe(true)
    }
  })

  it('refuses text that cannot become a reference', () => {
    for (const value of ['s', 'sk-abc123', 'env:sk-abc', 'file:sk-abc', 'AIzaSyExample']) expect(mayBecomeSecretRef(value)).toBe(false)
  })
})

describe('providerSnippet', () => {
  it('emits only the type when nothing else is set', () => {
    expect(providerSnippet('local', input)).toBe(['spec:', '  plugin:', '    llmgateway:', '      providers:', '        local:', '          type: openai'].join('\n'))
  })

  it('emits base URL, key reference, discovery and models', () => {
    const snippet = providerSnippet('gx', { ...input, baseUrl: 'https://gx.example/v1', apiKey: 'env:GX_KEY', discovery: true, models: ['a', 'org/b'] })
    expect(snippet).toContain('baseUrl: "https://gx.example/v1"')
    expect(snippet).toContain('apiKey: "env:GX_KEY"')
    expect(snippet).toContain('discovery: true')
    expect(snippet).toContain('models: [a, "org/b"]')
  })

  it('never emits a plain secret', () => {
    expect(providerSnippet('gx', { ...input, apiKey: 'sk-abc123' })).not.toContain('sk-abc123')
  })
})

describe('validateProvider', () => {
  it('accepts a keyless openai provider', () => {
    expect(validateProvider('local', input, [])).toEqual([])
  })

  it.each(['v1', 'mcp', 'a2a', 'admin', '.', '..', 'a b', 'a/b'])('refuses the name %s', (name) => {
    expect(validateProvider(name, input, [])).not.toEqual([])
  })

  it('refuses a name that is already configured', () => {
    expect(validateProvider('openai', input, ['openai'])[0]).toContain('already configured')
  })

  it.each(['anthropic', 'gemini'] as const)('needs a key reference for %s', (type) => {
    expect(validateProvider('p', { ...input, type }, [])).not.toEqual([])
    expect(validateProvider('p', { ...input, type, apiKey: 'env:K' }, [])).toEqual([])
  })

  it.each(['ftp://h', 'h.example', 'https://u:p@h', 'https://h?key=abc', 'https://h#x'])('refuses the base URL %s without echoing it', (baseUrl) => {
    const errors = validateProvider('p', { ...input, baseUrl }, [])
    expect(errors).toHaveLength(1)
    expect(errors[0]).not.toContain(baseUrl)
  })
})
