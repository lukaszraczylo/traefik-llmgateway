import { describe, expect, it } from 'vitest'

// An unimported component renders as an unknown element: no build error, no styling, no behaviour.
const sources = import.meta.glob<string>('/src/**/*.vue', { query: '?raw', import: 'default', eager: true })

// Registered globally in main.ts, or built into Vue.
const GLOBAL = new Set(['FontAwesomeIcon', 'Transition', 'TransitionGroup', 'Teleport', 'KeepAlive', 'Suspense'])

function missingImports(source: string): string[] {
  const script = [...source.matchAll(/<script[^>]*>([\s\S]*?)<\/script>/g)].map((m) => m[1]).join('\n')
  const imported = new Set<string>()
  for (const m of script.matchAll(/^import\s+(?!type\b)([\s\S]*?)\s+from\s+['"]/gm)) {
    for (const name of m[1].match(/\w+/g) ?? []) imported.add(name)
  }
  const template = source.slice(source.search(/^<template/m)).replace(/<!--[\s\S]*?-->/g, '')
  const generics = new Set((source.match(/generic="([^"]*)"/)?.[1].match(/\w+/g)) ?? [])
  const used = new Set([...template.matchAll(/<([A-Z]\w*)/g)].map((m) => m[1]))
  return [...used].filter((name) => !imported.has(name) && !GLOBAL.has(name) && !generics.has(name))
}

describe('component imports', () => {
  it('finds a component that is used and not imported', () => {
    expect(missingImports('<script setup lang="ts">\nimport { Card } from "x"\n</script>\n<template>\n  <Card><Button /></Card>\n</template>')).toEqual(['Button'])
  })

  it('every component used in a template is imported', () => {
    const missing = Object.entries(sources).flatMap(([file, source]) => missingImports(source).map((name) => `${file}: ${name}`))
    expect(Object.keys(sources).length).toBeGreaterThan(20)
    expect(missing).toEqual([])
  })
})
