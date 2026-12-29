// A small deterministic YAML emitter for the redacted config view and the helper snippets. It covers only
// this config's shape: no anchors, multiline scalars or comments, and no arrays of objects.

export type YamlPrimitive = string | number | boolean | null

/** An `undefined` map value drops the key, like Go omitempty. */
export type YamlValue = YamlPrimitive | YamlValue[] | { [key: string]: YamlValue | undefined }

const INDENT_UNIT = '  '

/**
 * The only strings written unquoted, as key or value, block or flow. Everything else is quoted, including
 * "/" (so every "provider/model" id) and flow characters anywhere: a glob such as gpt-[45]* breaks a flow
 * list.
 */
const SAFE_UNQUOTED_PATTERN = /^[A-Za-z_][A-Za-z0-9._-]*$/

/** Plain words that YAML 1.1 reads as a boolean or null; matched case-insensitively. */
const RESERVED_WORDS = new Set(['true', 'false', 'yes', 'no', 'y', 'n', 'on', 'off', 'null', 'nil', 'nan', 'inf'])

/** Numbers and dates fail SAFE_UNQUOTED_PATTERN, so only the reserved words need a second check. */
function needsQuoting(s: string): boolean {
  if (!SAFE_UNQUOTED_PATTERN.test(s)) return true
  return RESERVED_WORDS.has(s.toLowerCase())
}

export function yamlKeyNeedsQuoting(key: string): boolean {
  return needsQuoting(key)
}

/**
 * Characters that JSON.stringify leaves literal but YAML scanners reject or treat as line breaks: DEL,
 * the C1 range (includes NEL), U+2028 and U+2029.
 */
const YAML_UNSAFE_CONTROL_PATTERN = new RegExp(
  '[\\u007f\\u0080-\\u009f' + String.fromCharCode(0x2028) + String.fromCharCode(0x2029) + ']',
  'g',
)

/** Escapes those characters as \xHH or \uHHHH inside an already quoted string. */
function escapeYamlUnsafeControls(quoted: string): string {
  return quoted.replace(YAML_UNSAFE_CONTROL_PATTERN, (ch) => {
    const code = ch.codePointAt(0) as number
    return code <= 0xff ? `\\x${code.toString(16).padStart(2, '0')}` : `\\u${code.toString(16).padStart(4, '0')}`
  })
}

/** emitYamlKey renders one mapping key — quoted (JSON-style, valid YAML double-quoting) only when yamlKeyNeedsQuoting says so, plain otherwise. */
export function emitYamlKey(key: string): string {
  return yamlKeyNeedsQuoting(key) ? escapeYamlUnsafeControls(JSON.stringify(key)) : key
}

/** YAML 1.2 float forms: String(NaN) would read as a string. */
function yamlNumber(n: number): string {
  if (Number.isNaN(n)) return '.nan'
  if (n === Infinity) return '.inf'
  if (n === -Infinity) return '-.inf'
  return String(n)
}

/** Only strings need quoting. */
export function emitYamlScalar(value: YamlPrimitive): string {
  if (value === null) return 'null'
  if (typeof value === 'number') return yamlNumber(value)
  if (typeof value === 'boolean') return String(value)
  return needsQuoting(value) ? escapeYamlUnsafeControls(JSON.stringify(value)) : value
}

/** emitYamlFlowList renders a primitive list as one flow-style line — "[]" empty, "[a, b, c]" otherwise — matching the production file's own short-list convention (middleware.yaml: `providers: []`, `models: ["qwen3.8-max", "qwen3.8-flash"]`). */
export function emitYamlFlowList(values: YamlValue[]): string {
  if (values.length === 0) return '[]'
  return `[${values.map(emitYamlFlow).join(', ')}]`
}

function emitYamlFlow(value: YamlValue): string {
  if (isPrimitive(value)) return emitYamlScalar(value)
  if (Array.isArray(value)) return emitYamlFlowList(value)
  return emitYamlFlowMap(Object.entries(value))
}

/** emitYamlFlowMap renders a map as one flow-style line — "{}" empty, "{ k: v, k2: v2 }" otherwise (note the padding spaces inside the braces) — matching modelMeta's own production convention (`{ free: true }`, `{ contextTokens: 16384, free: true }`). */
export function emitYamlFlowMap(entries: [string, YamlValue | undefined][]): string {
  const parts = entries.flatMap(([k, v]) => (v === undefined ? [] : [`${emitYamlKey(k)}: ${emitYamlFlow(v)}`]))
  return parts.length === 0 ? '{}' : `{ ${parts.join(', ')} }`
}

function isPlainObject(value: YamlValue): value is { [key: string]: YamlValue | undefined } {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

function isPrimitive(value: YamlValue): value is YamlPrimitive {
  return value === null || typeof value === 'string' || typeof value === 'number' || typeof value === 'boolean'
}

/**
 * Renders map entries at `depth`. An array that holds a non-primitive falls back to block items, so any
 * server config renders.
 */
function renderMapLines(map: { [key: string]: YamlValue | undefined }, depth: number): string[] {
  const indent = INDENT_UNIT.repeat(depth)
  const lines: string[] = []
  for (const [key, value] of Object.entries(map)) {
    if (value === undefined) continue
    const keyPrefix = `${indent}${emitYamlKey(key)}:`
    if (isPrimitive(value)) {
      lines.push(`${keyPrefix} ${emitYamlScalar(value)}`)
    } else if (Array.isArray(value)) {
      if (value.every(isPrimitive)) {
        lines.push(`${keyPrefix} ${emitYamlFlowList(value as YamlPrimitive[])}`)
      } else {
        lines.push(keyPrefix)
        for (const item of value) {
          lines.push(`${indent}${INDENT_UNIT}- ${isPrimitive(item) ? emitYamlScalar(item) : JSON.stringify(item)}`)
        }
      }
    } else if (isPlainObject(value)) {
      const nestedKeys = Object.keys(value).filter((k) => value[k] !== undefined)
      if (nestedKeys.length === 0) {
        lines.push(`${keyPrefix} {}`)
      } else {
        lines.push(keyPrefix)
        lines.push(...renderMapLines(value, depth + 1))
      }
    }
  }
  return lines
}

export function emitYamlDocument(value: { [key: string]: YamlValue | undefined }, depth = 0): string {
  return renderMapLines(value, depth).join('\n')
}

/** Nests `body` under spec.plugin.llmgateway.<sectionPath>. */
export function emitConfigSnippet(sectionPath: string[], body: { [key: string]: YamlValue | undefined }): string {
  let wrapped: { [key: string]: YamlValue | undefined } = body
  const fullPath = ['spec', 'plugin', 'llmgateway', ...sectionPath]
  for (let i = fullPath.length - 1; i >= 0; i--) {
    wrapped = { [fullPath[i]]: wrapped }
  }
  return emitYamlDocument(wrapped)
}

/** Converts any JSON value; anything unexpected becomes a string instead of throwing. */
export function toYamlValue(input: unknown): YamlValue {
  if (input === null || typeof input === 'string' || typeof input === 'number' || typeof input === 'boolean') return input
  if (Array.isArray(input)) return input.map(toYamlValue)
  if (typeof input === 'object') {
    const out: { [key: string]: YamlValue } = {}
    for (const [k, v] of Object.entries(input as Record<string, unknown>)) out[k] = toYamlValue(v)
    return out
  }
  return String(input)
}
